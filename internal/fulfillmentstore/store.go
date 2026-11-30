// Package fulfillmentstore persists the devnet fulfillment coordinator's durable work.
package fulfillmentstore

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/db/fulfillment"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound   = errors.New("fulfillment store: not found")
	ErrConflict   = errors.New("fulfillment store: conflicting record")
	ErrInvalid    = errors.New("fulfillment store: invalid input or transition")
	ErrLeaseHeld  = errors.New("fulfillment store: coordinator lease is held")
	ErrLostLease  = errors.New("fulfillment store: coordinator lease expired or was superseded")
	ErrSenderBusy = senderlane.ErrBusy
)

type Store struct {
	pool    *pgxpool.Pool
	queries *fulfillment.Queries
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, queries: fulfillment.New(pool)}
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

type Lease struct {
	Scope      string
	Generation int64
}

// Acquire takes an unheld or expired lease using the database clock. Every
// acquisition (including after a release) gets a new, strictly increasing fence.
func (s *Store) Acquire(ctx context.Context, scope string, ttl time.Duration) (Lease, error) {
	if scope == "" || ttl < time.Microsecond {
		return Lease{}, ErrInvalid
	}
	generation, err := s.queries.AcquireLease(ctx, fulfillment.AcquireLeaseParams{Scope: scope, TtlUs: ttl.Microseconds()})
	if err != nil {
		return Lease{}, noRows(err, ErrLeaseHeld)
	}
	return Lease{Scope: scope, Generation: generation}, nil
}

func (s *Store) Renew(ctx context.Context, lease Lease, ttl time.Duration) error {
	if ttl < time.Microsecond {
		return ErrInvalid
	}
	return s.withLease(ctx, lease, func(_ pgx.Tx, q *fulfillment.Queries) error {
		return q.RenewLease(ctx, fulfillment.RenewLeaseParams{Scope: lease.Scope, TtlUs: ttl.Microseconds()})
	})
}

func (s *Store) Release(ctx context.Context, lease Lease) error {
	return s.withLease(ctx, lease, func(_ pgx.Tx, q *fulfillment.Queries) error {
		return q.ReleaseLease(ctx, lease.Scope)
	})
}

func (s *Store) withLease(ctx context.Context, lease Lease, apply func(pgx.Tx, *fulfillment.Queries) error) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		// Read the clock after the lock is acquired. Holding it through commit
		// makes every fenced write atomic with respect to lease takeover.
		q := s.queries.WithTx(tx)
		current, err := q.LockLease(ctx, fulfillment.LockLeaseParams{Scope: lease.Scope, Generation: lease.Generation})
		if err != nil {
			return noRows(err, ErrLostLease)
		}
		if !current {
			return ErrLostLease
		}
		return apply(tx, q)
	})
}

type Record struct {
	Revision int64
	Value    []byte
}

type NamedRecord struct {
	Key string
	Record
}

func (s *Store) Load(ctx context.Context, scope, key string) (Record, error) {
	row, err := s.queries.LoadRecord(ctx, fulfillment.LoadRecordParams{Scope: scope, Key: key})
	return Record(row), noRows(err, ErrNotFound)
}

var escapePrefix = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// List returns up to limit records matching the literal prefix in key order.
func (s *Store) List(ctx context.Context, scope, prefix string, limit int) ([]NamedRecord, error) {
	if limit < 1 || limit > 256 {
		return nil, ErrInvalid
	}
	rows, err := s.queries.ListRecords(ctx, fulfillment.ListRecordsParams{
		Scope: scope, Pattern: escapePrefix.Replace(prefix) + "%", MaxRecords: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	records := make([]NamedRecord, len(rows))
	for i, row := range rows {
		records[i] = NamedRecord{Key: row.Key, Record: Record{Revision: row.Revision, Value: row.Value}}
	}
	return records, nil
}

// NextRecord returns the next record matching a literal prefix after the
// exclusive key cursor. The empty cursor starts a new sweep.
func (s *Store) NextRecord(ctx context.Context, scope, prefix, afterKey string) (NamedRecord, error) {
	row, err := s.queries.NextRecord(ctx, fulfillment.NextRecordParams{
		Scope: scope, Prefix: prefix, AfterKey: afterKey, Pattern: escapePrefix.Replace(prefix) + "%",
	})
	return NamedRecord{Key: row.Key, Record: Record{Revision: row.Revision, Value: row.Value}}, noRows(err, ErrNotFound)
}

// Save updates the exact observed revision; revision zero means absent.
func (s *Store) Save(ctx context.Context, lease Lease, key string, expectedRevision int64, value []byte) (Record, error) {
	if key == "" || expectedRevision < 0 || value == nil {
		return Record{}, ErrInvalid
	}
	var revision int64
	err := s.withLease(ctx, lease, func(_ pgx.Tx, q *fulfillment.Queries) error {
		var err error
		if expectedRevision == 0 {
			revision, err = q.InsertRecord(ctx, fulfillment.InsertRecordParams{Scope: lease.Scope, Key: key, Value: value})
		} else {
			revision, err = q.UpdateRecord(ctx, fulfillment.UpdateRecordParams{
				Scope: lease.Scope, Key: key, ExpectedRevision: expectedRevision, Value: value,
			})
		}
		return noRows(err, ErrConflict)
	})
	if err != nil {
		return Record{}, err
	}
	return Record{Revision: revision, Value: value}, nil
}

func noRows(err, substitute error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return substitute
	}
	return err
}
