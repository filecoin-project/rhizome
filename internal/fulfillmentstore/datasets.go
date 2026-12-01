// Package fulfillmentstore owns durable Proving actions and dataset work.
package fulfillmentstore

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/fulfillment"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound       = errors.New("proving store: no due dataset")
	ErrLostLease      = errors.New("proving store: dataset lease expired or was superseded")
	ErrDatasetChanged = errors.New("proving store: dataset work or branch changed during planning")
)

type Store struct {
	pool    *pgxpool.Pool
	queries *fulfillment.Queries
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, queries: fulfillment.New(pool)}
}

type Lease struct {
	Scope      string
	Dataset    uint64
	id         pgtype.UUID
	generation int64
}

// RegisterDataset creates a durable wake key once; discovery does not reschedule
// an existing claim. Receipt publishers only wake a registered dataset.
func (s *Store) RegisterDataset(ctx context.Context, scope string, dataset uint64) error {
	return s.queries.RegisterDataset(ctx, fulfillment.RegisterDatasetParams{Scope: scope, Dataset: db.NumericFromUint64(dataset)})
}

func (s *Store) Claim(ctx context.Context, scope string, ttl time.Duration) (Lease, error) {
	row, err := s.queries.ClaimDataset(ctx, fulfillment.ClaimDatasetParams{Scope: scope, LeaseUs: ttl.Microseconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrNotFound
	}
	if err != nil {
		return Lease{}, err
	}
	dataset, err := db.NumericToUint64(row.Dataset)
	return Lease{Scope: scope, Dataset: dataset, id: row.ID, generation: row.Generation}, err
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

func fence(ctx context.Context, q *fulfillment.Queries, c Lease) error {
	live, err := q.FenceDataset(ctx, fulfillment.FenceDatasetParams{ID: c.id, Generation: c.generation})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return ErrLostLease
	}
	return err
}

const waitForWake = -time.Microsecond

func finish(ctx context.Context, q *fulfillment.Queries, c Lease, next time.Duration) error {
	return q.FinishDataset(ctx, fulfillment.FinishDatasetParams{ID: c.id, DelayUs: next.Microseconds()})
}

func (s *Store) Finish(ctx context.Context, c Lease, next time.Duration) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		return finish(ctx, q, c, next)
	})
}

// ReconcileOutcome returns permission to plan only when there is no applied
// change to consume and no outstanding action. It otherwise finishes the claim
// together with the application or waits for the executor's next durable wake.
func (s *Store) ReconcileOutcome(ctx context.Context, c Lease, requests *txmanager.Store, chainID string) (bool, error) {
	var plan bool
	err := s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := requests.LockBasis(ctx, tx, chainID)
		if err != nil {
			return err
		}
		q := s.queries.WithTx(tx)
		if _, err := q.LockDataset(ctx, c.id); err != nil {
			return err
		}
		actionID, err := q.NextOutcomeHint(ctx, c.id)
		if errors.Is(err, pgx.ErrNoRows) {
			pending, err := q.HasOutstandingAction(ctx, c.id)
			if err != nil {
				return err
			}
			if !pending {
				plan = true
				return nil
			}
			if err := fence(ctx, q, c); err != nil {
				return err
			}
			return finish(ctx, q, c, waitForWake)
		}
		if err != nil {
			return err
		}
		outcome, err := requests.ReadOutcome(ctx, tx, actionID, basis)
		if err != nil {
			return err
		}
		if outcome.RevalidationRequired {
			if err := fence(ctx, q, c); err != nil {
				return err
			}
			return finish(ctx, q, c, waitForWake)
		}
		if err := q.ApplyOutcome(ctx, fulfillment.ApplyOutcomeParams{ID: actionID, Revision: outcome.Revision,
			Resolved: outcome.Stopped || outcome.Receipt != nil,
			Success: !outcome.Canceled && outcome.Receipt != nil && outcome.Receipt.Success}); err != nil {
			return err
		}
		// Publication holds the request and locks work before it adds its
		// hint. Holding these in the same order makes consuming it exact.
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		if err := q.RemoveOutcomeHint(ctx, fulfillment.RemoveOutcomeHintParams{DatasetID: c.id, ActionID: actionID}); err != nil {
			return err
		}
		return finish(ctx, q, c, 0)
	})
	return plan, err
}

type Action struct {
	Key string
	Expected []byte
	Dataset uint64
}

func (s *Store) GetAction(ctx context.Context, scope string, id pgtype.UUID) (Action, error) {
	row, err := s.queries.GetAction(ctx, fulfillment.GetActionParams{ID: id, Scope: scope})
	if err != nil {
		return Action{}, err
	}
	dataset, err := db.NumericToUint64(row.Dataset)
	return Action{Key: row.SemanticKey, Expected: row.Expected, Dataset: dataset}, err
}

// EnqueueAction installs an exact action, its executor request and its wake
// key in one fenced commit, after revalidating the pre-I/O branch and local slot.
func (s *Store) EnqueueAction(ctx context.Context, c Lease, requests *txmanager.Store, observed txmanager.Basis,
	key string, expected []byte, isProof bool, call txmanager.Call) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := requests.LockBasis(ctx, tx, call.ChainID)
		if err != nil {
			return err
		}
		if basis != observed {
			return ErrDatasetChanged
		}
		q := s.queries.WithTx(tx)
		if _, err := q.LockDataset(ctx, c.id); err != nil {
			return err
		}
		pending, err := q.HasOutstandingAction(ctx, c.id)
		if err != nil {
			return err
		}
		if pending {
			return ErrDatasetChanged
		}
		id, err := q.InsertAction(ctx, fulfillment.InsertActionParams{DatasetID: c.id, SemanticKey: key, Expected: expected, IsProof: isProof})
		if err != nil {
			return err
		}
		if err := requests.EnqueueProof(ctx, tx, id, c.id, call, c.Scope); err != nil {
			return err
		}
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		// A request may have published a reorg revision since planning began.
		// No producer can add a hint while the work row is held.
		hinted, err := q.HasOutcomeHint(ctx, c.id)
		if err != nil {
			return err
		}
		if hinted {
			return ErrDatasetChanged
		}
		return finish(ctx, q, c, waitForWake)
	})
}

type AppliedProof struct {
	RequestID pgtype.UUID
	Dataset   uint64
	Revision  int64
}

func (s *Store) LatestAppliedProofs(ctx context.Context, scope string) ([]AppliedProof, error) {
	rows, err := s.queries.LatestAppliedProofs(ctx, scope)
	if err != nil {
		return nil, err
	}
	proofs := make([]AppliedProof, len(rows))
	for i, row := range rows {
		dataset, err := db.NumericToUint64(row.Dataset)
		if err != nil {
			return nil, err
		}
		proofs[i] = AppliedProof{RequestID: row.ID, Dataset: dataset, Revision: row.AppliedRevision}
	}
	return proofs, nil
}
