package txmanager

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// DueApplications finds outcome work for a proof dataset without taking request locks.
func (s *Store) DueApplications(ctx context.Context, tx pgx.Tx, caller string, wakeKey pgtype.UUID) ([]pgtype.UUID, error) {
	if caller != CallerProving {
		return nil, ErrInvalid
	}
	return s.q.WithTx(tx).DueApplications(ctx, wakeKey)
}

// ConsumeApplication takes the request lock. It must run under the caller's
// domain locks in the same transaction that applies the outcome.
func (s *Store) ConsumeApplication(ctx context.Context, tx pgx.Tx, id pgtype.UUID) (bool, error) {
	n, err := s.q.WithTx(tx).ConsumeApplication(ctx, id)
	return n != 0, err
}
