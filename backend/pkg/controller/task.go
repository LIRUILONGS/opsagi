package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"opsagi/pkg/database"
	"opsagi/pkg/mode"
	obs "opsagi/pkg/observability"
	"opsagi/pkg/providers"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
)

type FlowUpdater interface {
	SetStatus(ctx context.Context, status database.FlowStatus) error
}

type TaskWorker interface {
	GetTaskID() int64
	GetFlowID() int64
	GetUserID() int64
	GetTitle() string
	IsCompleted() bool
	IsWaiting() bool
	GetStatus(ctx context.Context) (database.TaskStatus, error)
	SetStatus(ctx context.Context, status database.TaskStatus) error
	GetResult(ctx context.Context) (string, error)
	Report(ctx context.Context) error
	SetResult(ctx context.Context, result string) error
	PutInput(ctx context.Context, input string) error
	Run(ctx context.Context) error
	Finish(ctx context.Context) error
	InvalidateSubtasks(subtaskIDs []int64)
}

type taskWorker struct {
	mx             *sync.RWMutex
	stc            SubtaskController
	taskCtx        *TaskContext
	updater        FlowUpdater
	completed      bool
	waiting        bool
	terminalReport string
}

// terminalSubtask is the extra signal an exit-tool conclusion carries. A plain
// finished subtask is not enough to conclude its task because a task may have
// further planned steps that still need to run.
type terminalSubtask interface {
	terminalResult() (string, bool)
}

func terminalResultOf(subtask SubtaskWorker) (string, bool) {
	terminal, ok := subtask.(terminalSubtask)
	if !ok {
		return "", false
	}

	return terminal.terminalResult()
}

func NewTaskWorker(
	ctx context.Context,
	flowCtx *FlowContext,
	input string,
	updater FlowUpdater,
) (_ TaskWorker, err error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "controller.NewTaskWorker")
	defer span.End()

	ctx = tools.PutAgentContext(ctx, database.MsgchainTypeCommander)

	title, err := flowCtx.Provider.GetTaskTitle(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to get task title: %w", err)
	}

	task, err := flowCtx.DB.CreateTask(ctx, database.CreateTaskParams{
		Status: database.TaskStatusCreated,
		Title:  title,
		Input:  input,
		FlowID: flowCtx.FlowID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create task in DB: %w", err)
	}
	defer func() {
		if err != nil {
			failCreatedTask(ctx, flowCtx, task, err)
		}
	}()

	flowCtx.Publisher.TaskCreated(ctx, task, []database.Subtask{})

	taskCtx := &TaskContext{
		FlowContext: *flowCtx,
		TaskID:      task.ID,
		TaskTitle:   title,
		TaskInput:   input,
	}
	stc := NewSubtaskController(taskCtx)

	_, err = taskCtx.MsgLog.PutTaskMsg(
		ctx,
		database.MsglogTypeInput,
		taskCtx.TaskID,
		"", // thinking is empty because this is input
		input,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to put input for task %d: %w", taskCtx.TaskID, err)
	}

	err = stc.GenerateSubtasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to generate subtasks: %w", err)
	}

	subtasks, err := flowCtx.DB.GetTaskSubtasks(ctx, task.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to get subtasks for task %d: %w", task.ID, err)
	}

	flowCtx.Publisher.TaskUpdated(ctx, task, subtasks)

	return &taskWorker{
		mx:        &sync.RWMutex{},
		stc:       stc,
		taskCtx:   taskCtx,
		updater:   updater,
		completed: false,
		waiting:   false,
	}, nil
}

// failCreatedTask closes a task whose creation failed. A creation cut off by Stop
// is parked as waiting rather than finished: the flow was stopped mid-start, not
// completed, and finished is a status neither the operator's next input nor a
// watchdog replay resumes. Only a creation that was refused outright closes as
// failed, because that one reached a cause.
func failCreatedTask(ctx context.Context, flowCtx *FlowContext, task database.Task, cause error) {
	ctx = context.WithoutCancel(ctx)

	var (
		closed database.Task
		err    error
	)
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		closed, err = flowCtx.DB.UpdateTaskStatus(ctx, database.UpdateTaskStatusParams{
			Status:        database.TaskStatusWaiting,
			WaitingReason: TaskWaitingOperatorStop,
			ID:            task.ID,
		})
	} else {
		closed, err = flowCtx.DB.UpdateTaskFailedResult(ctx, database.UpdateTaskFailedResultParams{
			Result: database.SanitizeUTF8(cause.Error()),
			ID:     task.ID,
		})
	}
	if err != nil {
		logrus.WithContext(ctx).WithError(err).
			Warnf("failed to close task %d after it could not start", task.ID)
		return
	}

	subtasks, err := flowCtx.DB.GetTaskSubtasks(ctx, task.ID)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).
			Warnf("failed to get subtasks of task %d, publishing it closed without them", task.ID)
	}

	flowCtx.Publisher.TaskUpdated(ctx, closed, subtasks)
}

func LoadTaskWorker(
	ctx context.Context,
	task database.Task,
	flowCtx *FlowContext,
	updater FlowUpdater,
) (TaskWorker, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "controller.LoadTaskWorker")
	defer span.End()

	ctx = tools.PutAgentContext(ctx, database.MsgchainTypeCommander)
	taskCtx := &TaskContext{
		FlowContext: *flowCtx,
		TaskID:      task.ID,
		TaskTitle:   task.Title,
		TaskInput:   task.Input,
	}

	stc := NewSubtaskController(taskCtx)
	var completed, waiting bool
	switch task.Status {
	case database.TaskStatusFinished, database.TaskStatusFailed:
		completed = true
	case database.TaskStatusWaiting:
		waiting = true
	case database.TaskStatusRunning:
	case database.TaskStatusCreated:
		return nil, fmt.Errorf("task %d has created yet: loading aborted: %w", task.ID, ErrNothingToLoad)
	}

	tw := &taskWorker{
		mx:        &sync.RWMutex{},
		stc:       stc,
		taskCtx:   taskCtx,
		updater:   updater,
		completed: completed,
		waiting:   waiting,
	}

	if err := tw.stc.LoadSubtasks(ctx, task.ID, tw); err != nil {
		return nil, fmt.Errorf("failed to load subtasks for task %d: %w", task.ID, err)
	}

	return tw, nil
}

func (tw *taskWorker) GetTaskID() int64 {
	return tw.taskCtx.TaskID
}

func (tw *taskWorker) GetFlowID() int64 {
	return tw.taskCtx.FlowID
}

func (tw *taskWorker) GetUserID() int64 {
	return tw.taskCtx.UserID
}

func (tw *taskWorker) GetTitle() string {
	return tw.taskCtx.TaskTitle
}

func (tw *taskWorker) IsCompleted() bool {
	tw.mx.RLock()
	defer tw.mx.RUnlock()

	return tw.completed
}

func (tw *taskWorker) IsWaiting() bool {
	tw.mx.RLock()
	defer tw.mx.RUnlock()

	return tw.waiting
}

func (tw *taskWorker) GetStatus(ctx context.Context) (database.TaskStatus, error) {
	task, err := tw.taskCtx.DB.GetTask(ctx, tw.taskCtx.TaskID)
	if err != nil {
		return database.TaskStatusFailed, err
	}

	return task.Status, nil
}

// The reasons a task can be waiting, as the database records them. `waiting`
// alone cannot tell a run the operator stopped from a run that broke and is
// owed a retry, and the two want opposite things: the first is done until the
// operator says otherwise, the second is work the watchdog puts back on.
const (
	// TaskWaitingOperatorStop is a run the operator stopped, or that was cut off
	// by the process going down under it. Neither will be retried on its own.
	TaskWaitingOperatorStop = "operator_stop"
	// TaskWaitingRetryableStop is a run that failed in a way worth another
	// attempt, such as the gateway refusing the generator.
	TaskWaitingRetryableStop = "retryable_stop"
	// TaskWaitingUserInput is a run that asked the operator something and cannot
	// go on until they answer.
	TaskWaitingUserInput = "user_input"
)

// this function is exclusively change task internal properties "completed" and "waiting"
func (tw *taskWorker) SetStatus(ctx context.Context, status database.TaskStatus) error {
	return tw.setStatus(ctx, status, "")
}

// setStatus writes status and, for a task parked as waiting, why it waits. Any
// other status clears the reason: a task that is running again is no longer
// waiting for anything.
func (tw *taskWorker) setStatus(ctx context.Context, status database.TaskStatus, reason string) error {
	if status != database.TaskStatusWaiting {
		reason = ""
	}

	// A late status from a sibling subtask must not move a task that has
	// already finished or failed. Check before the write: writing first and
	// checking afterwards leaves the row reopened even when the in-memory
	// flag says the task is closed.
	if tw.reportsAClosedTask(status) {
		logrus.WithContext(ctx).WithFields(logrus.Fields{
			"task_id":          tw.taskCtx.TaskID,
			"requested_status": status,
		}).Debug("a closed task reported a status back; the flow keeps its own")

		return nil
	}

	task, err := tw.taskCtx.DB.UpdateTaskStatus(ctx, database.UpdateTaskStatusParams{
		Status:        status,
		WaitingReason: reason,
		ID:            tw.taskCtx.TaskID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Replacement can leave this worker behind after deleting its row.
			// Treat it as complete so flow shutdown remains idempotent.
			logrus.WithContext(ctx).WithFields(logrus.Fields{
				"task_id":          tw.taskCtx.TaskID,
				"requested_status": status,
			}).Warn("task no longer exists in the database, treating as already finished")

			tw.mx.Lock()
			tw.completed = true
			tw.waiting = false
			tw.mx.Unlock()

			return nil
		}

		return fmt.Errorf("failed to set task %d status: %w", tw.taskCtx.TaskID, err)
	}

	subtasks, err := tw.taskCtx.DB.GetTaskSubtasks(ctx, tw.taskCtx.TaskID)
	if err != nil {
		return fmt.Errorf("failed to get task %d subtasks: %w", tw.taskCtx.TaskID, err)
	}

	tw.taskCtx.Publisher.TaskUpdated(ctx, task, subtasks)

	// The flow's status follows the task's only when the task is what the flow is
	// doing. A subtask's status change back-propagates through here as well, and
	// once this task has closed, a late one from its own subtasks would reopen the
	// flow and re-run a task that is already done: flow 13 ran two subtasks to
	// completion after its task had finished, then the flow took three more agent
	// chains and a report to redo work that was already written up.
	//
	// The status is settled before the flow is written, so a concurrent report
	// reads the task as closed rather than as one it still has to close.
	defer tw.settleStatus(status)

	flowStatus, err := tw.flowStatusForTask(ctx, status)
	if err != nil {
		return err
	}

	if err := tw.updater.SetStatus(ctx, flowStatus); err != nil {
		return fmt.Errorf("failed to set flow status in back propagation: %w", err)
	}

	return nil
}

// flowStatusForTask separates one-shot investigations from conversational flows:
// a diagnosis or optimization flow has no next input to wait for, so its last
// task closing is the flow's terminal state. Auto flows keep waiting because the
// next user turn is their normal continuation.
func (tw *taskWorker) flowStatusForTask(ctx context.Context, status database.TaskStatus) (database.FlowStatus, error) {
	switch status {
	case database.TaskStatusRunning:
		return database.FlowStatusRunning, nil
	case database.TaskStatusWaiting:
		return database.FlowStatusWaiting, nil
	case database.TaskStatusFinished, database.TaskStatusFailed:
		effectiveAutonomous := strings.EqualFold(strings.TrimSpace(tw.taskCtx.EffectiveMode), string(mode.Autonomous))
		flow, err := tw.taskCtx.DB.GetFlow(ctx, tw.taskCtx.FlowID)
		if err != nil {
			logrus.WithContext(ctx).WithError(err).WithField("flow_id", tw.taskCtx.FlowID).
				Warn("failed to read the flow type; leaving the flow waiting")

			if effectiveAutonomous {
				if status == database.TaskStatusFailed {
					return database.FlowStatusFailed, nil
				}

				return database.FlowStatusFinished, nil
			}

			return database.FlowStatusWaiting, nil
		}

		oneShot := flow.FlowType == tools.PlanModeDiagnosis || flow.FlowType == tools.PlanModeOptimization
		autonomous := strings.EqualFold(strings.TrimSpace(flow.EffectiveMode), string(mode.Autonomous))
		if !oneShot && !autonomous {
			return database.FlowStatusWaiting, nil
		}
		if status == database.TaskStatusFailed {
			return database.FlowStatusFailed, nil
		}

		return database.FlowStatusFinished, nil
	default:
		// status Created is not possible to set by this call
		return "", fmt.Errorf("unsupported task status: %s", status)
	}
}

// reportsAClosedTask reports whether status would move a task that has already
// finished or failed back into work.
func (tw *taskWorker) reportsAClosedTask(status database.TaskStatus) bool {
	tw.mx.RLock()
	defer tw.mx.RUnlock()

	return tw.completed &&
		(status == database.TaskStatusRunning || status == database.TaskStatusWaiting)
}

// settleStatus updates the task's own flags to match status.
func (tw *taskWorker) settleStatus(status database.TaskStatus) {
	tw.mx.Lock()
	defer tw.mx.Unlock()

	switch status {
	case database.TaskStatusRunning:
		tw.completed = false
		tw.waiting = false
	case database.TaskStatusWaiting:
		tw.completed = false
		tw.waiting = true
	case database.TaskStatusFinished, database.TaskStatusFailed:
		tw.completed = true
		tw.waiting = false
	}
}

func (tw *taskWorker) GetResult(ctx context.Context) (string, error) {
	task, err := tw.taskCtx.DB.GetTask(ctx, tw.taskCtx.TaskID)
	if err != nil {
		return "", err
	}

	return task.Result, nil
}

func (tw *taskWorker) SetResult(ctx context.Context, result string) error {
	_, err := tw.taskCtx.DB.UpdateTaskResult(ctx, database.UpdateTaskResultParams{
		Result: result,
		ID:     tw.taskCtx.TaskID,
	})
	if err != nil {
		return fmt.Errorf("failed to set task %d result: %w", tw.taskCtx.TaskID, err)
	}

	return nil
}

func (tw *taskWorker) PutInput(ctx context.Context, input string) error {
	if !tw.IsWaiting() {
		return fmt.Errorf("task is not waiting")
	}

	target := waitingTarget(tw.stc.ListSubtasks(ctx))
	if target == nil {
		return nil
	}

	if err := target.PutInput(ctx, input); err != nil {
		return fmt.Errorf("failed to put input to subtask %d: %w", target.GetSubtaskID(), err)
	}

	return nil
}

// waitingTarget picks the subtask whose question has been open the longest. Two
// subtasks of one batch can ask at the same moment, and the operator answers the
// questions in the order they were shown; taking the first waiting subtask in id
// order hands both answers to the one with the lower id and leaves the other's
// question unanswered for good.
func waitingTarget(subtasks []SubtaskWorker) SubtaskWorker {
	var target SubtaskWorker
	var oldest time.Time

	for _, st := range subtasks {
		if st.IsCompleted() || !st.IsWaiting() {
			continue
		}

		since := st.WaitingSince()
		switch {
		case target == nil:
			target, oldest = st, since
		case !since.IsZero() && (oldest.IsZero() || since.Before(oldest)):
			target, oldest = st, since
		}
	}

	return target
}

func (tw *taskWorker) Run(ctx context.Context) error {
	ctx = tools.PutAgentContext(ctx, database.MsgchainTypeCommander)

	// An empty queue means the task is done only once something has run. A task
	// handed to Run with no subtasks got none from its generator, and the
	// generator failing is not the task finishing: writing it up calls the
	// reporter with nothing to report, which leaves a task that is failed over a
	// write-up of nothing, and closed against every replay. Flow 3's task 107 was created at 18:42, the gateway
	// refused the generator at 19:15, and the task came back failed with "".
	ranAny := len(tw.stc.ListSubtasks(ctx)) > 0

	for len(tw.stc.ListSubtasks(ctx)) < providers.TasksNumberLimit+3 {
		batch, err := tw.stc.PopSubtasks(ctx, tw, tw.subtaskConcurrency())
		if err != nil {
			tw.handleInterrupting(err)
			return err
		}

		// empty queue for subtasks means that task is done
		if len(batch) == 0 {
			break
		}

		ranAny = true

		terminal, err := tw.runBatch(ctx, batch)
		if err != nil {
			tw.handleInterrupting(err)

			// A batch that broke without a cancellation closes the task. Leaving it
			// running over a flow that has already settled is a state nobody can act
			// on: the subtask says failed, the task says running, and no restart
			// revisits it.
			if status, close := taskStatusAfterBatchError(err); close && !tw.IsCompleted() {
				writeCtx := ctx
				var cancel context.CancelFunc
				if ctx.Err() != nil {
					writeCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
				}
				result := fmt.Sprintf("This task failed because a subtask stopped on an error: %s", err)
				if setErr := tw.closeTaskWithResult(writeCtx, status, result); setErr != nil {
					logrus.WithError(setErr).WithField("task_id", tw.taskCtx.TaskID).
						Error("failed to close a task whose batch broke; it will keep reading as running")
				}
				if cancel != nil {
					cancel()
				}
			}

			return err
		}

		// An exit tool concluded the subtask, so the task has its answer already.
		// Refining or waiting for siblings would make a completed diagnosis wait
		// behind work whose result no longer matters.
		if terminal != nil {
			return tw.completeFromSubtask(ctx, terminal)
		}

		// pass through if task is waiting from back status propagation
		if tw.IsWaiting() {
			return nil
		} // otherwise subtask is done
		if err := tw.stc.RefineSubtasks(ctx); err != nil {
			// The refine ran on a context that may already be dead, and the status
			// write has to land anyway: parking the task as waiting is what lets a
			// restart pick it up. Without a deadline of its own the write inherits
			// none, and an unresponsive database holds this goroutine for good.
			writeCtx := ctx
			var cancel context.CancelFunc
			if ctx.Err() != nil {
				writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			}

			if setErr := tw.setStatus(writeCtx, database.TaskStatusWaiting, TaskWaitingRetryableStop); setErr != nil {
				logrus.WithError(setErr).WithField("task_id", tw.taskCtx.TaskID).
					Error("failed to park a task whose subtasks could not be refined")
			}
			if cancel != nil {
				cancel()
			}

			return fmt.Errorf("failed to refine subtasks list for the task %d: %w", tw.taskCtx.TaskID, err)
		}
	}

	// A run cut off by Stop has an empty queue as well, and writing the write-up
	// from it produces a task that is finished with no result: the reporter was
	// cancelled at its first model call and returned an empty success. Parking it
	// as waiting is what makes the stop resumable -- the operator's next input, or
	// a watchdog replay, needs a task that is waiting rather than closed.
	if ctx.Err() != nil {
		tw.handleInterrupting(ctx.Err())

		return nil
	}

	if !ranAny {
		return tw.parkWithoutSubtasks(ctx)
	}

	if err := tw.writeResult(ctx); err != nil {
		// closeWithoutWriteUp has already recorded the reason and closed the task,
		// so the flow's own "the task stopped on an error" row would say less than
		// the row it duplicates.
		if errors.Is(err, ErrEmptyWriteUp) && tw.IsCompleted() {
			return nil
		}

		return err
	}

	return nil
}

// parkWithoutSubtasks leaves a task nobody planned as waiting rather than
// closing it over a write-up of nothing. Waiting is the status a restart and an
// operator input both resume from, so the next attempt re-runs the generator
// instead of finding a closed task with no reason in it.
func (tw *taskWorker) parkWithoutSubtasks(ctx context.Context) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := tw.setStatus(writeCtx, database.TaskStatusWaiting, TaskWaitingRetryableStop); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to park a task that got no subtasks; it will keep reading as running")
	}

	return fmt.Errorf("task %d was given no subtasks to run", tw.taskCtx.TaskID)
}

// taskStatusAfterBatchError reports the status a batch leaves a task in when it
// broke, and whether the task should be closed at all.
//
// A broken batch closes the task as failed: it reached a cause, and leaving a
// failed subtask under a task that still reads running is a state no restart
// revisits. An interrupted run is not closed that way. It is left open as
// waiting instead -- the status the run was already moved to, and the only one
// both a replay and the operator's next input can pick up.
func taskStatusAfterBatchError(err error) (database.TaskStatus, bool) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return database.TaskStatusWaiting, false
	}

	return database.TaskStatusFailed, true
}

// maxSubtasksInFlight caps what an operator may ask for. Every subtask in flight
// is one more agent chain against the same model endpoint.
const maxSubtasksInFlight = 4

func (tw *taskWorker) subtaskConcurrency() int {
	want := tw.taskCtx.SubtaskConcurrency
	if want < 2 {
		return 1
	}

	if want > maxSubtasksInFlight {
		return maxSubtasksInFlight
	}

	return want
}

// runBatch runs the claimed subtasks together. An exit-tool conclusion cancels
// the siblings and returns immediately: their evidence cannot change a result
// that is already accepted, and waiting for them is how a finished diagnosis
// stays behind a running task. Without a terminal subtask the batch keeps the
// barrier the refiner depends on, but a real subtask error cancels siblings so
// one stuck chain cannot hold the task open.
func (tw *taskWorker) runBatch(ctx context.Context, batch []SubtaskWorker) (SubtaskWorker, error) {
	if len(batch) == 1 {
		if err := batch[0].Run(ctx); err != nil {
			return nil, err
		}
		if _, ok := terminalResultOf(batch[0]); ok {
			return batch[0], nil
		}

		return nil, nil
	}

	ids := make([]int64, 0, len(batch))
	for _, subtask := range batch {
		ids = append(ids, subtask.GetSubtaskID())
	}

	logrus.WithContext(ctx).WithFields(logrus.Fields{
		"task_id":     tw.taskCtx.TaskID,
		"subtasks":    ids,
		"concurrency": len(ids),
	}).Info("running subtasks concurrently")

	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wait sync.WaitGroup

	errs := make([]error, len(batch))
	terminals := make(chan SubtaskWorker, len(batch))
	failures := make(chan error, len(batch))

	for index, subtask := range batch {
		wait.Add(1)

		go func(index int, subtask SubtaskWorker) {
			defer wait.Done()

			errs[index] = subtask.Run(batchCtx)
			if errs[index] == nil {
				if _, ok := terminalResultOf(subtask); ok {
					terminals <- subtask
				}

				return
			}

			if !errors.Is(errs[index], context.Canceled) && !errors.Is(errs[index], context.DeadlineExceeded) {
				failures <- errs[index]
			}
		}(index, subtask)
	}

	allDone := make(chan struct{})
	go func() {
		wait.Wait()
		close(allDone)
	}()

	waitForSiblings := func() {
		// Cancellation is cooperative. Give an in-flight chain time to unwind
		// without letting a chain that ignores it hold the task open forever.
		select {
		case <-allDone:
		case <-time.After(5 * time.Second):
			logrus.WithContext(ctx).WithFields(logrus.Fields{
				"task_id":  tw.taskCtx.TaskID,
				"subtasks": ids,
			}).Warn("sibling subtasks did not stop after the batch ended; the task is closing without them")
		}
	}

	select {
	case terminal := <-terminals:
		cancel()
		waitForSiblings()

		return terminal, nil
	case failure := <-failures:
		cancel()
		select {
		case terminal := <-terminals:
			waitForSiblings()

			return terminal, nil
		default:
		}
		waitForSiblings()
		select {
		case terminal := <-terminals:
			return terminal, nil
		default:
		}

		return nil, failure
	case <-allDone:
		select {
		case terminal := <-terminals:
			return terminal, nil
		default:
		}
		select {
		case failure := <-failures:
			return nil, failure
		default:
			return nil, errors.Join(errs...)
		}
	}
}

func (tw *taskWorker) completeFromSubtask(ctx context.Context, terminal SubtaskWorker) error {
	result, _ := terminalResultOf(terminal)
	if strings.TrimSpace(result) == "" {
		result = fmt.Sprintf(
			"Task %d finished from subtask %d, which reported no result. Its evidence remains in the agent message chain.",
			tw.taskCtx.TaskID, terminal.GetSubtaskID(),
		)
	}

	tw.rememberTerminalResult(result)

	return tw.closeTaskWithResult(ctx, database.TaskStatusFinished, result)
}

func (tw *taskWorker) rememberTerminalResult(result string) {
	tw.mx.Lock()
	defer tw.mx.Unlock()

	tw.terminalReport = result
}

func (tw *taskWorker) rememberedTerminalResult() string {
	tw.mx.RLock()
	defer tw.mx.RUnlock()

	return tw.terminalReport
}

// fallbackResult finds text a task can publish without the reporter: the result
// an exit tool already produced, or the last completed subtask that has one.
func (tw *taskWorker) fallbackResult(ctx context.Context) string {
	if result := tw.rememberedTerminalResult(); strings.TrimSpace(result) != "" {
		return result
	}

	for _, subtask := range tw.stc.ListSubtasks(ctx) {
		if !subtask.IsCompleted() {
			continue
		}
		result, err := subtask.GetResult(ctx)
		if err == nil && strings.TrimSpace(result) != "" {
			return result
		}
	}

	return ""
}

// closeTaskWithResult commits the task status and a non-empty result in one
// statement, then settles the flow. The exit-tool path and a broken batch both
// end here so neither can leave a running task with an empty result.
func (tw *taskWorker) closeTaskWithResult(
	ctx context.Context, status database.TaskStatus, result string,
) error {
	result = strings.TrimSpace(result)
	if result == "" {
		result = fmt.Sprintf("Task %d closed as %s without a result.", tw.taskCtx.TaskID, status)
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	var (
		task database.Task
		err  error
	)
	switch status {
	case database.TaskStatusFinished:
		task, err = tw.taskCtx.DB.UpdateTaskFinishedResult(writeCtx, database.UpdateTaskFinishedResultParams{
			Result: database.SanitizeUTF8(result),
			ID:     tw.taskCtx.TaskID,
		})
	case database.TaskStatusFailed:
		task, err = tw.taskCtx.DB.UpdateTaskFailedResult(writeCtx, database.UpdateTaskFailedResultParams{
			Result: database.SanitizeUTF8(result),
			ID:     tw.taskCtx.TaskID,
		})
	default:
		return fmt.Errorf("cannot close task %d with status %s and a result", tw.taskCtx.TaskID, status)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			tw.mx.Lock()
			tw.completed = true
			tw.waiting = false
			tw.mx.Unlock()

			return nil
		}

		return fmt.Errorf("failed to close task %d as %s: %w", tw.taskCtx.TaskID, status, err)
	}

	tw.mx.Lock()
	tw.completed = true
	tw.waiting = false
	tw.mx.Unlock()

	// An exit tool concludes the task, not the sibling work that happened to be
	// in flight at the same time. Close those rows before publishing so a
	// finished task never leaves created or running siblings behind.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	if err := tw.finishOutstandingSubtasks(cleanupCtx); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Warn("failed to close outstanding subtasks after closing the task")
	}
	cancelCleanup()

	subtasks, err := tw.taskCtx.DB.GetTaskSubtasks(writeCtx, tw.taskCtx.TaskID)
	if err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Warn("failed to read the closed task's subtasks for publication")
	} else if tw.taskCtx.Publisher != nil {
		tw.taskCtx.Publisher.TaskUpdated(writeCtx, task, subtasks)
	}

	if tw.updater != nil {
		flowStatus, flowErr := tw.flowStatusForTask(writeCtx, status)
		if flowErr != nil {
			logrus.WithError(flowErr).WithField("task_id", tw.taskCtx.TaskID).
				Error("failed to resolve the flow status after closing a task")
		} else if flowErr := tw.updater.SetStatus(writeCtx, flowStatus); flowErr != nil {
			logrus.WithError(flowErr).WithField("task_id", tw.taskCtx.TaskID).
				Error("failed to settle the flow after closing a task")
		}
	}

	return nil
}

// ErrEmptyWriteUp is a reporter run that answered with no text. It is returned
// rather than written up, because a task closed on it is `failed` with an empty
// result: the operator reads a blank instead of the reason the run produced
// nothing, and the status says the work failed without saying at what. The two
// things a reader needs -- that the write-up is what came back empty, and that
// the subtasks and message log still hold what the run did -- cannot be said by
// an empty string.
var ErrEmptyWriteUp = errors.New("the writer returned no text to write up")

// writeResult asks the reporter for the task's write-up and publishes it: the
// result, the task status it implies, and the report message the operator
// reads. Shared with Report, which is the same work asked for on demand
// instead of at the end of the subtask queue.
func (tw *taskWorker) writeResult(ctx context.Context) error {
	jobResult, err := tw.taskCtx.Provider.GetTaskResult(ctx, tw.taskCtx.TaskID)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return tw.closeWhenReporterIsUnavailable(
				ctx, fmt.Errorf("failed to get task %d result: %w", tw.taskCtx.TaskID, err),
			)
		}

		tw.handleInterrupting(err)
		return fmt.Errorf("failed to get task %d result: %w", tw.taskCtx.TaskID, err)
	}

	if jobResult == nil {
		return tw.closeWhenReporterIsUnavailable(
			ctx, fmt.Errorf("failed to get task %d result: %w", tw.taskCtx.TaskID, ErrEmptyWriteUp),
		)
	}

	if strings.TrimSpace(jobResult.Result) == "" {
		// The reporter's own verdict on a blank write-up, which is a failure of
		// the write-up rather than of the work it was meant to describe.
		if !jobResult.Success.Bool() {
			if result := tw.fallbackResult(ctx); strings.TrimSpace(result) != "" {
				return tw.closeTaskWithResult(ctx, database.TaskStatusFinished, result)
			}

			tw.closeWithoutWriteUp(ctx, ErrEmptyWriteUp)

			return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, ErrEmptyWriteUp)
		}

		jobResult.Result = fmt.Sprintf(
			"The writer returned no text for task %d, so its result is empty. "+
				"The work itself is recorded on the task's %d subtask(s) and its message log; read those for what this run did.",
			tw.taskCtx.TaskID, len(tw.stc.ListSubtasks(ctx)),
		)
	}

	var taskStatus database.TaskStatus
	if jobResult.Success.Bool() {
		taskStatus = database.TaskStatusFinished
	} else {
		taskStatus = database.TaskStatusFailed
	}

	if err := tw.SetResult(ctx, jobResult.Result); err != nil {
		tw.handleInterrupting(err)
		return err
	}

	if err := tw.SetStatus(ctx, taskStatus); err != nil {
		tw.handleInterrupting(err)
		return err
	}

	format := database.MsglogResultFormatMarkdown
	_, err = tw.taskCtx.MsgLog.PutTaskMsgResult(
		ctx,
		database.MsglogTypeReport,
		tw.taskCtx.TaskID,
		"", // thinking is empty because agent can't return it
		tw.taskCtx.TaskTitle,
		jobResult.Result,
		format,
	)
	if err != nil {
		tw.handleInterrupting(err)
		return fmt.Errorf("failed to put report for task %d: %w", tw.taskCtx.TaskID, err)
	}

	return nil
}

// closeWhenReporterIsUnavailable keeps a reporter failure from stranding a task
// in running. A subtask conclusion is already the answer the operator needs;
// without one the task closes failed with the reporter error in its result.
func (tw *taskWorker) closeWhenReporterIsUnavailable(ctx context.Context, cause error) error {
	if result := tw.fallbackResult(ctx); strings.TrimSpace(result) != "" {
		logrus.WithContext(ctx).WithError(cause).WithField("task_id", tw.taskCtx.TaskID).
			Warn("reporter is unavailable; closing the task with its completed subtask result")

		return tw.closeTaskWithResult(ctx, database.TaskStatusFinished, result)
	}

	tw.closeWithoutWriteUp(ctx, cause)

	return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
}

// closeWithoutWriteUp closes a task whose write-up came back empty, and puts the
// reason in the result rather than leaving the column blank. The error that ends
// the run is the reason: "the task stopped on an error" is a fact about the run,
// and the run's own error carries the step that gave up. A result that is empty
// is indistinguishable from a flow that did nothing, which is why the column
// cannot be left to the reporter here.
func (tw *taskWorker) closeWithoutWriteUp(ctx context.Context, cause error) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	result := fmt.Sprintf(
		"This task closed without a write-up: %s. The work it did is recorded on its subtasks and in its message log.",
		cause,
	)
	if err := tw.SetResult(writeCtx, result); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to record why a task closed without a write-up")
	}

	if err := tw.SetStatus(writeCtx, database.TaskStatusFailed); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to close a task whose write-up came back empty")
	}

	if _, err := tw.taskCtx.MsgLog.PutTaskMsg(
		writeCtx, database.MsglogTypeReport, tw.taskCtx.TaskID, "", result,
	); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Warn("failed to report why a task closed without a write-up")
	}
}

// ErrTaskAlreadyCompleted is a report asked for on a task that has nothing left
// to write up. It is the caller's mistake rather than a fault, and the retry
// loop in flowWorker.runReport stops on it rather than asking three times.
var ErrTaskAlreadyCompleted = errors.New("task has already completed")

// Report writes the task up on demand, for a task still open -- running or
// waiting alike. The write-up is the one artefact a flow produces that cannot
// be re-derived once the flow is finished, so this exists to ask for it before
// that point.
//
// The caller bounds the run: the context it passes is the whole allowance,
// because a retrying caller must not multiply it.
func (tw *taskWorker) Report(ctx context.Context) error {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "controller.taskWorker.Report")
	defer span.End()

	if tw.IsCompleted() {
		return fmt.Errorf("%w: task %d", ErrTaskAlreadyCompleted, tw.taskCtx.TaskID)
	}

	// Run's first statement, so a report-initiated chain is attributed the same
	// way the ordinary one is.
	ctx = tools.PutAgentContext(ctx, database.MsgchainTypeCommander)

	if err := tw.SetStatus(ctx, database.TaskStatusRunning); err != nil {
		return fmt.Errorf("failed to start reporting task %d: %w", tw.taskCtx.TaskID, err)
	}

	if err := tw.writeResult(ctx); err != nil {
		// Only when the write-up did not already close the task. writeResult
		// commits the status before the report message, so a failure on that
		// last step leaves a task that IS finished -- and resetting it here
		// would un-finish it and buy a second reporter run. This is the same
		// invariant handleInterrupting protects.
		if !tw.IsCompleted() {
			resetCtx := ctx
			if ctx.Err() != nil {
				resetCtx = context.WithoutCancel(ctx)
			}

			if setErr := tw.setStatus(resetCtx, database.TaskStatusWaiting, TaskWaitingUserInput); setErr != nil {
				logrus.WithError(setErr).WithField("task_id", tw.taskCtx.TaskID).
					Error("failed to reset a task whose report could not be written")
			}
		}

		return err
	}

	// A task closed by a report has the same leftovers an ordinary finish
	// closes: writeResult marks the task done without touching subtasks that
	// never ran, and they would sit under a finished task forever.
	return tw.finishOutstandingSubtasks(ctx)
}

// finishOutstandingSubtasks closes any subtask the task did not reach. Shared
// wording with Finish, which does the same before marking the task done.
func (tw *taskWorker) finishOutstandingSubtasks(ctx context.Context) error {
	for _, st := range tw.stc.ListSubtasks(ctx) {
		if st.IsCompleted() {
			continue
		}
		if err := st.Finish(ctx); err != nil {
			return fmt.Errorf("failed to finish subtask %d after reporting: %w", st.GetSubtaskID(), err)
		}
	}

	return nil
}

// handleInterrupting sets this task (and the flow via taskWorker.SetStatus)
// to Waiting when err is context.Canceled or context.DeadlineExceeded. Skips if the task is
// already marked completed in memory (Finished/Failed) so we do not revive a finished task.
func (tw *taskWorker) handleInterrupting(err error) {
	if err == nil {
		return
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if tw.IsCompleted() {
		return
	}

	resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if errSt := tw.setStatus(resetCtx, database.TaskStatusWaiting, TaskWaitingOperatorStop); errSt != nil {
		logrus.WithError(errSt).Warn("failed to set task waiting after run interrupt")
	}
}

func (tw *taskWorker) Finish(ctx context.Context) error {
	if tw.IsCompleted() {
		return fmt.Errorf("task has already completed")
	}

	result, err := tw.GetResult(ctx)
	if err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Warn("failed to read the task result before finishing it")
	}
	if strings.TrimSpace(result) == "" {
		result = tw.fallbackResult(ctx)
	}
	if strings.TrimSpace(result) == "" {
		result = fmt.Sprintf(
			"Task %d was closed without a write-up. Its subtasks and message log record what the run did.",
			tw.taskCtx.TaskID,
		)
	}
	if err := tw.SetResult(ctx, result); err != nil {
		return err
	}

	for _, st := range tw.stc.ListSubtasks(ctx) {
		if !st.IsCompleted() {
			if err := st.Finish(ctx); err != nil {
				return err
			}
		}
	}

	if err := tw.SetStatus(ctx, database.TaskStatusFinished); err != nil {
		return err
	}

	return nil
}

// InvalidateSubtasks evicts subtaskIDs from this task's in-memory subtask
// controller. See flowWorker.InvalidateTaskSubtasks for why this is needed.
func (tw *taskWorker) InvalidateSubtasks(subtaskIDs []int64) {
	tw.stc.InvalidateSubtasks(subtaskIDs)
}
