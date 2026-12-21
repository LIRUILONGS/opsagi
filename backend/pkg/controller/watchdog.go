package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	// waitingFlowTTL bounds how long an autonomous flow may sit parked waiting.
	// A flow in that mode has no human to answer it, so staying resident only
	// holds a worker, its subscriptions, and a sandbox for work nobody will do.
	waitingFlowTTL = 30 * time.Minute
	// staleRunningTTL bounds a running flow whose last completion message has
	// gone unanswered. A model that said done or wrote its report has finished
	// the work; if no row moves after that, the flow is only holding a worker
	// and a sandbox while its task still reads as in progress.
	staleRunningTTL = 15 * time.Minute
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

// flowWatchdog runs lifecycle housekeeping and replays flows that stopped on a
// transient upstream failure when auto-resume is enabled.
type flowWatchdog struct {
	fc           *flowController
	mu           sync.Mutex
	targets      map[int64]*watchTarget
	now          func() time.Time
	createdLease time.Duration
	// scanInterval is the housekeeping cadence; tests shorten it so a real Run
	// can prove the loop is alive without waiting the production 30 seconds.
	scanInterval time.Duration
	resumeTo     func(context.Context, database.Flow, *database.Task) error
}

func newFlowWatchdog(fc *flowController) *flowWatchdog {
	w := &flowWatchdog{
		fc:           fc,
		targets:      make(map[int64]*watchTarget),
		now:          time.Now,
		createdLease: flowCreatedLease(),
		scanInterval: watchdogScanInterval,
	}
	w.resumeTo = w.resume

	return w
}

// Run scans until ctx is cancelled. Each scan is bounded by its own timeout so a
// stuck database cannot pin the loop and stop it from noticing a later flow.
func (w *flowWatchdog) Run(ctx context.Context) {
	interval := w.scanInterval
	if interval <= 0 {
		interval = watchdogScanInterval
	}

	ticker := time.NewTicker(interval)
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

		switch flow.Status {
		case database.FlowStatusFinished:
			w.reconcileTerminal(ctx, flow)
			w.unloadTerminal(ctx, flow)
			w.forgetFlow(flow.ID)
		case database.FlowStatusFailed:
			w.reconcileTerminal(ctx, flow)
			w.consider(ctx, flow)
		case database.FlowStatusCreated:
			if w.shouldReclaimCreated(ctx, flow) {
				w.reclaimCreated(ctx, flow)
				continue
			}
			w.forgetFlow(flow.ID)
		case database.FlowStatusWaiting:
			if w.shouldExpireWaiting(flow) {
				w.expireWaiting(ctx, flow)
				continue
			}
			w.consider(ctx, flow)
		case database.FlowStatusRunning:
			if w.shouldExpireStaleRunning(ctx, flow) {
				w.expireStaleRunning(ctx, flow)
				continue
			}
			w.forgetFlow(flow.ID)
		default:
			w.forgetFlow(flow.ID)
		}
	}

	w.forgetFlowsNotIn(flows)
}

// shouldReclaimCreated reports whether a created flow is an orphan the process
// cannot finish preparing. The checks are deliberately conservative: a live
// preparation has an entry in memory and is skipped even when its row is old;
// a row with any task or any message log is left for the ordinary lifecycle.
// Only a created row that has outlived its lease with no activity at all is
// reclaimed.
func (w *flowWatchdog) shouldReclaimCreated(ctx context.Context, flow database.Flow) bool {
	if w.residentEntry(flow.ID) {
		return false
	}

	age := w.createdAge(flow)
	if age <= 0 || age <= w.createdLeaseDuration() {
		return false
	}

	tasks, err := w.fc.db.GetFlowTasks(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not read an orphan candidate's tasks")

		return false
	}
	if len(tasks) != 0 {
		return false
	}

	logs, err := w.fc.db.GetFlowMsgLogs(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not read an orphan candidate's messages")

		return false
	}

	return len(logs) == 0
}

// reclaimCreated closes an orphaned created flow and records the reason in the
// flow's message log, so the operator sees why an accepted create never ran.
// The row is marked failed rather than deleted: it may still carry a trace id,
// provider metadata and the operator's request.
func (w *flowWatchdog) reclaimCreated(ctx context.Context, flow database.Flow) {
	age := w.createdAge(flow)
	cause := fmt.Errorf(
		"flow %d stayed in created for %s (lease %s) with no task and no message log; "+
			"it was reclaimed as an orphan left by an interrupted preparation",
		flow.ID, age.Round(time.Second), w.createdLeaseDuration(),
	)
	if err := w.fc.failFlow(ctx, flow, cause); err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not reclaim an orphaned created flow")

		return
	}

	w.fc.createdReclaims.Add(1)
	logrus.WithContext(ctx).WithFields(logrus.Fields{
		"flow_id": flow.ID,
		"age":     age.Round(time.Second),
		"lease":   w.createdLeaseDuration(),
	}).Warn("watchdog reclaimed an orphaned created flow")
}

// residentEntry reports whether this process still owns any slot for flowID.
// A created row with a live preparation must not be reaped, and a closing slot
// is already on its way out.
func (w *flowWatchdog) residentEntry(flowID int64) bool {
	w.fc.mx.Lock()
	defer w.fc.mx.Unlock()

	_, ok := w.fc.flows[flowID]

	return ok
}

// createdAge uses the row's last update as its lease clock. UpdateFlow refreshes
// updated_at while a preparation is making progress, so a slow but live build
// keeps deferring the reaper; a row whose process died stops moving.
func (w *flowWatchdog) createdAge(flow database.Flow) time.Duration {
	at := flow.CreatedAt.Time
	if flow.UpdatedAt.Valid && !flow.UpdatedAt.Time.IsZero() {
		at = flow.UpdatedAt.Time
	}
	if at.IsZero() {
		return 0
	}

	return w.now().Sub(at)
}

func (w *flowWatchdog) createdLeaseDuration() time.Duration {
	if w.createdLease > 0 {
		return w.createdLease
	}

	return flowCreatedLease()
}

// shouldExpireWaiting reports whether an autonomous flow has been parked longer
// than the TTL. Human-in-the-loop flows are deliberately kept: their next input
// is the reason they exist.
func (w *flowWatchdog) shouldExpireWaiting(flow database.Flow) bool {
	if !strings.EqualFold(strings.TrimSpace(flow.EffectiveMode), "autonomous") {
		return false
	}
	if flow.UpdatedAt.Time.IsZero() {
		return false
	}

	return w.now().Sub(flow.UpdatedAt.Time) >= waitingFlowTTL
}

// expireWaiting closes a waiting flow that has no one to answer it and records
// why, so a later reader does not mistake the closure for a diagnosis failure.
func (w *flowWatchdog) expireWaiting(ctx context.Context, flow database.Flow) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowFinishTimeout)
	defer cancel()

	if err := w.fc.finishFlowWithin(finishCtx, flow.ID, flowFinishTimeout); err != nil {
		logrus.WithContext(ctx).WithFields(logrus.Fields{
			"flow_id": flow.ID,
		}).WithError(err).Warn("watchdog could not expire a waiting flow")

		return
	}

	w.record(context.WithoutCancel(ctx), flow.ID, fmt.Sprintf(
		"watchdog: flow %d stayed in waiting for more than %s in autonomous mode, so it was finished. No operator input is expected in this mode; start a new flow if the work is still needed.",
		flow.ID, waitingFlowTTL,
	))
	w.forgetFlow(flow.ID)
}

// shouldExpireStaleRunning reports whether an autonomous flow stayed running
// after its last completion message. A transcript ending in done or report is
// the key: an old thought means the model is still working, however long the
// row has sat unchanged, so that flow is left alone.
func (w *flowWatchdog) shouldExpireStaleRunning(ctx context.Context, flow database.Flow) bool {
	if !strings.EqualFold(strings.TrimSpace(flow.EffectiveMode), "autonomous") {
		return false
	}
	if flow.UpdatedAt.Time.IsZero() || w.now().Sub(flow.UpdatedAt.Time) < staleRunningTTL {
		return false
	}

	tasks, err := w.fc.db.GetFlowTasks(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not read a running flow's tasks")

		return false
	}
	for _, task := range tasks {
		if task.Status == database.TaskStatusFinished || task.Status == database.TaskStatusFailed {
			continue
		}
		if task.UpdatedAt.Valid && !task.UpdatedAt.Time.IsZero() && w.now().Sub(task.UpdatedAt.Time) < staleRunningTTL {
			return false
		}

		subtasks, err := w.fc.db.GetTaskSubtasks(ctx, task.ID)
		if err != nil {
			logrus.WithContext(ctx).WithField("task_id", task.ID).WithError(err).
				Warn("watchdog could not read a running task's subtasks")

			return false
		}
		for _, subtask := range subtasks {
			if subtask.Status == database.SubtaskStatusFinished || subtask.Status == database.SubtaskStatusFailed {
				continue
			}
			if subtask.UpdatedAt.Valid && !subtask.UpdatedAt.Time.IsZero() && w.now().Sub(subtask.UpdatedAt.Time) < staleRunningTTL {
				return false
			}
		}
	}

	logs, err := w.fc.db.GetFlowMsgLogs(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not read a running flow's messages")

		return false
	}
	if len(logs) == 0 {
		return false
	}
	last := logs[len(logs)-1]
	if last.Type != database.MsglogTypeDone && last.Type != database.MsglogTypeReport {
		return false
	}
	if last.CreatedAt.Valid && !last.CreatedAt.Time.IsZero() && w.now().Sub(last.CreatedAt.Time) < staleRunningTTL {
		return false
	}

	return true
}

// expireStaleRunning closes a flow that finished its work but never moved its
// rows, and records why so the closure cannot be read as a second failure.
func (w *flowWatchdog) expireStaleRunning(ctx context.Context, flow database.Flow) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowFinishTimeout)
	defer cancel()

	if err := w.fc.finishFlowWithin(finishCtx, flow.ID, flowFinishTimeout); err != nil {
		logrus.WithContext(ctx).WithFields(logrus.Fields{
			"flow_id": flow.ID,
		}).WithError(err).Warn("watchdog could not expire a stale running flow")

		return
	}

	w.record(context.WithoutCancel(ctx), flow.ID, fmt.Sprintf(
		"watchdog: flow %d stayed in running for more than %s after its last completion message, so it was finished. Its task and subtasks were closed to make the terminal state consistent.",
		flow.ID, staleRunningTTL,
	))
	w.forgetFlow(flow.ID)
}

// reconcileTerminal closes tasks that were still live after their flow had
// already reached finished or failed. A terminal flow with a running task is the
// shape behind "answer_exit_but_stuck": the exit was accepted, yet the row keeps
// reading as work in progress and every later sweep treats it as alive.
func (w *flowWatchdog) reconcileTerminal(ctx context.Context, flow database.Flow) {
	tasks, err := w.fc.db.GetFlowTasks(ctx, flow.ID)
	if err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not read a terminal flow's tasks")

		return
	}

	targetTask := database.TaskStatusFinished
	targetSubtask := database.SubtaskStatusFinished
	if flow.Status == database.FlowStatusFailed {
		targetTask = database.TaskStatusFailed
		targetSubtask = database.SubtaskStatusFailed
	}

	publisher := w.fc.subs.NewFlowPublisher(flow.UserID, flow.ID)
	reconciled := false
	for _, task := range tasks {
		subtasks, subErr := w.fc.db.GetTaskSubtasks(ctx, task.ID)
		if subErr != nil {
			logrus.WithContext(ctx).WithField("task_id", task.ID).WithError(subErr).
				Warn("watchdog could not read a terminal task's subtasks")
		}
		closedSubtask := false
		for _, subtask := range subtasks {
			// A terminal subtask with a written result needs no write. A terminal
			// subtask with an empty result still gets the fallback, while its
			// original terminal status is preserved.
			if terminalSubtaskStatus(subtask.Status) && strings.TrimSpace(subtask.Result) != "" {
				continue
			}

			closeStatus := targetSubtask
			if terminalSubtaskStatus(subtask.Status) {
				closeStatus = subtask.Status
			}

			missingResult := fmt.Sprintf(
				"Subtask %d was closed as %s because flow %d was already %s and the watchdog reconciled its live work. Its evidence remains in the agent message chain.",
				subtask.ID, closeStatus, flow.ID, flow.Status,
			)
			if _, err := closeStoredSubtask(ctx, w.fc.db, subtask, closeStatus, missingResult); err != nil {
				logrus.WithContext(ctx).WithField("subtask_id", subtask.ID).WithError(err).
					Warn("watchdog could not close a terminal task's subtask")
				continue
			}
			closedSubtask = true
			reconciled = true
		}

		// A terminal task with a usable result needs no task write. A terminal
		// task with an empty or unusable result is still repaired below, because
		// old rows predate the write-up invariant.
		if terminalTaskStatus(task.Status) &&
			(hasTaskWriteUp(task.Result) || strings.HasPrefix(strings.TrimSpace(task.Result), writeUpMissingPrefix)) {
			if closedSubtask {
				freshSubtasks, err := w.fc.db.GetTaskSubtasks(ctx, task.ID)
				if err == nil {
					publisher.TaskUpdated(ctx, task, freshSubtasks)
				}
			}
			continue
		}

		closeStatus := targetTask
		if terminalTaskStatus(task.Status) {
			closeStatus = task.Status
		}
		updated, err := closeStoredTask(ctx, w.fc.db, task, closeStatus, "")
		if err != nil {
			logrus.WithContext(ctx).WithField("task_id", task.ID).WithError(err).
				Warn("watchdog could not close an incomplete task of a terminal flow")
			continue
		}
		if updated.ID == 0 {
			continue
		}

		wroteResult := updated.Status != task.Status || updated.Result != task.Result
		if wroteResult {
			reconciled = true
		}
		if !terminalTaskStatus(task.Status) {
			reconciled = true
		}

		freshSubtasks, err := w.fc.db.GetTaskSubtasks(ctx, task.ID)
		if err == nil {
			publisher.TaskUpdated(ctx, updated, freshSubtasks)
		}
	}

	if !reconciled {
		return
	}

	w.record(ctx, flow.ID, fmt.Sprintf(
		"watchdog: flow %d was already %s but still had live or incomplete work; its tasks and subtasks were reconciled as %s and any empty task result was given a written reason.",
		flow.ID, flow.Status, targetTask,
	))
}

// unloadTerminal releases the worker and sandbox of a flow that is already
// finished. finishFlowWithin is idempotent for a terminal flow and performs the
// unregister plus executor release that keeps a long-lived process from
// retaining every finished flow it ever served.
func (w *flowWatchdog) unloadTerminal(ctx context.Context, flow database.Flow) {
	w.fc.mx.Lock()
	entry, ok := w.fc.flows[flow.ID]
	resident := ok && entry.available()
	w.fc.mx.Unlock()
	if !resident {
		return
	}

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flowFinishTimeout)
	defer cancel()
	if err := w.fc.finishFlowWithin(finishCtx, flow.ID, flowFinishTimeout); err != nil {
		logrus.WithContext(ctx).WithField("flow_id", flow.ID).WithError(err).
			Warn("watchdog could not unload a finished flow")
	}
}

// consider decides one flow's fate and acts on it. The stop it judges is the
// failure the flow hit after its newest task: a flow whose task finished and then
// failed to create the next one has a failed flow and no failed task, and a
// waiting flow's older failure is not what it is doing now.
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

	stopped, verdict := w.judge(flow, tasks)
	switch verdict.result {
	case resumeRetry:
		if !w.autoResumeEnabled() {
			return
		}
		w.retry(ctx, flow, stopped)
	case resumeAbandon:
		w.explainAbandon(ctx, flow, stopped, verdict.stop)
	case resumeNever:
		w.forgetFlow(flow.ID)
	}
}

// autoResumeEnabled reports whether an operator opted in to automatic flow
// replay. A missing configuration is the safe default: disabled.
func (w *flowWatchdog) autoResumeEnabled() bool {
	return w.fc != nil && w.fc.cfg != nil && w.fc.cfg.FlowAutoResumeEnabled
}

// verdict is what the watchdog concluded about one flow, with the task it
// stopped in and the text it was judged on.
type verdict struct {
	result resumeVerdict
	stop   string
}

// judge decides a flow's fate without acting on it, so a test can read the
// decision without a worker, a message log or a budget to stand up.
func (w *flowWatchdog) judge(flow database.Flow, tasks []database.Task) (*database.Task, verdict) {
	stopped, stop := stoppedKind(flow, tasks)
	if stopped == nil {
		return nil, verdict{result: resumeNever}
	}

	// A flow that has been stopped for less than the settle period may still be
	// unwinding: its last task row is written before the worker finishes parking
	// the flow, so acting on it early reads a half-written history.
	if !w.settled(flow) {
		return stopped, verdict{result: resumeNever}
	}

	return stopped, verdict{result: classifyStop(stop), stop: stop}
}

// settled reports whether a flow has sat long enough that replaying reads the
// stop rather than a row mid-write: the failure moves the flow's own row last.
func (w *flowWatchdog) settled(flow database.Flow) bool {
	at := flow.UpdatedAt.Time
	if at.IsZero() {
		return true
	}

	return w.now().Sub(at) >= watchdogSettlePeriod
}

// stoppedKind reports the task the flow stopped in and the result that explains
// the stop. A flow that failed after its newest task closed stopped on the flow's
// own error, and the task named is the last one it closed.
func stoppedKind(flow database.Flow, tasks []database.Task) (*database.Task, string) {
	newest := newestTask(tasks)
	if newest == nil {
		return nil, ""
	}

	if newest.Status == database.TaskStatusFailed {
		return newest, newest.Result
	}

	// A run the operator stopped is not work the watchdog puts back on, whatever
	// it walked over: the pause is the operator's decision and it holds until
	// their next input. A waiting subtask that asked a question is the same case
	// — the flow is owed an answer, not a retry.
	if newest.Status == database.TaskStatusWaiting {
		return nil, ""
	}

	// The flow row is written by the failure itself, after the task it lost.
	if flow.Status == database.FlowStatusFailed && flow.UpdatedAt.Time.After(newest.UpdatedAt.Time) {
		return newest, flowFailedToCreateTask
	}

	return nil, ""
}

// flowFailedToCreateTask is how the watchdog reads a flow that failed between two
// tasks. The row carries no error text of its own, so the wording has to name the
// step without reading like a deterministic refusal: classifyStop treats an
// unrecognised stop as one, and replaying is exactly what this step deserves.
const flowFailedToCreateTask = "the flow failed to create task for the next step"

// newestTask returns the most recently updated task of a flow.
func newestTask(tasks []database.Task) *database.Task {
	var newest *database.Task
	for i := range tasks {
		task := &tasks[i]
		if newest == nil || task.UpdatedAt.Time.After(newest.UpdatedAt.Time) {
			newest = task
		}
	}

	return newest
}

// retry replays the flow when its backoff has elapsed and its budget is unspent.
func (w *flowWatchdog) retry(ctx context.Context, flow database.Flow, stopped *database.Task) {
	attempt, ok := w.admit(flow.ID)
	if !ok {
		return
	}

	err := w.resumeTo(ctx, flow, stopped)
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
		"watchdog: attempt %d of %d resumed flow %d after %s. Next attempt, if this one stops the same way, waits %s.",
		attempt, watchdogMaxAttempts, flow.ID, stoppedAt(stopped), backoffFor(attempt+1)))
}

// stoppedAt names the step a replay continues from without requiring one.
func stoppedAt(stopped *database.Task) string {
	if stopped == nil {
		return "it failed to start"
	}

	return fmt.Sprintf("task %d stopped on an upstream failure", stopped.ID)
}

// admit takes one attempt from the flow's budget. It returns false while an
// earlier attempt is still pending, once the budget is spent, or when the flow
// has been given up.
func (w *flowWatchdog) admit(flowID int64) (int, bool) {
	w.mu.Lock()

	target, ok := w.targets[flowID]
	if !ok {
		target = &watchTarget{}
		w.targets[flowID] = target
	}

	if target.giveUp || target.attempts >= watchdogMaxAttempts {
		target.giveUp = true
		w.mu.Unlock()

		return 0, false
	}

	now := w.now()
	if !target.nextAttempt.IsZero() && now.Before(target.nextAttempt) {
		w.mu.Unlock()

		return 0, false
	}

	target.attempts++
	attempt := target.attempts
	target.nextAttempt = now.Add(backoffFor(attempt + 1))
	w.mu.Unlock()

	w.fc.watch(flowID)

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

	if preparer, ok := worker.(interface {
		PrepareReplay(context.Context) error
	}); ok {
		if err := preparer.PrepareReplay(ctx); err != nil {
			return fmt.Errorf("the worker could not reopen the flow: %w", err)
		}
	}

	if err := worker.PutInput(ctx, resumeInput, nil, nil); err != nil {
		return fmt.Errorf("the worker refused the input: %w", err)
	}

	return nil
}

// explainAbandon writes the one thing a reader needs when a flow is not replayed,
// and only once per flow so a scan every thirty seconds does not fill the log.
func (w *flowWatchdog) explainAbandon(ctx context.Context, flow database.Flow, stopped *database.Task, result string) {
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
		"watchdog: flow %d is not being replayed. %s stopped on a refusal that replaying reproduces, so it needs a fix rather than another attempt. The stop was: %s",
		flow.ID, stoppedIn(stopped), trimForReport(result)))
}

// stoppedIn names the step a refusal stopped without requiring one.
func stoppedIn(stopped *database.Task) string {
	if stopped == nil {
		return "the flow"
	}

	return fmt.Sprintf("task %d", stopped.ID)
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
