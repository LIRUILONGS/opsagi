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
		if ctx.Err() != nil {
			return nil, fmt.Errorf("failed to get task title: %w", err)
		}
		fallback := fallbackTaskTitle(flowCtx.Provider.Title(), input)
		logrus.WithContext(ctx).WithError(err).WithField("fallback_title", fallback).
			Warn("failed to generate task title; using fallback title")
		title = fallback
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

func fallbackTaskTitle(flowTitle, input string) string {
	title := strings.Join(strings.Fields(flowTitle), " ")
	if title == "" {
		title = strings.Join(strings.Fields(input), " ")
	}
	runes := []rune(title)
	if len(runes) > 150 {
		title = string(runes[:150])
	}
	if title == "" {
		return "New task"
	}

	return title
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

	// maxSubtaskRounds bounds how many times Run may advance or refine the
	// plan. It must not be derived from the workers a run has ever claimed:
	// ListSubtasks returns every worker loaded from the database, including
	// completed ones from an earlier attempt, so using that count as the loop
	// cap skipped every row created after the first eight workers.
	const maxSubtaskRounds = providers.TasksNumberLimit * 4

	planDrained := false
	for round := 0; round < maxSubtaskRounds; round++ {
		batch, err := tw.stc.PopSubtasks(ctx, tw, tw.subtaskConcurrency())
		if err != nil {
			tw.handleInterrupting(err)
			return err
		}

		var planned []database.Subtask
		if ctx.Err() == nil {
			planned, err = tw.taskCtx.DB.GetTaskPlannedSubtasks(ctx, tw.taskCtx.TaskID)
			if err != nil {
				tw.handleInterrupting(err)
				return fmt.Errorf("failed to check the remaining plan for task %d: %w", tw.taskCtx.TaskID, err)
			}
		}

		// An empty batch means this run has nothing left to hand out, not that
		// the plan is empty. Only the stored plan can say the task is done;
		// closing while rows remain would strand them in created forever.
		if len(batch) == 0 {
			planDrained = ctx.Err() == nil && len(planned) == 0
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

		// Every subtask in the batch has finished and an exit tool concluded one
		// of them, so the task has its answer. Refining would re-plan work the
		// batch already completed.
		if terminal != nil {
			// With subtask concurrency 1 every batch holds a single subtask, and
			// an analyst's finding tool is terminal for that subtask but not for
			// the task. Closing here left the rest of the plan in `created` and
			// was the observed P0-14 failure: one finding, four orphaned steps.
			// Keep the result as a fallback and run the remaining plan.
			//
			// ListSubtasks returns the workers already claimed in this run, not
			// the rows the plan still holds. Query the plan itself: a batch of
			// one leaves every later row unclaimed, and treating that empty
			// worker map as "done" is what orphaned them.
			planned, err := tw.taskCtx.DB.GetTaskPlannedSubtasks(ctx, tw.taskCtx.TaskID)
			if err != nil {
				return fmt.Errorf("failed to check the remaining plan for task %d: %w", tw.taskCtx.TaskID, err)
			}
			if len(planned) > 0 {
				if result, ok := terminalResultOf(terminal); ok {
					tw.rememberTerminalResult(result)
				}

				continue
			}

			return tw.completeFromSubtask(ctx, terminal)
		}

		// pass through if task is waiting from back status propagation
		if tw.IsWaiting() {
			return nil
		} // otherwise subtask is done
		if err := tw.stc.RefineSubtasks(ctx); err != nil {
			if tw.isAutonomous() {
				return tw.failAutonomousTask(ctx,
					fmt.Errorf("failed to refine subtasks list for the task %d: %w", tw.taskCtx.TaskID, err),
					fmt.Sprintf("This task failed because its subtasks could not be refined: %s", err),
				)
			}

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
		if tw.isAutonomous() && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return tw.failAutonomousTask(ctx,
				fmt.Errorf("task %d exceeded its deadline: %w", tw.taskCtx.TaskID, ctx.Err()),
				fmt.Sprintf("Task %d exceeded its deadline. The autonomous flow was closed as failed instead of waiting for an operator.", tw.taskCtx.TaskID),
			)
		}

		tw.handleInterrupting(ctx.Err())

		return nil
	}

	// The loop can end on its round cap right after the last batch of a plan
	// that is now empty. Re-read the plan once before treating that as a
	// runaway: only a stored row may say work is still queued.
	if !planDrained {
		planned, err := tw.taskCtx.DB.GetTaskPlannedSubtasks(ctx, tw.taskCtx.TaskID)
		if err != nil {
			return fmt.Errorf("failed to check the remaining plan for task %d: %w", tw.taskCtx.TaskID, err)
		}
		planDrained = len(planned) == 0
	}

	if !planDrained {
		cause := fmt.Errorf(
			"task %d still has planned subtasks after %d rounds; refusing to close it",
			tw.taskCtx.TaskID, maxSubtaskRounds,
		)
		if tw.isAutonomous() {
			return tw.failAutonomousTask(ctx, cause, fmt.Sprintf(
				"Task %d stopped after %d planning rounds with subtasks still queued. The autonomous flow was closed as failed instead of waiting for an operator.",
				tw.taskCtx.TaskID, maxSubtaskRounds,
			))
		}

		// A run that cannot drain its own plan must not be left reading as
		// running while the flow is parked waiting: the next operator input
		// would create a second task instead of resuming this one.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := tw.setStatus(writeCtx, database.TaskStatusWaiting, TaskWaitingRetryableStop); err != nil {
			logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
				Error("failed to park a task whose plan did not drain; it will keep reading as running")
		}

		return cause
	}

	if !ranAny {
		return tw.parkWithoutSubtasks(ctx)
	}

	if err := tw.writeResult(ctx); err != nil {
		// A result written before the report message failed is already the
		// task's conclusion; unwinding the task here would invite a second
		// reporter run for text the row already holds.
		if tw.IsCompleted() {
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
//
// An autonomous flow has nobody to resume it and no automatic replay by
// default, so the same dead end has to be recorded as failed instead of
// waiting forever.
func (tw *taskWorker) parkWithoutSubtasks(ctx context.Context) error {
	if tw.isAutonomous() {
		return tw.failAutonomousTask(ctx,
			fmt.Errorf("task %d was given no subtasks to run", tw.taskCtx.TaskID),
			fmt.Sprintf("Task %d was given no subtasks to run. The autonomous flow was closed as failed instead of waiting for an operator.", tw.taskCtx.TaskID),
		)
	}

	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := tw.setStatus(writeCtx, database.TaskStatusWaiting, TaskWaitingRetryableStop); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to park a task that got no subtasks; it will keep reading as running")
	}

	return fmt.Errorf("task %d was given no subtasks to run", tw.taskCtx.TaskID)
}

// isAutonomous reports whether this task belongs to an autonomously admitted
// flow. EffectiveMode is copied from the flow row when the worker is loaded,
// so this needs no additional database read.
func (tw *taskWorker) isAutonomous() bool {
	return strings.EqualFold(strings.TrimSpace(tw.taskCtx.EffectiveMode), string(mode.Autonomous))
}

// failAutonomousTask closes a task in autonomous mode instead of leaving it
// waiting for an answer nobody will send. The status write back-propagates to
// the flow, so a failed task never sits under a waiting flow.
func (tw *taskWorker) failAutonomousTask(ctx context.Context, cause error, result string) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := tw.SetResult(writeCtx, database.SanitizeUTF8(result)); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to record why an autonomous task was closed")
	}

	if err := tw.setStatus(writeCtx, database.TaskStatusFailed, ""); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to fail an autonomous task")
		return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
	}

	// A failed task must not leave created, running, or waiting subtasks behind.
	// The watchdog eventually reconciles them, but until then the flow reads as
	// failed while its work still looks live, and an autonomous flow has nobody
	// to resume it. Close them with the same failure status as the task.
	if err := tw.finishOutstandingSubtasksAs(writeCtx, database.SubtaskStatusFailed, func(subtaskID int64) string {
		return fmt.Sprintf(
			"Subtask %d was closed as failed because autonomous task %d stopped before this subtask completed. See the task result for the failure cause.",
			subtaskID, tw.taskCtx.TaskID,
		)
	}); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Warn("failed to close outstanding subtasks of an autonomous task")
	}

	if tw.taskCtx.MsgLog != nil {
		if _, err := tw.taskCtx.MsgLog.PutTaskMsg(
			writeCtx, database.MsglogTypeReport, tw.taskCtx.TaskID, "", result,
		); err != nil {
			logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
				Warn("failed to report why an autonomous task was closed")
		}
	}

	return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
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
	// A missing write-up is not a broken batch: it is work the reporter still
	// owes, and a later report can supply it. It must never turn into a failed
	// task just because a future refactor routes it through this classifier.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrEmptyWriteUp) || errors.Is(err, ErrWriteUpMissing) {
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

// runBatch runs the claimed subtasks together. An exit-tool conclusion is
// recorded but does not cancel its siblings: the task needs every planned step
// to finish before that conclusion becomes its answer. A real subtask error
// still cancels the rest of the batch and wins over a terminal result, and the
// five-second grace period keeps a chain that ignores cancellation from holding
// the task open forever.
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
	case <-allDone:
	case failure := <-failures:
		cancel()
		waitForSiblings()

		return nil, failure
	}

	// The batch finished. A failure takes precedence even when another subtask
	// concluded terminally, and only then does the recorded terminal count.
	select {
	case failure := <-failures:
		return nil, failure
	default:
	}
	select {
	case terminal := <-terminals:
		return terminal, nil
	default:
	}

	return nil, errors.Join(errs...)
}

func (tw *taskWorker) completeFromSubtask(ctx context.Context, terminal SubtaskWorker) error {
	result, _ := terminalResultOf(terminal)
	if !hasTaskWriteUp(result) {
		result = tw.fallbackResult(ctx)
	}

	// Keep the exit conclusion as the fallback before the reporter runs: a
	// reporter that fails or returns no usable text must not lose the answer
	// the commander already produced.
	tw.rememberTerminalResult(result)

	// The reporter is the final layer of the task. Every planned step and
	// sibling has settled and the exit tool has concluded the chain, so this is
	// the last point where it can synthesize the incident report. writeResult
	// falls back to the remembered exit result when the reporter is unavailable.
	if err := tw.writeResult(ctx); err != nil {
		if tw.IsCompleted() {
			return nil
		}

		return err
	}

	return tw.finishOutstandingSubtasksWithReason(ctx, func(subtaskID int64) string {
		return fmt.Sprintf(
			"Subtask %d was closed without a result because task %d finished before this subtask completed. Its evidence remains in the agent message chain.",
			subtaskID, tw.taskCtx.TaskID,
		)
	})
}

func (tw *taskWorker) rememberTerminalResult(result string) {
	if !hasTaskWriteUp(result) {
		result = ""
	}

	tw.mx.Lock()
	defer tw.mx.Unlock()

	tw.terminalReport = result
}

func (tw *taskWorker) rememberedTerminalResult() string {
	tw.mx.RLock()
	defer tw.mx.RUnlock()

	return tw.terminalReport
}

// terminalTaskStatus reports whether a task status is one of the two states a
// task can never leave again.
func terminalTaskStatus(status database.TaskStatus) bool {
	return status == database.TaskStatusFinished || status == database.TaskStatusFailed
}

// writeUpMissingPrefix marks a stored result that is an audit note rather than
// a write-up. The row must never be treated as finished while it holds one.
const writeUpMissingPrefix = "writeup_missing:"

// hasTaskWriteUp reports whether result is real text a reader can use as the
// task's conclusion. Empty strings, the audit notes this package writes when a
// write-up is missing, and the legacy "closed without a write-up" placeholders
// are not write-ups.
func hasTaskWriteUp(result string) bool {
	result = strings.TrimSpace(result)
	if result == "" || strings.HasPrefix(result, writeUpMissingPrefix) {
		return false
	}
	if strings.Contains(result, "was closed without a write-up") ||
		strings.Contains(result, "returned no text for task") {
		return false
	}

	return true
}

// terminalTaskWriteUpFallback is the audit text stored when a task is closed without
// a write-up. It deliberately names the state so a later reader can tell a
// missing report from a report whose text was empty.
func terminalTaskWriteUpFallback(taskID int64, status database.TaskStatus) string {
	switch status {
	case database.TaskStatusFinished:
		return fmt.Sprintf(
			"%s Task %d was finalized without a usable write-up. Its subtask results and message log record what the run did.",
			writeUpMissingPrefix, taskID,
		)
	case database.TaskStatusFailed:
		return fmt.Sprintf(
			"%s Task %d failed without a usable write-up. Its subtask results and message log record what the run did.",
			writeUpMissingPrefix, taskID,
		)
	default:
		return fmt.Sprintf(
			"%s Task %d has no usable write-up yet. Its subtask results and message log record what the run did; retry the report to replace this note.",
			writeUpMissingPrefix, taskID,
		)
	}
}

// fallbackResult finds text a task can publish without the reporter: the task's
// own committed result first (a crash between SetResult and SetStatus must not
// lose it), then the result an exit tool produced, then a completed subtask
// that has one. Audit notes are never returned as a write-up.
func (tw *taskWorker) fallbackResult(ctx context.Context) string {
	if result, err := tw.GetResult(ctx); err == nil && hasTaskWriteUp(result) {
		return strings.TrimSpace(result)
	}

	if result := tw.rememberedTerminalResult(); strings.TrimSpace(result) != "" {
		return strings.TrimSpace(result)
	}

	for _, subtask := range tw.stc.ListSubtasks(ctx) {
		if !subtask.IsCompleted() {
			continue
		}
		result, err := subtask.GetResult(ctx)
		if err == nil && hasTaskWriteUp(result) {
			return strings.TrimSpace(result)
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
	if !hasTaskWriteUp(result) {
		result = tw.fallbackResult(ctx)
	}
	if !hasTaskWriteUp(result) {
		result = terminalTaskWriteUpFallback(tw.taskCtx.TaskID, status)
		if status == database.TaskStatusFinished {
			status = database.TaskStatusFailed
		}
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

	// A task closes only after its batch has settled, but a sibling that ignored
	// cancellation may still be running. Close those rows before publishing so a
	// finished task never leaves created or running siblings behind.
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	outstandingReason := func(subtaskID int64) string {
		if status == database.TaskStatusFailed {
			return fmt.Sprintf(
				"Subtask %d was closed without a result because task %d failed before this subtask completed. See the task result for the failure cause.",
				subtaskID, tw.taskCtx.TaskID,
			)
		}

		return fmt.Sprintf(
			"Subtask %d was closed without a result because task %d finished before this subtask completed. Its evidence remains in the agent message chain.",
			subtaskID, tw.taskCtx.TaskID,
		)
	}
	subtaskStatus := database.SubtaskStatusFinished
	if status == database.TaskStatusFailed {
		subtaskStatus = database.SubtaskStatusFailed
	}
	if err := tw.finishOutstandingSubtasksAs(cleanupCtx, subtaskStatus, outstandingReason); err != nil {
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

// closeStoredTask applies the terminal-result invariant to direct database
// close paths (flow finalization and watchdog reconciliation), which do not go
// through taskWorker.Finish. The result write always precedes the status write
// so a partial failure can be retried without losing the conclusion, and an
// existing result is never replaced by a fallback.
func closeStoredTask(
	ctx context.Context,
	db database.Querier,
	task database.Task,
	status database.TaskStatus,
	missingResult string,
) (database.Task, error) {
	if !terminalTaskStatus(status) {
		return database.Task{}, fmt.Errorf(
			"cannot close task %d with non-terminal status %s", task.ID, status,
		)
	}

	latest, err := db.GetTask(ctx, task.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return database.Task{}, nil
		}

		return database.Task{}, fmt.Errorf("failed to read task %d before closing it: %w", task.ID, err)
	}

	if !hasTaskWriteUp(latest.Result) {
		// A task without a usable write-up cannot be finished: that is the
		// P0-1 shape the operator sees as a concluded run with nothing to read.
		// Any non-terminal row (created/running/waiting) closes as failed with
		// an auditable note. An already-terminal row keeps its historical status
		// and only gets the result backfilled, so a watchdog sweep cannot keep
		// rewriting old state.
		requestedStatus := status
		auditStatus := status
		if terminalTaskStatus(latest.Status) {
			auditStatus = latest.Status
		} else if auditStatus == database.TaskStatusFinished {
			auditStatus = database.TaskStatusFailed
		}
		if strings.TrimSpace(missingResult) == "" {
			missingResult = terminalTaskWriteUpFallback(latest.ID, auditStatus)
		}

		// Only an actually empty result needs a fallback. The conditional
		// UPDATE is the arbiter: if a concurrent writer filled the column after
		// our read, it returns sql.ErrNoRows and we reload that real result
		// instead of overwriting it.
		if strings.TrimSpace(latest.Result) == "" {
			for attempt := 0; ; attempt++ {
				updated, updateErr := db.UpdateTaskResultIfEmpty(ctx, database.UpdateTaskResultIfEmptyParams{
					Result: database.SanitizeUTF8(missingResult),
					ID:     latest.ID,
				})
				if updateErr == nil {
					latest = updated
					break
				}
				if !errors.Is(updateErr, sql.ErrNoRows) {
					return database.Task{}, fmt.Errorf("failed to record a result for task %d: %w", latest.ID, updateErr)
				}

				latest, err = db.GetTask(ctx, task.ID)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return database.Task{}, nil
					}
					return database.Task{}, fmt.Errorf("failed to reread task %d after a concurrent result write: %w", task.ID, err)
				}
				if strings.TrimSpace(latest.Result) != "" {
					break
				}
				if attempt >= 1 {
					return database.Task{}, fmt.Errorf("failed to record a result for task %d after concurrent empty updates", task.ID)
				}
			}
		}

		// If the conditional write lost to a real result, the task may close
		// with the caller's requested status. If it only has the audit note,
		// a live task that produced no write-up closes as failed.
		if hasTaskWriteUp(latest.Result) {
			status = requestedStatus
		} else {
			status = auditStatus
		}
	}

	// A row that already reached a terminal state keeps it. The result backfill
	// above still applies to legacy rows closed with an empty result.
	if terminalTaskStatus(latest.Status) {
		return latest, nil
	}

	updated, err := db.UpdateTaskStatus(ctx, database.UpdateTaskStatusParams{
		Status: status,
		ID:     latest.ID,
	})
	if err != nil {
		return database.Task{}, fmt.Errorf("failed to update task %d status to %s: %w", latest.ID, status, err)
	}

	return updated, nil
}

// ErrEmptyWriteUp is a reporter run that answered with no text. It is returned
// rather than written up, because a task closed on it is `failed` with an empty
// result: the operator reads a blank instead of the reason the run produced
// nothing, and the status says the work failed without saying at what. The two
// things a reader needs -- that the write-up is what came back empty, and that
// the subtasks and message log still hold what the run did -- cannot be said by
// an empty string.
var ErrEmptyWriteUp = errors.New("the writer returned no text to write up")

// ErrWriteUpMissing is a task asked to finish while it holds no usable
// write-up. It is retryable: Finish leaves the task open so a later report can
// supply the write-up instead of closing the row with a placeholder.
var ErrWriteUpMissing = errors.New("task has no usable write-up")

// reporterUnverifiedAuditNote preserves the meaning of success=false after a
// complete report has been delivered. The task still closes as finished because
// the report itself is usable, but the diagnostic/remediation uncertainty must
// remain visible to operators and audits.
const reporterUnverifiedAuditNote = "Reporter audit: success=false (diagnosis unverified or remediation incomplete). " +
	"The full report above was delivered, so the task was closed as finished."

func appendReporterUnverifiedAudit(report string) string {
	return strings.TrimRight(report, " \t\r\n") + "\n\n---\n\n" + reporterUnverifiedAuditNote
}

// writeResult asks the reporter for the task's write-up and publishes it: the
// result, the task closure it enables, and the report message the operator
// reads. A complete report closes the task as finished regardless of the
// reporter's success flag: success=false describes an unverified diagnosis or
// incomplete remediation and is retained as an audit note, not a failed task.
// Shared with Report, which is the same work asked for on demand instead of at
// the end of the subtask queue.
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

	if !hasTaskWriteUp(jobResult.Result) {
		// A reporter that returns no usable text must not close the task. A
		// committed result from an earlier attempt, or a subtask conclusion, is
		// still a valid answer; without one the task stays resumable and the
		// audit note records why, so a later report can replace it.
		if result := tw.fallbackResult(ctx); hasTaskWriteUp(result) {
			return tw.closeTaskWithResult(ctx, database.TaskStatusFinished, result)
		}

		return tw.parkWithoutWriteUp(ctx, ErrEmptyWriteUp)
	}

	// The reporter's deliverable is the report, not the confidence of its
	// diagnosis. A complete report with success=false must not turn a delivered
	// task into failed; keep the unverified/failure semantics in the report and
	// close the task as finished.
	report := jobResult.Result
	if jobResult.Success != nil && !jobResult.Success.Bool() {
		report = appendReporterUnverifiedAudit(report)
		logrus.WithContext(ctx).WithField("task_id", tw.taskCtx.TaskID).
			Warn("reporter returned success=false for a complete report; closing the task as finished with an unverified/failure audit note")
	}

	if err := tw.SetResult(ctx, report); err != nil {
		tw.handleInterrupting(err)
		return err
	}

	if err := tw.SetStatus(ctx, database.TaskStatusFinished); err != nil {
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
		report,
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
// without one the task is parked as retryable with an audit note in result.
func (tw *taskWorker) closeWhenReporterIsUnavailable(ctx context.Context, cause error) error {
	if result := tw.fallbackResult(ctx); hasTaskWriteUp(result) {
		logrus.WithContext(ctx).WithError(cause).WithField("task_id", tw.taskCtx.TaskID).
			Warn("reporter is unavailable; closing the task with its completed subtask result")

		return tw.closeTaskWithResult(ctx, database.TaskStatusFinished, result)
	}

	return tw.parkWithoutWriteUp(ctx, cause)
}

// parkWithoutWriteUp keeps a task whose reporter produced no usable text
// resumable. It records an audit note in the result before parking the task as
// waiting, so the row is never blank and a later Report call can replace the
// note with the real write-up. The status and result writes use a detached
// context because the reporter error may have arrived with the caller's
// context already cancelled.
func (tw *taskWorker) parkWithoutWriteUp(ctx context.Context, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	autonomous := tw.isAutonomous()

	result := fmt.Sprintf(
		"%s Task %d has no usable write-up: %s. The task remains resumable; retry the report to replace this note. Its subtask results and message log record what the run did.",
		writeUpMissingPrefix, tw.taskCtx.TaskID, cause,
	)
	if autonomous {
		result = fmt.Sprintf(
			"%s Task %d has no usable write-up: %s. The autonomous flow was closed as failed instead of waiting for an operator; its subtask results and message log record what the run did.",
			writeUpMissingPrefix, tw.taskCtx.TaskID, cause,
		)
	}
	if err := tw.SetResult(writeCtx, database.SanitizeUTF8(result)); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to record why a task has no write-up")

		return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
	}

	status := database.TaskStatusWaiting
	reason := TaskWaitingRetryableStop
	if autonomous {
		status = database.TaskStatusFailed
		reason = ""
	}

	if err := tw.setStatus(writeCtx, status, reason); err != nil {
		logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
			Error("failed to close a task whose write-up is missing")

		return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
	}

	if autonomous {
		if err := tw.finishOutstandingSubtasksAs(writeCtx, database.SubtaskStatusFailed, func(subtaskID int64) string {
			return fmt.Sprintf(
				"Subtask %d was closed as failed because autonomous task %d had no usable write-up. See the task result for the failure cause.",
				subtaskID, tw.taskCtx.TaskID,
			)
		}); err != nil {
			logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
				Warn("failed to close outstanding subtasks of an autonomous task without a write-up")
		}
	}

	if tw.taskCtx.MsgLog != nil {
		if _, err := tw.taskCtx.MsgLog.PutTaskMsg(
			writeCtx, database.MsglogTypeReport, tw.taskCtx.TaskID, "", result,
		); err != nil {
			logrus.WithError(err).WithField("task_id", tw.taskCtx.TaskID).
				Warn("failed to report why a task has no write-up")
		}
	}

	return fmt.Errorf("task %d: %w", tw.taskCtx.TaskID, cause)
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
		if !tw.IsCompleted() && !tw.IsWaiting() {
			resetCtx := ctx
			if ctx.Err() != nil {
				resetCtx = context.WithoutCancel(ctx)
			}

			if setErr := tw.setStatus(resetCtx, database.TaskStatusWaiting, TaskWaitingRetryableStop); setErr != nil {
				logrus.WithError(setErr).WithField("task_id", tw.taskCtx.TaskID).
					Error("failed to reset a task whose report could not be written")
			}
		}

		return err
	}

	// A task closed by a report has the same leftovers an ordinary finish
	// closes: writeResult marks the task done without touching subtasks that
	// never ran, and they would sit under a finished task forever.
	return tw.finishOutstandingSubtasksWithReason(ctx, func(subtaskID int64) string {
		return fmt.Sprintf(
			"Subtask %d was closed without a result because task %d was reported and closed before this subtask completed. Its evidence remains in the agent message chain.",
			subtaskID, tw.taskCtx.TaskID,
		)
	})
}

// finishOutstandingSubtasks closes any subtask the task did not reach using the
// default fallback reason. Callers with path context use
// finishOutstandingSubtasksWithReason so the result explains why it was closed.
func (tw *taskWorker) finishOutstandingSubtasks(ctx context.Context) error {
	return tw.finishOutstandingSubtasksAs(ctx, database.SubtaskStatusFinished, nil)
}

// finishOutstandingSubtasksWithReason closes every open subtask after ensuring
// it has a non-empty result. The result write precedes the status write so no
// subtask can reach a terminal state with an empty result.
func (tw *taskWorker) finishOutstandingSubtasksWithReason(
	ctx context.Context,
	reason func(subtaskID int64) string,
) error {
	return tw.finishOutstandingSubtasksAs(ctx, database.SubtaskStatusFinished, reason)
}

// finishOutstandingSubtasksAs closes every open subtask with the status the
// parent task is closing with. An open step under a failed task is a failed
// step: marking it finished hides the failure and reports work that never ran
// as done.
func (tw *taskWorker) finishOutstandingSubtasksAs(
	ctx context.Context,
	status database.SubtaskStatus,
	reason func(subtaskID int64) string,
) error {
	if !terminalSubtaskStatus(status) {
		return fmt.Errorf("cannot close outstanding subtasks with non-terminal status %s", status)
	}

	for _, st := range tw.stc.ListSubtasks(ctx) {
		if st.IsCompleted() {
			continue
		}

		fallback := ""
		if reason != nil {
			fallback = reason(st.GetSubtaskID())
		}
		if err := ensureSubtaskTerminalResult(ctx, st, status, fallback); err != nil {
			return fmt.Errorf("failed to record a result for outstanding subtask %d: %w", st.GetSubtaskID(), err)
		}
		if err := st.SetStatus(ctx, status); err != nil {
			return fmt.Errorf("failed to close subtask %d as %s: %w", st.GetSubtaskID(), status, err)
		}
	}

	// ListSubtasks only knows the workers this process loaded or claimed. A row
	// the planner created but no worker ever took is absent from that map, and
	// leaving it created or running under a terminal task is an orphan no
	// restart revisits. Reconcile the stored rows as well; closeStoredSubtask
	// re-reads each row, keeps an existing result, and is idempotent.
	stored, err := tw.taskCtx.DB.GetTaskSubtasks(ctx, tw.taskCtx.TaskID)
	if err != nil {
		return fmt.Errorf("failed to list stored subtasks for task %d: %w", tw.taskCtx.TaskID, err)
	}

	for _, subtask := range stored {
		if terminalSubtaskStatus(subtask.Status) && strings.TrimSpace(subtask.Result) != "" {
			continue
		}

		closeStatus := status
		if terminalSubtaskStatus(subtask.Status) {
			closeStatus = subtask.Status
		}

		fallback := ""
		if terminalSubtaskStatus(subtask.Status) {
			fallback = terminalSubtaskFallback(subtask.ID, subtask.Status)
		} else if reason != nil {
			fallback = reason(subtask.ID)
		}
		if _, err := closeStoredSubtask(ctx, tw.taskCtx.DB, subtask, closeStatus, fallback); err != nil {
			return fmt.Errorf("failed to close stored subtask %d: %w", subtask.ID, err)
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
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("failed to read task %d result before finishing it: %w", tw.taskCtx.TaskID, err)
	}
	if !hasTaskWriteUp(result) {
		result = tw.fallbackResult(ctx)
	}
	if !hasTaskWriteUp(result) {
		return tw.parkWithoutWriteUp(ctx, ErrWriteUpMissing)
	}
	if err := tw.SetResult(ctx, result); err != nil {
		return err
	}

	if err := tw.finishOutstandingSubtasksWithReason(ctx, func(subtaskID int64) string {
		return fmt.Sprintf(
			"Subtask %d was closed without a result because flow %d finished before this subtask completed. Its evidence remains in the agent message chain.",
			subtaskID, tw.taskCtx.FlowID,
		)
	}); err != nil {
		return err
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
