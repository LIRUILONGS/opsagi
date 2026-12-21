package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"opsagi/pkg/database"
	"opsagi/pkg/graph/subscriptions"

	"github.com/sirupsen/logrus"
)

// ErrFlowNotLoaded reports a flow that exists in the database but has no worker
// in memory, which is what happens when its provider stopped resolving.
var ErrFlowNotLoaded = fmt.Errorf("flow is not loaded")

func (fc *flowController) missingFlowError(ctx context.Context, flowID int64) error {
	if _, err := fc.db.GetFlow(ctx, flowID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFlowNotFound
		}
		return fmt.Errorf("failed to get flow %d: %w", flowID, err)
	}

	return ErrFlowNotLoaded
}

func (fc *flowController) finishUnloadedFlow(ctx context.Context, flowID int64) error {
	flow, err := fc.db.GetFlow(ctx, flowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFlowNotFound
		}
		return fmt.Errorf("failed to get flow %d: %w", flowID, err)
	}

	publisher := fc.subs.NewFlowPublisher(flow.UserID, flowID)

	if err := fc.finishFlowWork(ctx, flowID, publisher); err != nil {
		return err
	}

	fc.finishFlowAssistants(ctx, flowID, publisher)

	closed := flow.Status == database.FlowStatusFinished || flow.Status == database.FlowStatusFailed

	var finished database.Flow
	if !closed {
		finished, err = fc.db.UpdateFlowStatus(ctx, database.UpdateFlowStatusParams{
			Status: database.FlowStatusFinished,
			ID:     flowID,
		})
		if err != nil {
			return fmt.Errorf("failed to finish flow %d: %w", flowID, err)
		}

		logrus.WithContext(ctx).WithFields(logrus.Fields{
			"flow":     flowID,
			"provider": flow.ModelProviderName,
		}).Warn("finished a flow whose worker was never loaded")
	}

	containers, containersErr := fc.releaseFlowContainers(ctx, flowID)

	if closed {
		return nil
	}

	if containersErr != nil {
		containers, containersErr = fc.db.GetFlowContainers(ctx, flowID)
		if containersErr != nil {
			logrus.WithContext(ctx).WithError(containersErr).
				Warnf("failed to read containers of flow %d twice, skipping its update event", flowID)
			return nil
		}
	}

	publisher.FlowUpdated(ctx, finished, containers)

	return nil
}

func (fc *flowController) finishFlowAssistants(
	ctx context.Context,
	flowID int64,
	publisher subscriptions.FlowPublisher,
) {
	assistants, err := fc.db.GetFlowAssistants(ctx, flowID)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).
			Warnf("failed to get assistants of flow %d, leaving them as they are", flowID)
		return
	}

	for _, assistant := range assistants {
		if assistant.Status == database.AssistantStatusFinished ||
			assistant.Status == database.AssistantStatusFailed {
			continue
		}

		updated, err := fc.db.UpdateAssistantStatus(ctx, database.UpdateAssistantStatusParams{
			Status: database.AssistantStatusFinished,
			ID:     assistant.ID,
		})
		if err != nil {
			logrus.WithContext(ctx).WithError(err).
				Warnf("failed to finish assistant %d of flow %d", assistant.ID, flowID)
			continue
		}

		publisher.AssistantUpdated(ctx, updated)
	}
}

func (fc *flowController) releaseFlowContainers(
	ctx context.Context, flowID int64,
) ([]database.Container, error) {
	containers, err := fc.db.GetFlowContainers(ctx, flowID)
	if err != nil {
		logrus.WithContext(ctx).WithError(err).
			Warnf("failed to get containers of flow %d, finishing it without releasing them", flowID)
		return nil, err
	}

	released := false
	for _, container := range containers {
		if container.Status == database.ContainerStatusDeleted || !container.LocalID.Valid {
			continue
		}

		if err := fc.docker.RemoveContainer(ctx, container.LocalID.String, container.ID); err != nil {
			logrus.WithContext(ctx).WithError(err).
				Warnf("failed to release container %d of flow %d", container.ID, flowID)
			continue
		}
		released = true
	}

	if !released {
		return containers, nil
	}

	updated, err := fc.db.GetFlowContainers(ctx, flowID)
	if err != nil {
		return containers, nil
	}

	return updated, nil
}

func (fc *flowController) finishFlowLeftovers(ctx context.Context, flowID int64) error {
	flow, err := fc.db.GetFlow(ctx, flowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFlowNotFound
		}
		return fmt.Errorf("failed to get flow %d: %w", flowID, err)
	}

	publisher := fc.subs.NewFlowPublisher(flow.UserID, flowID)

	if err := fc.finishFlowWork(ctx, flowID, publisher); err != nil {
		return err
	}

	fc.finishFlowAssistants(ctx, flowID, publisher)

	return nil
}

func (fc *flowController) finishFlowWork(
	ctx context.Context,
	flowID int64,
	publisher subscriptions.FlowPublisher,
) error {
	flow, err := fc.db.GetFlow(ctx, flowID)
	if err != nil {
		return fmt.Errorf("failed to get flow %d: %w", flowID, err)
	}

	targetTask := database.TaskStatusFinished
	targetSubtask := database.SubtaskStatusFinished
	if flow.Status == database.FlowStatusFailed {
		targetTask = database.TaskStatusFailed
		targetSubtask = database.SubtaskStatusFailed
	}

	tasks, err := fc.db.GetFlowTasks(ctx, flowID)
	if err != nil {
		return fmt.Errorf("failed to get tasks of flow %d: %w", flowID, err)
	}

	var cleanupErrs []error
	for _, task := range tasks {
		subtasks, err := fc.db.GetTaskSubtasks(ctx, task.ID)
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to get subtasks of task %d: %w", task.ID, err))
			continue
		}

		hasFinishedSubtasks := false
		taskCleanupFailed := false
		for _, subtask := range subtasks {
			if terminalSubtaskStatus(subtask.Status) {
				if strings.TrimSpace(subtask.Result) != "" {
					continue
				}
				// Historical rows can be terminal with an empty result from a
				// build that predates the invariant. Backfill the result without
				// rewriting the status; closeStoredSubtask re-reads the row first.
				if _, err := closeStoredSubtask(
					ctx, fc.db, subtask, subtask.Status, terminalSubtaskFallback(subtask.ID, subtask.Status),
				); err != nil {
					cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to backfill subtask %d: %w", subtask.ID, err))
					taskCleanupFailed = true
				} else {
					hasFinishedSubtasks = true
				}

				continue
			}

			missingResult := fmt.Sprintf(
				"Subtask %d was closed as finished because flow %d was finalized before this subtask produced a result. Its evidence remains in the agent message chain.",
				subtask.ID, flow.ID,
			)
			if targetSubtask == database.SubtaskStatusFailed {
				missingResult = fmt.Sprintf(
					"Subtask %d was closed as failed because flow %d failed before this subtask produced a result. Its evidence remains in the agent message chain.",
					subtask.ID, flow.ID,
				)
			}
			if _, err := closeStoredSubtask(ctx, fc.db, subtask, targetSubtask, missingResult); err != nil {
				cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to finish subtask %d: %w", subtask.ID, err))
				taskCleanupFailed = true

				continue
			}
			hasFinishedSubtasks = true
		}
		if taskCleanupFailed {
			continue
		}

		// closeStoredTask reads the latest row, writes a result before a status,
		// preserves any existing result, and keeps an already-terminal status.
		// It therefore covers both open tasks and legacy terminal rows whose
		// result is empty, so a published terminal task always has something to
		// read.
		updated, err := closeStoredTask(ctx, fc.db, task, targetTask, "")
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to record a result for task %d: %w", task.ID, err))

			continue
		}
		if updated.ID == 0 {
			continue
		}

		isTaskClosed := terminalTaskStatus(updated.Status)
		taskChanged := updated.Status != task.Status || updated.Result != task.Result
		if isTaskClosed && !hasFinishedSubtasks && !taskChanged {
			continue
		}

		finishedSubtasks, err := fc.db.GetTaskSubtasks(ctx, task.ID)
		if err != nil {
			cleanupErrs = append(cleanupErrs, fmt.Errorf("failed to get subtasks of task %d: %w", task.ID, err))

			continue
		}

		publisher.TaskUpdated(ctx, updated, finishedSubtasks)
	}

	return errors.Join(cleanupErrs...)
}
