package providers

import (
	"fmt"
	"slices"
	"strings"

	"opsagi/pkg/database"
	"opsagi/pkg/tools"

	"github.com/sirupsen/logrus"
)

// applySubtaskOperations applies delta operations to the current planned subtasks
// and returns the updated list of SubtaskInfoPatch. Operations are applied in order.
// Returns an error if any operation has missing required fields.
func applySubtaskOperations(
	planned []database.Subtask,
	patch tools.SubtaskPatch,
	logger *logrus.Entry,
) ([]tools.SubtaskInfoPatch, error) {
	return applySubtaskOperationsForLanguage(planned, patch, logger, "")
}

func applySubtaskOperationsForLanguage(
	planned []database.Subtask,
	patch tools.SubtaskPatch,
	logger *logrus.Entry,
	lang string,
) ([]tools.SubtaskInfoPatch, error) {
	logger.WithFields(logrus.Fields{
		"planned_count":    len(planned),
		"operations_count": len(patch.Operations),
		"message":          patch.Message,
	}).Debug("applying subtask operations")

	fixedPatch, err := fixSubtaskPatch(planned, patch)
	if err != nil {
		logger.WithError(err).Error("failed to repair subtask patch")
		return nil, err
	}
	patch = fixedPatch

	// Convert database.Subtask to tools.SubtaskInfo with IDs
	result := make([]tools.SubtaskInfoPatch, 0, len(planned))
	for _, st := range planned {
		result = append(result, tools.SubtaskInfoPatch{
			ID:          st.ID,
			SubtaskInfo: subtaskInfoFromPersisted(st),
		})
	}

	// Build ID -> index map for position lookups
	idToIdx := buildIndexMap(result)

	// Track removals separately to avoid modifying the slice during iteration
	removed := make(map[int64]bool)

	// First pass: process removals and modifications in-place
	for i, op := range patch.Operations {
		opLogger := logger.WithFields(logrus.Fields{
			"operation_index": i,
			"operation":       op.Op,
			"id":              op.ID,
			"after_id":        op.AfterID,
		})

		switch op.Op {
		case tools.SubtaskOpRemove:
			if op.ID == nil {
				err := fmt.Errorf("operation %d: remove operation missing required id field", i)
				opLogger.Error(err.Error())
				return nil, err
			}
			if _, ok := idToIdx[*op.ID]; !ok {
				err := fmt.Errorf("operation %d: subtask with id %d not found for removal", i, *op.ID)
				opLogger.Error(err.Error())
				return nil, err
			}
			removed[*op.ID] = true
			opLogger.WithField("subtask_id", *op.ID).Debug("marked subtask for removal")

		case tools.SubtaskOpModify:
			if op.ID == nil {
				err := fmt.Errorf("operation %d: modify operation missing required id field", i)
				opLogger.Error(err.Error())
				return nil, err
			}
			if op.Title == "" && op.Description == "" && op.Mode == "" && op.AssignedTo == "" && op.ExpectedSignal == "" {
				err := fmt.Errorf("operation %d: modify operation needs at least one field to change", i)
				opLogger.Error(err.Error())
				return nil, err
			}
			idx, ok := idToIdx[*op.ID]
			if !ok {
				err := fmt.Errorf("operation %d: subtask with id %d not found for modification", i, *op.ID)
				opLogger.Error(err.Error())
				return nil, err
			}
			// Only update fields that are provided
			if op.Title != "" {
				result[idx].Title = op.Title
				opLogger.WithField("new_title", op.Title).Debug("updated subtask title")
			}
			if op.Description != "" {
				previousDescription := result[idx].Description
				result[idx].Description = op.Description
				opLogger.WithField("new_description_len", len(op.Description)).Debug("updated subtask description")

				if op.ExpectedSignal == "" {
					signal := tools.ExpectedSignalHint(op.Description)
					if signal == "" && result[idx].ExpectedSignal == "" {
						signal = tools.RecoverExpectedSignal("", previousDescription)
					}
					if signal != "" {
						result[idx].ExpectedSignal = signal
						opLogger.Debug("preserved expected signal after description modify")
					}
				}
			}
			if op.Mode != "" {
				result[idx].Mode = op.Mode
			}
			if op.AssignedTo != "" {
				result[idx].AssignedTo = op.AssignedTo
			}
			if op.ExpectedSignal != "" {
				result[idx].ExpectedSignal = op.ExpectedSignal
			}
		}
	}

	// Build result list (excluding removed subtasks)
	if len(removed) > 0 {
		filtered := make([]tools.SubtaskInfoPatch, 0, len(result)-len(removed))
		for _, st := range result {
			if !removed[st.ID] {
				filtered = append(filtered, st)
			}
		}
		result = filtered
		logger.WithField("removed_count", len(removed)).Debug("filtered out removed subtasks")
	}

	// Rebuild index map for the filtered result
	idToIdx = buildIndexMap(result)

	// Second pass: process adds and reorders with position awareness
	for i, op := range patch.Operations {
		opLogger := logger.WithFields(logrus.Fields{
			"operation_index": i,
			"operation":       op.Op,
			"id":              op.ID,
			"after_id":        op.AfterID,
		})

		switch op.Op {
		case tools.SubtaskOpAdd:
			if op.Title == "" {
				err := fmt.Errorf("operation %d: add operation missing required title field", i)
				opLogger.Error(err.Error())
				return nil, err
			}
			if op.Description == "" {
				err := fmt.Errorf("operation %d: add operation missing required description field", i)
				opLogger.Error(err.Error())
				return nil, err
			}

			newSubtask := tools.SubtaskInfoPatch{
				ID: 0, // New subtasks don't have an ID yet
				SubtaskInfo: tools.SubtaskInfo{
					Title:          op.Title,
					Description:    op.Description,
					Mode:           op.Mode,
					AssignedTo:     op.AssignedTo,
					ExpectedSignal: op.ExpectedSignal,
				},
			}

			insertIdx := calculateInsertIndex(op.AfterID, idToIdx, len(result))
			result = slices.Insert(result, insertIdx, newSubtask)

			// Rebuild index map after insertion
			idToIdx = buildIndexMap(result)

			opLogger.WithFields(logrus.Fields{
				"insert_idx": insertIdx,
				"title":      op.Title,
			}).Debug("inserted new subtask")

		case tools.SubtaskOpReorder:
			if op.ID == nil {
				err := fmt.Errorf("operation %d: reorder operation missing required id field", i)
				opLogger.Error(err.Error())
				return nil, err
			}

			currentIdx, ok := idToIdx[*op.ID]
			if !ok {
				err := fmt.Errorf("operation %d: subtask with id %d not found for reorder", i, *op.ID)
				opLogger.Error(err.Error())
				return nil, err
			}
			if op.AfterID != nil && *op.AfterID != 0 {
				if *op.AfterID == *op.ID {
					opLogger.Debug("reorder after itself is a no-op")
					continue
				}
				if _, found := idToIdx[*op.AfterID]; !found {
					opLogger.Warn("reorder anchor is missing from the remaining plan; keeping position")
					continue
				}
			}

			// Remove from current position
			subtaskToMove := result[currentIdx]
			result = slices.Delete(result, currentIdx, currentIdx+1)

			// Rebuild index map after deletion
			idToIdx = buildIndexMap(result)

			// Calculate new position and insert
			insertIdx := calculateInsertIndex(op.AfterID, idToIdx, len(result))
			result = slices.Insert(result, insertIdx, subtaskToMove)

			// Rebuild index map after insertion
			idToIdx = buildIndexMap(result)

			opLogger.WithFields(logrus.Fields{
				"from_idx": currentIdx,
				"to_idx":   insertIdx,
			}).Debug("reordered subtask")
		}
	}

	for i := range result {
		role, err := tools.RequireRole(result[i].AssignedTo)
		if err != nil {
			return nil, fmt.Errorf("subtask %d (%q): assigned_to 不合法: %w", i+1, result[i].Title, err)
		}
		result[i].AssignedTo = role
		result[i].ExpectedSignal = tools.ResolveExpectedSignal(
			result[i].ExpectedSignal,
			result[i].Description,
			result[i].AssignedTo,
			result[i].Mode,
			lang,
		)
	}

	logger.WithFields(logrus.Fields{
		"final_count":   len(result),
		"initial_count": len(planned),
	}).Debug("completed applying subtask operations")

	return result, nil
}

// convertSubtaskInfoPatch removes the ID field from the subtasks info patches
func convertSubtaskInfoPatch(subtasks []tools.SubtaskInfoPatch) []tools.SubtaskInfo {
	result := make([]tools.SubtaskInfo, 0, len(subtasks))
	for _, st := range subtasks {
		result = append(result, tools.SubtaskInfo{
			Title:          st.Title,
			Description:    st.Description,
			Mode:           st.Mode,
			AssignedTo:     st.AssignedTo,
			ExpectedSignal: st.ExpectedSignal,
		})
	}
	return result
}

func subtaskInfoFromPersisted(st database.Subtask) tools.SubtaskInfo {
	return tools.SubtaskInfo{
		Title:          st.Title,
		Description:    stripTrailingPlanHints(st.Description),
		Mode:           st.PlanMode,
		AssignedTo:     st.AssignedRole,
		ExpectedSignal: tools.RecoverExpectedSignal("", st.Description),
	}
}

// buildIndexMap creates a map from subtask ID to its index in the slice.
// Note: Subtasks with ID=0 (newly added) are excluded from the map
// to avoid collisions, as they don't have database IDs yet.
func buildIndexMap(subtasks []tools.SubtaskInfoPatch) map[int64]int {
	idToIdx := make(map[int64]int, len(subtasks))
	for i, st := range subtasks {
		if st.ID != 0 {
			idToIdx[st.ID] = i
		}
	}
	return idToIdx
}

// calculateInsertIndex determines the insertion index based on afterID
func calculateInsertIndex(afterID *int64, idToIdx map[int64]int, length int) int {
	if afterID == nil || *afterID == 0 {
		return 0 // Insert at beginning
	}

	if idx, ok := idToIdx[*afterID]; ok {
		return idx + 1 // Insert after the referenced subtask
	}

	// AfterID not found, append to end
	return length
}

func fixSubtaskPatch(planned []database.Subtask, patch tools.SubtaskPatch) (tools.SubtaskPatch, error) {
	newPatch := tools.SubtaskPatch{
		Operations: make([]tools.SubtaskOperation, 0, len(patch.Operations)),
		Message:    patch.Message,
	}

	plannedMap := make(map[int64]tools.SubtaskInfoPatch)
	for _, st := range planned {
		plannedMap[st.ID] = tools.SubtaskInfoPatch{
			ID:          st.ID,
			SubtaskInfo: subtaskInfoFromPersisted(st),
		}
	}
	isEmptyID := func(id *int64) bool {
		return id == nil || *id == 0
	}
	isPlannedID := func(id *int64) bool {
		if isEmptyID(id) {
			return false
		}
		if _, ok := plannedMap[*id]; !ok {
			return false
		}
		return true
	}
	cleanID := func(id *int64) *int64 {
		if isEmptyID(id) || !isPlannedID(id) {
			return nil
		}
		return id
	}

	for i, op := range patch.Operations {
		switch op.Op {
		case tools.SubtaskOpAdd:
			if op.Title == "" || op.Description == "" {
				continue
			}
			role, err := tools.RequireRole(op.AssignedTo)
			if err != nil {
				return tools.SubtaskPatch{}, fmt.Errorf(
					"operation %d: add 必须显式指定合法的 assigned_to: %w", i, err)
			}
			newPatch.Operations = append(newPatch.Operations, tools.SubtaskOperation{
				Op:             op.Op,
				ID:             nil, // Generate new ID
				AfterID:        cleanID(op.AfterID),
				Title:          op.Title,
				Description:    op.Description,
				Mode:           op.Mode,
				AssignedTo:     role,
				ExpectedSignal: op.ExpectedSignal,
			})
		case tools.SubtaskOpRemove:
			if isEmptyID(op.ID) || !isPlannedID(op.ID) {
				continue
			}
			newPatch.Operations = append(newPatch.Operations, tools.SubtaskOperation{
				Op:          op.Op,
				ID:          op.ID,
				AfterID:     nil,
				Title:       op.Title,
				Description: op.Description,
			})
		case tools.SubtaskOpModify:
			if isEmptyID(op.ID) || !isPlannedID(op.ID) {
				// Convert to ADD operation if ID doesn't exist
				if op.Title == "" || op.Description == "" {
					continue // Skip if missing required fields for ADD
				}
				role, err := tools.RequireRole(op.AssignedTo)
				if err != nil {
					return tools.SubtaskPatch{}, fmt.Errorf(
						"operation %d: modify 无法匹配现有 ID，转换为 add 时必须显式指定合法的 assigned_to: %w", i, err)
				}
				newPatch.Operations = append(newPatch.Operations, tools.SubtaskOperation{
					Op:             tools.SubtaskOpAdd,
					ID:             nil,
					AfterID:        cleanID(op.AfterID),
					Title:          op.Title,
					Description:    op.Description,
					Mode:           op.Mode,
					AssignedTo:     role,
					ExpectedSignal: op.ExpectedSignal,
				})
			} else {
				assignedTo := strings.TrimSpace(op.AssignedTo)
				if assignedTo != "" {
					role, err := tools.RequireRole(assignedTo)
					if err != nil {
						return tools.SubtaskPatch{}, fmt.Errorf("operation %d: assigned_to 不合法: %w", i, err)
					}
					assignedTo = role
				}
				// Keep as MODIFY for existing IDs
				// Note: AfterID is not used for modify operations (modify doesn't change position)
				newPatch.Operations = append(newPatch.Operations, tools.SubtaskOperation{
					Op:             tools.SubtaskOpModify,
					ID:             op.ID,
					AfterID:        nil, // Modify doesn't change position
					Title:          op.Title,
					Description:    op.Description,
					Mode:           op.Mode,
					AssignedTo:     assignedTo,
					ExpectedSignal: op.ExpectedSignal,
				})
			}
		case tools.SubtaskOpReorder:
			if isEmptyID(op.ID) || !isPlannedID(op.ID) {
				continue
			}
			if !isEmptyID(op.AfterID) && !isPlannedID(op.AfterID) {
				continue
			}
			newPatch.Operations = append(newPatch.Operations, tools.SubtaskOperation{
				Op:          op.Op,
				ID:          cleanID(op.ID),
				AfterID:     cleanID(op.AfterID),
				Title:       op.Title,
				Description: op.Description,
			})
		}
	}

	return newPatch, nil
}
