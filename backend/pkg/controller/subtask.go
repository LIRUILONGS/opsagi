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
	obs "opsagi/pkg/observability"
	"opsagi/pkg/providers"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
)

type TaskUpdater interface {
	SetStatus(ctx context.Context, status database.TaskStatus) error
}

type SubtaskWorker interface {
	GetMsgChainID() int64
	GetSubtaskID() int64
	GetTaskID() int64
	GetFlowID() int64
	GetUserID() int64
	GetTitle() string
	GetDescription() string
	IsCompleted() bool
	IsWaiting() bool
	WaitingSince() time.Time
	GetStatus(ctx context.Context) (database.SubtaskStatus, error)
	SetStatus(ctx context.Context, status database.SubtaskStatus) error
	GetResult(ctx context.Context) (string, error)
	SetResult(ctx context.Context, result string) error
	PutInput(ctx context.Context, input string) error
	Run(ctx context.Context) error
	Finish(ctx context.Context) error
}

type subtaskWorker struct {
	mx             *sync.RWMutex
	subtaskCtx     *SubtaskContext
	updater        TaskUpdater
	completed      bool
	waiting        bool
	waitingSince   time.Time
	terminalDone   bool
	terminalReport string
}

func NewSubtaskWorker(
	ctx context.Context,
	taskCtx *TaskContext,
	subtask database.Subtask,
	updater TaskUpdater,
) (SubtaskWorker, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "controller.NewSubtaskWorker")
	defer span.End()

	role, err := normalizeAssignedRole(ctx, subtask.AssignedRole)
	if err != nil {
		return nil, fmt.Errorf("subtask %d: %w", subtask.ID, err)
	}

	msgChainID, err := taskCtx.Provider.PrepareAgentChain(ctx, taskCtx.TaskID, subtask.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare primary agent chain for subtask %d: %w", subtask.ID, err)
	}

	return &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:         msgChainID,
			SubtaskID:          subtask.ID,
			SubtaskTitle:       subtask.Title,
			SubtaskDescription: subtask.Description,
			AssignedRole:       role,
			TaskContext:        *taskCtx,
		},
		updater:   updater,
		completed: false,
		waiting:   false,
	}, nil
}

func LoadSubtaskWorker(
	ctx context.Context,
	subtask database.Subtask,
	taskCtx *TaskContext,
	updater TaskUpdater,
) (SubtaskWorker, error) {
	ctx, span := obs.Observer.NewSpan(ctx, obs.SpanKindInternal, "controller.LoadSubtaskWorker")
	defer span.End()

	role, err := normalizeAssignedRole(ctx, subtask.AssignedRole)
	if err != nil {
		return nil, fmt.Errorf("subtask %d: %w", subtask.ID, err)
	}

	var completed, waiting bool
	switch subtask.Status {
	case database.SubtaskStatusFinished, database.SubtaskStatusFailed:
		completed = true
	case database.SubtaskStatusWaiting:
		waiting = true
	case database.SubtaskStatusRunning:
		// if subtask is running, it means that it was not finished by previous run
		// so we need to set it to created and continue from the beginning
		updated, updateErr := taskCtx.DB.UpdateSubtaskStatus(ctx, database.UpdateSubtaskStatusParams{
			Status: database.SubtaskStatusCreated,
			ID:     subtask.ID,
		})
		if updateErr != nil {
			return nil, fmt.Errorf("failed to update subtask %d status to created: %w", subtask.ID, updateErr)
		}
		subtask = updated
	case database.SubtaskStatusCreated:
		return nil, fmt.Errorf("subtask %d has created yet: %w", subtask.ID, ErrNothingToLoad)
	default:
		return nil, fmt.Errorf("unexpected subtask status: %s", subtask.Status)
	}

	msgChains, err := taskCtx.DB.GetSubtaskTypeMsgChains(ctx, database.GetSubtaskTypeMsgChainsParams{
		SubtaskID: database.Int64ToNullInt64(&subtask.ID),
		Type:      database.MsgchainType(role),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get subtask primary msg chains for subtask %d: %w", subtask.ID, err)
	}

	if len(msgChains) == 0 {
		return nil, fmt.Errorf("subtask %d has no msg chains: %w", subtask.ID, ErrNothingToLoad)
	}

	return &subtaskWorker{
		mx: &sync.RWMutex{},
		subtaskCtx: &SubtaskContext{
			MsgChainID:         msgChains[0].ID,
			SubtaskID:          subtask.ID,
			SubtaskTitle:       subtask.Title,
			SubtaskDescription: subtask.Description,
			AssignedRole:       role,
			TaskContext:        *taskCtx,
		},
		updater:   updater,
		completed: completed,
		waiting:   waiting,
	}, nil
}

// normalizeAssignedRole rejects a missing or unknown persisted owner. The
// migration backfilled historical rows to commander, so silently defaulting a
// blank row here would only hide corruption and create a second commander.
func normalizeAssignedRole(ctx context.Context, role string) (string, error) {
	canonical, err := tools.RequireRole(role)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).WithField("assigned_role", role).
			Error("invalid subtask role")
		return "", err
	}

	return canonical, nil
}

func (stw *subtaskWorker) GetMsgChainID() int64 {
	return stw.subtaskCtx.MsgChainID
}

func (stw *subtaskWorker) GetSubtaskID() int64 {
	return stw.subtaskCtx.SubtaskID
}

func (stw *subtaskWorker) GetTaskID() int64 {
	return stw.subtaskCtx.TaskID
}

func (stw *subtaskWorker) GetFlowID() int64 {
	return stw.subtaskCtx.FlowID
}

func (stw *subtaskWorker) GetUserID() int64 {
	return stw.subtaskCtx.UserID
}

func (stw *subtaskWorker) GetTitle() string {
	return stw.subtaskCtx.SubtaskTitle
}

func (stw *subtaskWorker) GetDescription() string {
	return stw.subtaskCtx.SubtaskDescription
}

func (stw *subtaskWorker) IsCompleted() bool {
	stw.mx.RLock()
	defer stw.mx.RUnlock()

	return stw.completed
}

// terminalResult reports a subtask that an exit tool concluded and the text its
// task should publish. Failed and waiting subtasks have no terminal result.
func (stw *subtaskWorker) terminalResult() (string, bool) {
	stw.mx.RLock()
	defer stw.mx.RUnlock()

	// Analyst and triage exit tools close one investigation step, not the
	// task. Only the commander's diagnosis / optimization result is a task
	// conclusion, and even that waits for the remaining plan in task.Run.
	if !strings.EqualFold(strings.TrimSpace(stw.subtaskCtx.AssignedRole), tools.CommanderRoleName) {
		return "", false
	}

	return stw.terminalReport, stw.terminalDone
}

func (stw *subtaskWorker) markTerminalDone(result string) {
	stw.mx.Lock()
	defer stw.mx.Unlock()

	stw.terminalDone = true
	stw.terminalReport = result
	stw.completed = true
	stw.waiting = false
	stw.waitingSince = time.Time{}
}

// terminalSubtaskStatus reports whether status is a final state for a subtask.
func terminalSubtaskStatus(status database.SubtaskStatus) bool {
	return status == database.SubtaskStatusFinished || status == database.SubtaskStatusFailed
}

// terminalSubtaskFallback keeps the terminal-result invariant when a caller
// closes a subtask without a path-specific explanation.
func terminalSubtaskFallback(subtaskID int64, status database.SubtaskStatus) string {
	switch status {
	case database.SubtaskStatusFinished:
		return fmt.Sprintf(
			"Subtask %d finished without a written result. Its evidence remains in the agent message chain.",
			subtaskID,
		)
	case database.SubtaskStatusFailed:
		return fmt.Sprintf(
			"Subtask %d failed without a written result. Its evidence remains in the agent message chain.",
			subtaskID,
		)
	default:
		return fmt.Sprintf(
			"Subtask %d was closed as %s without a written result. Its evidence remains in the agent message chain.",
			subtaskID, status,
		)
	}
}

// ensureSubtaskTerminalResult writes a reason only when the subtask has no
// result yet. An existing result is never overwritten. A read failure stops the
// close instead of risking replacing text the row may already hold.
func ensureSubtaskTerminalResult(
	ctx context.Context,
	subtask SubtaskWorker,
	status database.SubtaskStatus,
	fallback string,
) error {
	if !terminalSubtaskStatus(status) {
		return nil
	}

	result, err := subtask.GetResult(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return fmt.Errorf("failed to read result of subtask %d before closing it: %w", subtask.GetSubtaskID(), err)
	}
	if strings.TrimSpace(result) != "" {
		return nil
	}

	if strings.TrimSpace(fallback) == "" {
		fallback = terminalSubtaskFallback(subtask.GetSubtaskID(), status)
	}
	if err := subtask.SetResult(ctx, database.SanitizeUTF8(fallback)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return fmt.Errorf("failed to record a result for subtask %d before closing it: %w", subtask.GetSubtaskID(), err)
	}

	return nil
}

// closeStoredSubtask applies the terminal-result invariant to direct database
// close paths (flow finalization and watchdog reconciliation), which do not go
// through subtaskWorker.SetStatus. The result write always precedes the status
// write so a partial failure can be retried without losing the conclusion.
func closeStoredSubtask(
	ctx context.Context,
	db database.Querier,
	subtask database.Subtask,
	status database.SubtaskStatus,
	missingResult string,
) (database.Subtask, error) {
	if !terminalSubtaskStatus(status) {
		return database.Subtask{}, fmt.Errorf(
			"cannot close subtask %d with non-terminal status %s", subtask.ID, status,
		)
	}

	// The caller's subtask is a snapshot taken before any closure work began.
	// A sibling or the agent itself may have written a result in the meantime,
	// so decide from the current row rather than overwriting a conclusion with a
	// fallback. A missing row means another path already removed the subtask and
	// there is nothing left to close.
	latest, err := db.GetSubtask(ctx, subtask.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return database.Subtask{}, nil
		}

		return database.Subtask{}, fmt.Errorf("failed to read subtask %d before closing it: %w", subtask.ID, err)
	}

	if strings.TrimSpace(latest.Result) == "" {
		if strings.TrimSpace(missingResult) == "" {
			missingResult = terminalSubtaskFallback(latest.ID, status)
		}

		// The conditional UPDATE only fills an empty result. A concurrent
		// writer can win between the read above and this write; sql.ErrNoRows
		// then means the stored row already has a real result, which must be
		// reloaded and preserved rather than overwritten by a fallback.
		for attempt := 0; ; attempt++ {
			updated, updateErr := db.UpdateSubtaskResultIfEmpty(ctx, database.UpdateSubtaskResultIfEmptyParams{
				Result: database.SanitizeUTF8(missingResult),
				ID:     latest.ID,
			})
			if updateErr == nil {
				latest = updated
				break
			}
			if !errors.Is(updateErr, sql.ErrNoRows) {
				return database.Subtask{}, fmt.Errorf("failed to record a result for subtask %d: %w", latest.ID, updateErr)
			}

			latest, err = db.GetSubtask(ctx, subtask.ID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return database.Subtask{}, nil
				}
				return database.Subtask{}, fmt.Errorf("failed to reread subtask %d after a concurrent result write: %w", subtask.ID, err)
			}
			if strings.TrimSpace(latest.Result) != "" {
				break
			}
			if attempt >= 1 {
				return database.Subtask{}, fmt.Errorf("failed to record a result for subtask %d after concurrent empty updates", subtask.ID)
			}
		}
	}

	// The row may have reached a terminal state between the caller's list and
	// this read. Re-writing the same status is unnecessary and would only bump
	// updated_at; the result backfill above still applies to legacy empty rows.
	if terminalSubtaskStatus(latest.Status) {
		return latest, nil
	}

	updated, err := db.UpdateSubtaskStatus(ctx, database.UpdateSubtaskStatusParams{
		Status: status,
		ID:     latest.ID,
	})
	if err != nil {
		return database.Subtask{}, fmt.Errorf(
			"failed to update subtask %d status to %s: %w", latest.ID, status, err,
		)
	}

	return updated, nil
}

// finishFromCommittedExit reads back the exit result and confirms the finished
// status. The provider commits both in one statement, so a chain that errors
// while unwinding after that commit must not replace the conclusion with a
// failed status.
func (stw *subtaskWorker) finishFromCommittedExit(ctx context.Context) (string, error) {
	subtaskID := stw.subtaskCtx.SubtaskID
	doneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	result, err := stw.GetResult(doneCtx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf(
			"failed to read the result of subtask %d after its exit tool committed it: %w", subtaskID, err,
		)
	}
	if strings.TrimSpace(result) == "" {
		result = terminalSubtaskFallback(subtaskID, database.SubtaskStatusFinished)
		if setErr := stw.SetResult(doneCtx, database.SanitizeUTF8(result)); setErr != nil && !errors.Is(setErr, sql.ErrNoRows) {
			return "", fmt.Errorf("failed to record a fallback result for subtask %d: %w", subtaskID, setErr)
		}
	}

	if err := stw.SetStatus(doneCtx, database.SubtaskStatusFinished); err != nil {
		if status, statusErr := stw.GetStatus(doneCtx); statusErr == nil && status == database.SubtaskStatusFinished {
			logrus.WithError(err).WithField("subtask_id", subtaskID).
				Warn("subtask status write failed after the exit tool had already committed it")
		} else {
			return "", fmt.Errorf("failed to set subtask %d status to finished: %w", subtaskID, err)
		}
	}

	stw.markTerminalDone(result)

	return result, nil
}

func (stw *subtaskWorker) IsWaiting() bool {
	stw.mx.RLock()
	defer stw.mx.RUnlock()

	return stw.waiting
}

// WaitingSince reports when the subtask started waiting for an answer; the zero time
// means it is not waiting. Answers go to the question that has been open the longest.
func (stw *subtaskWorker) WaitingSince() time.Time {
	stw.mx.RLock()
	defer stw.mx.RUnlock()

	return stw.waitingSince
}

func (stw *subtaskWorker) GetStatus(ctx context.Context) (database.SubtaskStatus, error) {
	subtask, err := stw.subtaskCtx.DB.GetSubtask(ctx, stw.subtaskCtx.SubtaskID)
	if err != nil {
		return database.SubtaskStatusFailed, err
	}

	return subtask.Status, nil
}

func (stw *subtaskWorker) SetStatus(ctx context.Context, status database.SubtaskStatus) error {
	// A sibling can still be unwinding after an exit tool closed the task.
	// Do not let it move its own row back to running or waiting under a task
	// that is already terminal; the task's close path will mark it finished.
	if status == database.SubtaskStatusRunning || status == database.SubtaskStatusWaiting {
		if checker, ok := stw.updater.(interface{ IsCompleted() bool }); ok && checker.IsCompleted() {
			logrus.WithContext(ctx).WithFields(logrus.Fields{
				"subtask_id":       stw.subtaskCtx.SubtaskID,
				"requested_status": status,
			}).Debug("a sibling subtask tried to reopen its task; ignored")

			return nil
		}
	}

	// A terminal subtask without a result is indistinguishable from one that
	// produced nothing. Enforce the invariant immediately before the status
	// write so every path through SetStatus preserves an existing result and
	// writes a fallback when one is missing.
	if terminalSubtaskStatus(status) {
		if err := ensureSubtaskTerminalResult(ctx, stw, status, ""); err != nil {
			return err
		}
	}

	_, err := stw.subtaskCtx.DB.UpdateSubtaskStatus(ctx, database.UpdateSubtaskStatusParams{
		Status: status,
		ID:     stw.subtaskCtx.SubtaskID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Replacement can delete the row before this stale worker finishes.
			// Treat it as complete to keep task shutdown idempotent.
			logrus.WithContext(ctx).WithFields(logrus.Fields{
				"subtask_id":       stw.subtaskCtx.SubtaskID,
				"requested_status": status,
			}).Warn("subtask no longer exists in the database, treating as already finished")

			stw.mx.Lock()
			stw.completed = true
			stw.waiting = false
			stw.waitingSince = time.Time{}
			stw.mx.Unlock()

			return nil
		}

		return fmt.Errorf("failed to set subtask %d status: %w", stw.subtaskCtx.SubtaskID, err)
	}

	stw.mx.Lock()
	defer stw.mx.Unlock()

	switch status {
	case database.SubtaskStatusRunning:
		stw.completed = false
		stw.waiting = false
		stw.waitingSince = time.Time{}
		err = stw.updater.SetStatus(ctx, database.TaskStatusRunning)
	case database.SubtaskStatusWaiting:
		stw.completed = false
		stw.waiting = true
		stw.waitingSince = time.Now()
		err = stw.updater.SetStatus(ctx, database.TaskStatusWaiting)
	case database.SubtaskStatusFinished, database.SubtaskStatusFailed:
		stw.completed = true
		stw.waiting = false
		stw.waitingSince = time.Time{}
		// statuses Finished and Failed will be produced by stack from Run function call
	default:
		// status Created is not possible to set by this call
		return fmt.Errorf("unsupported subtask status: %s", status)
	}
	if err != nil {
		return fmt.Errorf("failed to set task status in back propagation: %w", err)
	}

	return nil
}

func (stw *subtaskWorker) GetResult(ctx context.Context) (string, error) {
	subtask, err := stw.subtaskCtx.DB.GetSubtask(ctx, stw.subtaskCtx.SubtaskID)
	if err != nil {
		return "", err
	}

	return subtask.Result, nil
}

func (stw *subtaskWorker) SetResult(ctx context.Context, result string) error {
	_, err := stw.subtaskCtx.DB.UpdateSubtaskResult(ctx, database.UpdateSubtaskResultParams{
		Result: result,
		ID:     stw.subtaskCtx.SubtaskID,
	})
	if err != nil {
		return fmt.Errorf("failed to set subtask %d result: %w", stw.subtaskCtx.SubtaskID, err)
	}

	return nil
}

func (stw *subtaskWorker) PutInput(ctx context.Context, input string) error {
	if stw.IsCompleted() {
		return fmt.Errorf("subtask has already completed")
	}

	if !stw.IsWaiting() {
		return fmt.Errorf("subtask is not waiting, run first")
	}

	err := stw.subtaskCtx.Provider.PutInputToAgentChain(ctx, stw.subtaskCtx.MsgChainID, input)
	if err != nil {
		return fmt.Errorf("failed to put input for subtask %d: %w", stw.subtaskCtx.SubtaskID, err)
	}

	_, err = stw.subtaskCtx.MsgLog.PutSubtaskMsg(
		ctx,
		database.MsglogTypeInput,
		stw.subtaskCtx.TaskID,
		stw.subtaskCtx.SubtaskID,
		"", // thinking is empty because this is input
		input,
	)
	if err != nil {
		return fmt.Errorf("failed to put input for subtask %d: %w", stw.subtaskCtx.SubtaskID, err)
	}

	stw.mx.Lock()
	defer stw.mx.Unlock()

	stw.waiting = false
	stw.waitingSince = time.Time{}

	return nil
}

func (stw *subtaskWorker) Run(ctx context.Context) error {
	if stw.IsCompleted() {
		return fmt.Errorf("subtask has already completed")
	}

	if stw.IsWaiting() {
		return fmt.Errorf("subtask is waiting, put input first")
	}

	if err := stw.SetStatus(ctx, database.SubtaskStatusRunning); err != nil {
		stw.handleInterrupting(err)
		return err
	}

	var (
		taskID     = stw.subtaskCtx.TaskID
		subtaskID  = stw.subtaskCtx.SubtaskID
		msgChainID = stw.subtaskCtx.MsgChainID
	)

	if err := stw.subtaskCtx.Provider.EnsureChainConsistency(ctx, msgChainID); err != nil {
		stw.handleInterrupting(err)
		return fmt.Errorf("failed to ensure chain consistency for subtask %d: %w", subtaskID, err)
	}

	performResult, err := stw.subtaskCtx.Provider.PerformAgentChain(ctx, taskID, subtaskID, msgChainID)
	if err != nil {
		// The provider commits the exit result before the chain unwinds. A
		// later chain error must not turn that accepted conclusion into a
		// failure.
		if stw.subtaskCtx.DB != nil {
			readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			committedStatus, statusErr := stw.GetStatus(readCtx)
			cancelRead()
			if statusErr == nil && committedStatus == database.SubtaskStatusFinished {
				if _, finishErr := stw.finishFromCommittedExit(ctx); finishErr != nil {
					logrus.WithError(finishErr).WithField("subtask_id", subtaskID).
						Error("failed to finalize a subtask that the exit tool had already finished")
					return fmt.Errorf("failed to finalize subtask %d after the exit tool committed it: %w", subtaskID, finishErr)
				}
				logrus.WithError(err).WithField("subtask_id", subtaskID).
					Warn("chain reported an error after the exit tool committed the subtask; keeping the committed conclusion")

				return nil
			}
		}

		if errors.Is(err, context.Canceled) {
			ctx = context.Background()
		}
		errChainConsistency := stw.subtaskCtx.Provider.EnsureChainConsistency(ctx, msgChainID)
		if errChainConsistency != nil {
			err = errors.Join(err, errChainConsistency)
		}

		writeCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			writeCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}

		// A cancelled chain is a pause a restart can pick up. Anything else broke,
		// and parking it as waiting hides the failure behind a state that asks the
		// operator for an answer nobody posed -- flow 55 sat like that for an hour
		// after the model endpoint answered 401.
		status := subtaskStatusAfterChainError(err)
		if status == database.SubtaskStatusFailed {
			// The result is the only place the operator reads why the chain broke.
			// Write it first: a failed subtask with an empty result hides the cause,
			// and an existing result must not be overwritten.
			if setErr := ensureSubtaskTerminalResult(writeCtx, stw, status, "运行失败："+err.Error()); setErr != nil {
				logrus.WithError(setErr).WithField("subtask_id", subtaskID).
					Error("failed to record why the subtask chain failed")
				stw.handleInterrupting(setErr)

				return fmt.Errorf("failed to perform agent chain for subtask %d: %w", subtaskID, errors.Join(err, setErr))
			}
		}
		if errStatus := stw.SetStatus(writeCtx, status); errStatus != nil {
			stw.handleInterrupting(errStatus)
		}

		return fmt.Errorf("failed to perform agent chain for subtask %d: %w", subtaskID, err)
	}

	switch performResult {
	case providers.PerformResultWaiting:
		if err := stw.SetStatus(ctx, database.SubtaskStatusWaiting); err != nil {
			stw.handleInterrupting(err)
			return err
		}
	case providers.PerformResultDone:
		if _, err := stw.finishFromCommittedExit(ctx); err != nil {
			stw.handleInterrupting(err)
			return fmt.Errorf("failed to finish subtask %d: %w", subtaskID, err)
		}
	case providers.PerformResultError:
		if err := ensureSubtaskTerminalResult(
			ctx,
			stw,
			database.SubtaskStatusFailed,
			fmt.Sprintf(
				"Subtask %d failed because the agent chain ended without producing a result. Its evidence remains in the agent message chain.",
				subtaskID,
			),
		); err != nil {
			stw.handleInterrupting(err)
			return fmt.Errorf("failed to record why subtask %d failed: %w", subtaskID, err)
		}
		if err := stw.SetStatus(ctx, database.SubtaskStatusFailed); err != nil {
			stw.handleInterrupting(err)
			return fmt.Errorf("failed to set subtask %d status to failed: %w", subtaskID, err)
		}
	default:
		return fmt.Errorf("unknown perform result: %d", performResult)
	}

	return nil
}

// subtaskStatusAfterChainError decides whether a broken chain is a pause or a failure.
// Only a cancellation is resumable: the run was stopped from outside and the chain
// can be continued with input, while a model or consistency error means the chain
// itself is gone and no input will revive it.
func subtaskStatusAfterChainError(err error) database.SubtaskStatus {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return database.SubtaskStatusWaiting
	}

	return database.SubtaskStatusFailed
}

// handleInterrupting sets this subtask (and task/flow via SetStatus back-propagation)
// to Waiting when err is context.Canceled or context.DeadlineExceeded. Use after the subtask
// was advanced past Waiting (e.g. Running) but the run aborts before PerformAgentChain's
// normal error handler, or when a late SetStatus fails with a context interruption.
func (stw *subtaskWorker) handleInterrupting(err error) {
	if err == nil {
		return
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if stw.IsCompleted() {
		return
	}

	resetCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if errSt := stw.SetStatus(resetCtx, database.SubtaskStatusWaiting); errSt != nil {
		logrus.WithError(errSt).Warn("failed to set subtask waiting after run interrupt")
	}
}

func (stw *subtaskWorker) Finish(ctx context.Context) error {
	if stw.IsCompleted() {
		return fmt.Errorf("subtask has already completed")
	}

	if err := ensureSubtaskTerminalResult(
		ctx,
		stw,
		database.SubtaskStatusFinished,
		fmt.Sprintf(
			"Subtask %d was closed without a result because it had not completed when its task finished. Its evidence remains in the agent message chain.",
			stw.subtaskCtx.SubtaskID,
		),
	); err != nil {
		return err
	}

	if err := stw.SetStatus(ctx, database.SubtaskStatusFinished); err != nil {
		return err
	}

	return nil
}
