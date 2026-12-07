package controller

import (
	"context"
	"testing"
	"unicode/utf8"

	"opsagi/pkg/database"
	"opsagi/pkg/graph/subscriptions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureToolcallDB records what reached the query layer. Embedding the interface
// keeps the double small: only the two updates under test are implemented.
type captureToolcallDB struct {
	database.Querier

	finishedResult *string
	failedResult   *string
}

func (db *captureToolcallDB) UpdateToolcallFinishedResult(
	_ context.Context,
	params database.UpdateToolcallFinishedResultParams,
) (database.Toolcall, error) {
	db.finishedResult = &params.Result

	return database.Toolcall{ID: params.ID}, nil
}

func (db *captureToolcallDB) UpdateToolcallFailedResult(
	_ context.Context,
	params database.UpdateToolcallFailedResultParams,
) (database.Toolcall, error) {
	db.failedResult = &params.Result

	return database.Toolcall{ID: params.ID}, nil
}

func TestFlowToolCallLogWorker_UpdateLogFailed_ReplacesTextPostgresCannotStore(t *testing.T) {
	// Lone GBK bytes a Chinese Windows host writes to stderr; Postgres rejects them
	// with "invalid byte sequence for encoding UTF8" and the failure record is lost.
	gbk := "\xd5\xd2\xbb\xb5\xbd\xd6\xb8\xb6"
	db := &captureToolcallDB{}
	worker := NewFlowToolCallLogWorker(db, 1, &silentPublisher{})

	err := worker.UpdateLogFailed(context.Background(), 7, gbk, 0.5)
	require.NoError(t, err)
	require.NotNil(t, db.failedResult)
	assert.True(t, utf8.ValidString(*db.failedResult), "stored text must be valid UTF-8")
	assert.Contains(t, *db.failedResult, "\uFFFD")
}

func TestFlowToolCallLogWorker_UpdateLogSuccess_KeepsValidTextAndDropsNul(t *testing.T) {
	db := &captureToolcallDB{}
	worker := NewFlowToolCallLogWorker(db, 1, &silentPublisher{})

	err := worker.UpdateLogSuccess(context.Background(), 8, "主机名：ops-target\x00\n", 0.1)
	require.NoError(t, err)
	require.NotNil(t, db.finishedResult)
	assert.Equal(t, "主机名：ops-target\n", *db.finishedResult)
}

// silentPublisher absorbs the subscription events the worker emits. The embedded
// interface covers the rest of FlowPublisher, which these tests never reach.
type silentPublisher struct {
	subscriptions.FlowPublisher
}

func (*silentPublisher) ToolCallLogAdded(context.Context, database.Toolcall)   {}
func (*silentPublisher) ToolCallLogUpdated(context.Context, database.Toolcall) {}
