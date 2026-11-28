package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"opsagi/pkg/database"

	"github.com/sirupsen/logrus"
)

// The watchdog rides out an upstream outage: a flow whose task stopped on a
// gateway error is replayed after a growing delay, a bounded number of times,
// and every decision it takes is written to the flow's message log so a reader
// sees why the flow moved instead of discovering an unexplained retry.
//
// It never resumes a flow that stopped on a deterministic refusal. Those are
// replayed into the same wall, and the replay spends model budget while hiding
// the cause behind a second identical failure.
const (
	watchdogScanInterval = 30 * time.Second
	watchdogMaxAttempts  = 3
	watchdogSettlePeriod = 90 * time.Second
	watchdogMsgLogBudget = 30 * time.Second
)

// resumeBackoff is the delay before attempt n, indexed from 0: one minute, then
// two, then four. A gateway outage is usually shorter than the sum of them, and
// the run that follows a lost gateway deserves a fresh minute rather than an
// immediate hammer.
var resumeBackoff = []time.Duration{
	1 * time.Minute,
	2 * time.Minute,
	4 * time.Minute,
}

// resumeInput is what the worker receives on a replay. It names the event so the
// transcript distinguishes a watchdog replay from a human's "继续".
const resumeInput = "watchdog: the previous attempt stopped on an upstream failure; continue from where it left off."

// watchTarget is one flow the watchdog is watching, with what it learned so far.
type watchTarget struct {
	attempts    int
	nextAttempt time.Time
	giveUp      bool
	explained   bool
}

// flowWatchdog replays flows that stopped on a transient upstream failure.
type flowWatchdog struct {
	fc      *flowController
	mu      sync.Mutex
	targets map[int64]*watchTarget
	now     func() time.Time
}

func newFlowWatchdog(fc *flowController) *flowWatchdog {
	return &flowWatchdog{
		fc:      fc,
		targets: make(map[int64]*watchTarget),
		now:     time.Now,
	}
}

// Run scans until ctx is cancelled. Each scan is bounded by its own timeout so a
// stuck database cannot pin the loop and stop it from noticing a later flow.
func (w *flowWatchdog) Run(ctx context.Context) {
	ticker := time.NewTicker(watchdogScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		scanCtx, cancel := context.WithTimeout(ctx, watchdogScanInterval)
		w.scan(scanCtx)
		cancel()
	}
}

// scan looks at every flow that may have stopped on an upstream failure and acts
// on the ones whose backoff has elapsed.
func (w *flowWatchdog) scan(ctx context.Context) {
	flows, err := w.fc.db.GetFlows(ctx)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).Warn("watchdog could not list flows")

		return
	}

	for _, flow := range flows {
		if ctx.Err() != nil {
			return
		}

		w.consider(ctx, flow)
	}

	w.forgetFlowsNotIn(flows)
}

// consider decides one flow's fate and acts on it. A flow is a candidate only
// when its newest task is failed: a waiting flow with no failed task is waiting
// for a human, which is not the watchdog's business.
func (w *flowWatchdog) consider(ctx context.Context, flow database.Flow) {
	if flow.Status != database.FlowStatusFailed && flow.Status != database.FlowStatusWaiting {
		w.forgetFlow(flow.ID)

		return
	}

	tasks, err := w.fc.db.GetFlowTasks(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithFields(logrus.Fields{
			"flow_id": flow.ID,
		}).WithError(err).Warn("watchdog could not read a flow's tasks")

		return
	}

	stopped := newestFailedTask(tasks)
	if stopped == nil {
		w.forgetFlow(flow.ID)

		return
	}

	// A flow that has been stopped for less than the settle period may still be
	// unwinding: its last task row is written before the worker finishes parking
	// the flow, so acting on it early reads a half-written history.
	if !w.settled(flow, stopped) {
		return
	}

	switch classifyStop(stopped.Result) {
	case resumeRetry:
		w.retry(ctx, flow, stopped)
	case resumeAbandon:
		w.explainAbandon(ctx, flow, stopped)
	}
}

// newestFailedTask returns the most recently updated failed task, so a flow that
// was replayed and failed again is judged on the newer stop.
func newestFailedTask(tasks []database.Task) *database.Task {
	var newest *database.Task
	for i := range tasks {
		task := &tasks[i]
		if task.Status != database.TaskStatusFailed {
			continue
		}
		if newest == nil || task.UpdatedAt.Time.After(newest.UpdatedAt.Time) {
			newest = task
		}
	}

	return newest
}

// settled reports whether both the flow and its failed task have sat long enough
// that replaying reads the real stop rather than a row mid-write.
func (w *flowWatchdog) settled(flow database.Flow, task *database.Task) bool {
	now := w.now()
	for _, at := range []time.Time{flow.UpdatedAt.Time, task.UpdatedAt.Time} {
		if at.IsZero() {
			continue
		}
		if now.Sub(at) < watchdogSettlePeriod {
			return false
		}
	}

	return true
}

// retry replays the flow when its backoff has elapsed and its budget is unspent.
func (w *flowWatchdog) retry(ctx context.Context, flow database.Flow, stopped *database.Task) {
	attempt, ok := w.admit(flow.ID)
	if !ok {
		return
	}

	err := resumeTo(w, ctx, flow, stopped)
	if errors.Is(err, ErrInputAccepted) {
		// The worker has the input and is working on it. The caller's deadline
		// expiring says nothing about the replay, so this reads as a resume.
		err = nil
	}
	if err != nil {
		w.record(ctx, flow.ID, fmt.Sprintf(
			"watchdog: attempt %d of %d could not resume flow %d: %v", attempt, watchdogMaxAttempts, flow.ID, err))

		return
	}

	w.record(ctx, flow.ID, fmt.Sprintf(
		"watchdog: attempt %d of %d resumed flow %d after task %d stopped on an upstream failure. Next attempt, if this one stops the same way, waits %s.",
		attempt, watchdogMaxAttempts, flow.ID, stopped.ID, backoffFor(attempt+1)))
}

// admit takes one attempt from the flow's budget. It returns false while an
// earlier attempt is still pending, once the budget is spent, or when the flow
// has been given up.
func (w *flowWatchdog) admit(flowID int64) (int, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	target, ok := w.targets[flowID]
	if !ok {
		target = &watchTarget{}
		w.targets[flowID] = target
	}

	if target.giveUp || target.attempts >= watchdogMaxAttempts {
		target.giveUp = true

		return 0, false
	}

	now := w.now()
	if !target.nextAttempt.IsZero() && now.Before(target.nextAttempt) {
		return 0, false
	}

	target.attempts++
	attempt := target.attempts
	target.nextAttempt = now.Add(backoffFor(attempt + 1))

	return attempt, true
}

// resume feeds the worker an input, which is the only supported way to move a
// flow forward from a stop the worker already parked.
func (w *flowWatchdog) resume(ctx context.Context, flow database.Flow, stopped *database.Task) error {
	entry, worker, ok := w.fc.claim(ctx, flow.ID)
	if !ok {
		return fmt.Errorf("it has no live worker; the flow needs to be started once to be resumed")
	}
	defer entry.release()

	if err := worker.PutInput(ctx, resumeInput, nil, nil); err != nil {
		return fmt.Errorf("the worker refused the input: %w", err)
	}

	return nil
}

// resumeTo is what retry calls. A test replaces it to reach the decision without
// standing up a worker; production leaves it pointing at the real resume.
var resumeTo = (*flowWatchdog).resume

// explainAbandon writes the one thing a reader needs when a flow is not replayed,
// and only once per flow so a scan every thirty seconds does not fill the log.
func (w *flowWatchdog) explainAbandon(ctx context.Context, flow database.Flow, stopped *database.Task) {
	w.mu.Lock()
	target, ok := w.targets[flow.ID]
	if !ok {
		target = &watchTarget{}
		w.targets[flow.ID] = target
	}
	if target.explained {
		w.mu.Unlock()

		return
	}
	target.explained = true
	w.mu.Unlock()

	w.record(ctx, flow.ID, fmt.Sprintf(
		"watchdog: flow %d is not being replayed. Task %d stopped on a refusal that replaying reproduces, so it needs a fix rather than another attempt. The stop was: %s",
		flow.ID, stopped.ID, trimForReport(stopped.Result)))
}

func (w *flowWatchdog) forgetFlow(flowID int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	delete(w.targets, flowID)
}

func (w *flowWatchdog) forgetFlowsNotIn(flows []database.Flow) {
	live := make(map[int64]struct{}, len(flows))
	for _, flow := range flows {
		live[flow.ID] = struct{}{}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	for id := range w.targets {
		if _, ok := live[id]; !ok {
			delete(w.targets, id)
		}
	}
}

// backoffFor returns the delay before attempt n (1-based).
func backoffFor(attempt int) time.Duration {
	index := min(max(attempt-1, 0), len(resumeBackoff)-1)

	return resumeBackoff[index]
}

// record appends a report row to the flow's message log. It is best effort: a
// watchdog that fails to explain itself must not also fail to act, so the error
// goes to the logger and the flow moves on.
func (w *flowWatchdog) record(ctx context.Context, flowID int64, msg string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchdogMsgLogBudget)
	defer cancel()

	pub := w.fc.subs.NewFlowPublisher(0, flowID)
	mlw, err := w.fc.mlc.NewFlowMsgLog(ctx, flowID, pub)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flowID).WithError(err).Warn("watchdog could not open a flow's message log")

		return
	}

	if _, err := mlw.PutFlowMsgResult(ctx, database.MsglogTypeReport, "", msg, "",
		database.MsglogResultFormatPlain); err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flowID).WithError(err).Warn("watchdog could not record a decision")
	}
}

// trimForReport keeps a task result readable inside a message log row.
func trimForReport(s string) string {
	const limit = 900
	if len(s) <= limit {
		return s
	}

	return s[:limit] + "…"
}
