package database

import (
	"context"
	"database/sql"
)

// Transactional wraps Queries with the *sql.DB needed to open transactions.
// It embeds *Queries, so every database.Querier caller keeps working unchanged.
type Transactional struct {
	*Queries

	sqlDB *sql.DB
}

var _ Querier = (*Transactional)(nil)

func NewTransactional(db *sql.DB) *Transactional {
	return &Transactional{
		Queries: New(db),
		sqlDB:   db,
	}
}

// ReplaceTaskSubtasks deletes deleteIDs and inserts creates in one transaction.
// On any error the transaction is rolled back, leaving the previous plan intact.
func (t *Transactional) ReplaceTaskSubtasks(
	ctx context.Context,
	deleteIDs []int64,
	creates []CreateSubtaskParams,
) error {
	tx, err := t.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	queries := t.Queries.WithTx(tx)
	if len(deleteIDs) > 0 {
		if err := queries.DeleteSubtasks(ctx, deleteIDs); err != nil {
			return err
		}
	}

	for _, create := range creates {
		if _, err := queries.CreateSubtask(ctx, create); err != nil {
			return err
		}
	}

	return tx.Commit()
}
