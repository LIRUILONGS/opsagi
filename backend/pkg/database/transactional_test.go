package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var txStubDriverSeq atomic.Int64

type txStubDriver struct {
	mu           sync.Mutex
	events       []string
	inserts      int
	failInsertAt int
}

func (d *txStubDriver) Open(string) (driver.Conn, error) { return &txStubConn{d: d}, nil }

func (d *txStubDriver) record(event string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, event)
}

func (d *txStubDriver) recorded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return append([]string(nil), d.events...)
}

type txStubConn struct{ d *txStubDriver }

var (
	_ driver.Conn           = (*txStubConn)(nil)
	_ driver.ConnBeginTx    = (*txStubConn)(nil)
	_ driver.ExecerContext  = (*txStubConn)(nil)
	_ driver.QueryerContext = (*txStubConn)(nil)
)

func (*txStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not supported by the transactional stub")
}

func (*txStubConn) Close() error { return nil }

func (c *txStubConn) Begin() (driver.Tx, error) { return &txStubTx{d: c.d}, nil }

func (c *txStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &txStubTx{d: c.d}, nil
}

func (c *txStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	c.d.record("delete")

	return driver.RowsAffected(0), nil
}

func (c *txStubConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()

	c.d.inserts++
	c.d.events = append(c.d.events, "insert")
	if c.d.failInsertAt > 0 && c.d.inserts == c.d.failInsertAt {
		return nil, errors.New("insert failed")
	}

	return &txStubRows{}, nil
}

type txStubTx struct{ d *txStubDriver }

func (t *txStubTx) Commit() error {
	t.d.record("commit")

	return nil
}

func (t *txStubTx) Rollback() error {
	t.d.record("rollback")

	return nil
}

type txStubRows struct{ done bool }

func (*txStubRows) Columns() []string {
	return []string{
		"id", "status", "title", "description", "result", "task_id",
		"created_at", "updated_at", "context", "plan_mode", "assigned_role",
	}
}

func (*txStubRows) Close() error { return nil }

func (r *txStubRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true

	now := time.Now()
	copy(dest, []driver.Value{
		int64(1), "created", "Check logs", "Look for upstream failures", "", int64(5),
		now, now, "", "diagnosis", "log_analyst",
	})

	return nil
}

func newTxStubStore(t *testing.T, failInsertAt int) (*Transactional, *txStubDriver) {
	t.Helper()

	stub := &txStubDriver{failInsertAt: failInsertAt}
	name := fmt.Sprintf("opsagi-transactional-stub-%d", txStubDriverSeq.Add(1))
	sql.Register(name, stub)

	db, err := sql.Open(name, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	return NewTransactional(db), stub
}

func txTestCreates() []CreateSubtaskParams {
	return []CreateSubtaskParams{
		{
			Status: SubtaskStatusCreated, Title: "first", Description: "one",
			TaskID: 5, PlanMode: "diagnosis", AssignedRole: "log_analyst",
		},
		{
			Status: SubtaskStatusCreated, Title: "second", Description: "two",
			TaskID: 5, PlanMode: "diagnosis", AssignedRole: "commander",
		},
	}
}

func TestTransactional_NewTransactional_EmbedsQuerierAndCommitsTheWholePlan(t *testing.T) {
	t.Parallel()

	store, stub := newTxStubStore(t, 0)
	var _ Querier = store
	require.NotNil(t, store.Queries)

	err := store.ReplaceTaskSubtasks(context.Background(), []int64{7}, txTestCreates())

	require.NoError(t, err)
	assert.Equal(t, []string{"delete", "insert", "insert", "commit"}, stub.recorded())
}

func TestTransactional_ReplaceTaskSubtasks_RollsBackWhenAnInsertFails(t *testing.T) {
	t.Parallel()

	store, stub := newTxStubStore(t, 2)

	err := store.ReplaceTaskSubtasks(context.Background(), []int64{7}, txTestCreates())

	require.ErrorContains(t, err, "insert failed")
	assert.Equal(t, []string{"delete", "insert", "insert", "rollback"}, stub.recorded(),
		"a failed insert must roll back the deletes and the earlier insert instead of committing")
}
