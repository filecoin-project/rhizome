package proving

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/proving/internal/proofsql"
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
	queries *proofsql.Queries
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, queries: proofsql.New(pool)}
}

type Lease struct {
	datasetID  pgtype.UUID
	chainID    int64
	generation int64
}

func (s *Store) Claim(ctx context.Context, chainID int64, ttl time.Duration) (Lease, error) {
	row, err := s.queries.ClaimDataset(ctx, proofsql.ClaimDatasetParams{ChainID: chainID, LeaseUs: ttl.Microseconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrNotFound
	}
	if err != nil {
		return Lease{}, err
	}
	return Lease{datasetID: row.DatasetID, chainID: chainID, generation: row.Generation}, nil
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

func fence(ctx context.Context, q *proofsql.Queries, c Lease) error {
	live, err := q.FenceDataset(ctx, proofsql.FenceDatasetParams{DatasetID: c.datasetID, Generation: c.generation})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return ErrLostLease
	}
	return err
}

const waitForWake = -time.Microsecond

func finish(ctx context.Context, q *proofsql.Queries, c Lease, next time.Duration) error {
	return q.FinishDataset(ctx, proofsql.FinishDatasetParams{DatasetID: c.datasetID, DelayUs: next.Microseconds()})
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
func (s *Store) ReconcileOutcome(ctx context.Context, c Lease, requests *txmanager.Store) (bool, error) {
	var plan bool
	err := s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := requests.LockBasis(ctx, tx, c.chainID)
		if err != nil {
			return err
		}
		q := s.queries.WithTx(tx)
		if _, err := q.LockDataset(ctx, c.datasetID); err != nil {
			return err
		}
		// Discover application work without a request lock. Publication takes
		// the request then the work row, never the Client dataset or action.
		due, err := requests.DueApplications(ctx, tx, txmanager.CallerProving, c.datasetID)
		if err != nil {
			return err
		}
		if len(due) == 0 {
			pending, err := q.HasOutstandingAction(ctx, c.datasetID)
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
		actionID := due[0]
		if _, err := q.LockAction(ctx, proofsql.LockActionParams{ID: actionID, DatasetID: c.datasetID}); err != nil {
			return err
		}
		consumed, err := requests.ConsumeApplication(ctx, tx, actionID)
		if err != nil {
			return err
		}
		if consumed {
			outcome, err := requests.ReadOutcome(ctx, tx, actionID, basis)
			if err != nil {
				return err
			}
			// Restored applicability is published independently, including
			// when the revision has not changed. Leave the action untouched
			// until the executor can identify a current outcome.
			if !outcome.RevalidationRequired {
				if err := q.ApplyOutcome(ctx, proofsql.ApplyOutcomeParams{ID: actionID, Revision: outcome.Revision,
					Resolved: outcome.Stopped || outcome.Receipt != nil}); err != nil {
					return err
				}
			}
		}
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		return finish(ctx, q, c, 0)
	})
	return plan, err
}

type savedAction struct {
	Key         string
	Expected    []byte
	Incarnation clientservice.DatasetIncarnation
}

func (s *Store) GetAction(ctx context.Context, scope string, id pgtype.UUID) (savedAction, error) {
	row, err := s.queries.GetAction(ctx, proofsql.GetActionParams{ID: id, Scope: scope})
	if err != nil {
		return savedAction{}, err
	}
	return savedAction{Key: row.SemanticKey, Expected: row.Expected, Incarnation: clientservice.DatasetIncarnation{
		DatasetID: row.DatasetID, VerifierDatasetID: row.VerifierDatasetID, CreationInclusionRevision: row.CreationInclusionRevision,
		CreationBlock: row.CreationBlockNumber, CreationHash: row.CreationBlockHash, CreationTx: row.CreationTxHash,
	}}, nil
}

// EnqueueAction installs an exact action, its executor request and its wake
// key in one fenced commit, after revalidating the pre-I/O branch and local slot.
func (s *Store) EnqueueAction(ctx context.Context, c Lease, admission *clientservice.Store, requests *txmanager.Store,
	observed txmanager.Basis, incarnation clientservice.DatasetIncarnation, fwss, scope, key string, expected []byte, isProof bool, call txmanager.Call) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		basis, err := requests.LockBasis(ctx, tx, c.chainID)
		if err != nil {
			return err
		}
		if basis != observed {
			return ErrDatasetChanged
		}
		q := s.queries.WithTx(tx)
		current, err := admission.LockCurrentDataset(ctx, tx, c.chainID, c.datasetID)
		if errors.Is(err, clientservice.ErrNotFound) || (err == nil && current != incarnation) {
			return ErrDatasetChanged
		}
		if err != nil {
			return err
		}
		pending, err := q.HasOutstandingAction(ctx, c.datasetID)
		if err != nil {
			return err
		}
		if pending {
			return ErrDatasetChanged
		}
		id, err := q.InsertAction(ctx, proofsql.InsertActionParams{
			DatasetID: c.datasetID, ChainID: c.chainID, SemanticKey: key, Expected: expected, IsProof: isProof,
			VerifierDatasetID: incarnation.VerifierDatasetID, CreationInclusionRevision: incarnation.CreationInclusionRevision,
			CreationBlockNumber: incarnation.CreationBlock, CreationBlockHash: incarnation.CreationHash, CreationTxHash: incarnation.CreationTx,
		})
		if err != nil {
			return err
		}
		if err := requests.EnqueueProof(ctx, tx, id, c.datasetID, call, fwss, scope); err != nil {
			return err
		}
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		// Reject a plan if an older request published an outcome before we
		// took the work lock. This lookup must not lock those requests.
		due, err := requests.DueApplications(ctx, tx, txmanager.CallerProving, c.datasetID)
		if err != nil {
			return err
		}
		if len(due) != 0 {
			return ErrDatasetChanged
		}
		return finish(ctx, q, c, waitForWake)
	})
}

func (s *Store) latestApplicableProofs(ctx context.Context, chainID int64, scope string) ([]proofsql.LatestApplicableProofsRow, error) {
	return s.queries.LatestApplicableProofs(ctx, proofsql.LatestApplicableProofsParams{ChainID: chainID, Scope: scope})
}
