package proving

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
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
	count, err := q.FinishDataset(ctx, proofsql.FinishDatasetParams{DatasetID: c.datasetID, DelayUs: next.Microseconds()})
	if err != nil {
		return err
	}
	assert.That(ctx, count == 1, "finishing a fenced proof lease updates exactly one work row",
		"dataset_id", c.datasetID, "affected_rows", count)
	return nil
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

func (s *Store) hasOutstandingAction(ctx context.Context, c Lease) (bool, error) {
	return s.queries.HasOutstandingAction(ctx, proofsql.HasOutstandingActionParams{ChainID: c.chainID, DatasetID: c.datasetID})
}

type savedAction struct {
	Expected    []byte
	Incarnation clientservice.DatasetIncarnation
}

func (s *Store) GetAction(ctx context.Context, id pgtype.UUID) (savedAction, error) {
	row, err := s.queries.GetAction(ctx, id)
	if err != nil {
		return savedAction{}, err
	}
	return savedAction{Expected: row.Expected, Incarnation: clientservice.DatasetIncarnation{
		DatasetID: row.DatasetID, VerifierDatasetID: row.VerifierDatasetID,
		CreationBlock: row.CreationBlockNumber, CreationHash: row.CreationBlockHash, CreationTx: row.CreationTxHash,
	}}, nil
}

// EnqueueAction installs an exact action, its executor request and its wake
// key in one fenced commit, after revalidating the pre-I/O branch and local slot.
func (s *Store) EnqueueAction(ctx context.Context, c Lease, admission *clientservice.Store, requests *txmanager.Store,
	observed txmanager.Basis, incarnation clientservice.DatasetIncarnation, fwss string, expected []byte, isProof bool, call txmanager.Call) error {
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
		id, err := q.InsertAction(ctx, proofsql.InsertActionParams{
			DatasetID: c.datasetID, ChainID: c.chainID, Expected: expected, IsProof: isProof,
			VerifierDatasetID: incarnation.VerifierDatasetID,
			CreationBlockNumber: incarnation.CreationBlock, CreationBlockHash: incarnation.CreationHash, CreationTxHash: incarnation.CreationTx,
		})
		if err != nil {
			return err
		}
		if err := requests.EnqueueProof(ctx, tx, id, c.datasetID, call, fwss); err != nil {
			return err
		}
		if err := fence(ctx, q, c); err != nil {
			return err
		}
		// Publication wakes under the work lock in the same commit as the
		// outcome update. Check older requests after taking that lock, without
		// locking those requests in reverse order.
		pending, err := q.HasOutstandingAction(ctx, proofsql.HasOutstandingActionParams{
			ChainID: c.chainID, DatasetID: c.datasetID, NewActionID: id,
		})
		if err != nil {
			return err
		}
		if pending {
			return ErrDatasetChanged
		}
		return finish(ctx, q, c, waitForWake)
	})
}

func (s *Store) latestApplicableProofs(ctx context.Context, chainID int64) ([]proofsql.LatestApplicableProofsRow, error) {
	return s.queries.LatestApplicableProofs(ctx, chainID)
}
