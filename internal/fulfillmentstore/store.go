// Package fulfillmentstore persists the devnet fulfillment coordinator's durable work.
package fulfillmentstore

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound   = errors.New("fulfillment store: not found")
	ErrConflict   = errors.New("fulfillment store: conflicting record")
	ErrInvalid    = errors.New("fulfillment store: invalid input or transition")
	ErrLeaseHeld  = errors.New("fulfillment store: coordinator lease is held")
	ErrLostLease  = errors.New("fulfillment store: coordinator lease expired or was superseded")
	ErrSenderBusy = store.ErrSenderBusy
)

//go:embed schema.sql
var schema string

//go:embed proof_sweep.sql
var proofSweepSchema string

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Migrate installs the fulfillment schema after the admission schema is present.
// Use the admission migration's advisory lock because this migration extends it.
func (s *Store) Migrate(ctx context.Context) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7194287461841165529)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS rhizome_fulfillment_migrations (version integer PRIMARY KEY)`); err != nil {
			return err
		}
		for i, migration := range [...]string{schema, proofSweepSchema} {
			version := i + 1
			tag, err := tx.Exec(ctx, `INSERT INTO rhizome_fulfillment_migrations VALUES ($1) ON CONFLICT DO NOTHING`, version)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 0 {
				if _, err := tx.Exec(ctx, migration, pgx.QueryExecModeSimpleProtocol); err != nil {
					return fmt.Errorf("install fulfillment schema version %d: %w", version, err)
				}
			}
		}
		return nil
	})
}

// Ready checks the atomically installed runtime schema without DDL privileges.
func (s *Store) Ready(ctx context.Context) error {
	var installed bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('rhizome_fulfillment_resolved_proofs') IS NOT NULL`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return errors.New("fulfillment store: database schema is not installed")
	}
	return nil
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
	lease := Lease{Scope: scope}
	err := s.pool.QueryRow(ctx, `INSERT INTO rhizome_fulfillment_leases AS l (scope, generation, lease_until)
		VALUES ($1, 1, clock_timestamp() + ($2::bigint * interval '1 microsecond'))
		ON CONFLICT (scope) DO UPDATE SET generation = l.generation + 1,
		lease_until = clock_timestamp() + ($2::bigint * interval '1 microsecond')
		WHERE l.lease_until <= clock_timestamp()
		RETURNING generation`, scope, ttl.Microseconds()).Scan(&lease.Generation)
	if err != nil {
		return Lease{}, noRows(err, ErrLeaseHeld)
	}
	return lease, nil
}

func (s *Store) Renew(ctx context.Context, lease Lease, ttl time.Duration) error {
	if ttl < time.Microsecond {
		return ErrInvalid
	}
	return s.withLease(ctx, lease, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_leases
			SET lease_until = clock_timestamp() + ($2::bigint * interval '1 microsecond')
			WHERE scope = $1`, lease.Scope, ttl.Microseconds())
		return err
	})
}

func (s *Store) Release(ctx context.Context, lease Lease) error {
	return s.withLease(ctx, lease, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_leases SET lease_until = '-infinity' WHERE scope = $1`, lease.Scope)
		return err
	})
}

func (s *Store) withLease(ctx context.Context, lease Lease, apply func(pgx.Tx) error) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		// Read the clock after the lock is acquired. Holding it through commit
		// makes every fenced write atomic with respect to lease takeover.
		var current bool
		err := tx.QueryRow(ctx, `WITH locked AS MATERIALIZED (
			SELECT generation, lease_until FROM rhizome_fulfillment_leases WHERE scope = $1 FOR UPDATE
		)
		SELECT generation = $2 AND lease_until > clock_timestamp() FROM locked`, lease.Scope, lease.Generation).Scan(&current)
		if err != nil {
			return noRows(err, ErrLostLease)
		}
		if !current {
			return ErrLostLease
		}
		return apply(tx)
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
	var record Record
	err := s.pool.QueryRow(ctx, `SELECT revision, value FROM rhizome_fulfillment_records WHERE scope = $1 AND key = $2`,
		scope, key).Scan(&record.Revision, &record.Value)
	return record, noRows(err, ErrNotFound)
}

var escapePrefix = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// List returns up to limit records matching the literal prefix in key order.
func (s *Store) List(ctx context.Context, scope, prefix string, limit int) ([]NamedRecord, error) {
	if limit < 1 || limit > 256 {
		return nil, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT key, revision, value FROM rhizome_fulfillment_records
		WHERE scope = $1 AND key LIKE $2 ESCAPE '!' ORDER BY key LIMIT $3`, scope, escapePrefix.Replace(prefix)+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []NamedRecord
	for rows.Next() {
		var record NamedRecord
		if err := rows.Scan(&record.Key, &record.Revision, &record.Value); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

// NextRecord returns the next record matching a literal prefix after the
// exclusive key cursor. The empty cursor starts a new sweep.
func (s *Store) NextRecord(ctx context.Context, scope, prefix, afterKey string) (NamedRecord, error) {
	var record NamedRecord
	err := s.pool.QueryRow(ctx, `SELECT key, revision, value FROM rhizome_fulfillment_records
		WHERE scope = $1 AND key >= $2 AND key > $3 AND key LIKE $4 ESCAPE '!' ORDER BY key LIMIT 1`,
		scope, prefix, afterKey, escapePrefix.Replace(prefix)+"%").Scan(&record.Key, &record.Revision, &record.Value)
	return record, noRows(err, ErrNotFound)
}

// Save updates the exact observed revision; revision zero means absent.
func (s *Store) Save(ctx context.Context, lease Lease, key string, expectedRevision int64, value []byte) (Record, error) {
	if key == "" || expectedRevision < 0 || value == nil {
		return Record{}, ErrInvalid
	}
	var revision int64
	err := s.withLease(ctx, lease, func(tx pgx.Tx) error {
		if expectedRevision == 0 {
			return noRows(tx.QueryRow(ctx, `INSERT INTO rhizome_fulfillment_records (scope, key, revision, value)
				VALUES ($1, $2, 1, $3) ON CONFLICT (scope, key) DO NOTHING RETURNING revision`,
				lease.Scope, key, value).Scan(&revision), ErrConflict)
		}
		return noRows(tx.QueryRow(ctx, `UPDATE rhizome_fulfillment_records SET revision = revision + 1, value = $4
			WHERE scope = $1 AND key = $2 AND revision = $3 RETURNING revision`,
			lease.Scope, key, expectedRevision, value).Scan(&revision), ErrConflict)
	})
	if err != nil {
		return Record{}, err
	}
	return Record{Revision: revision, Value: value}, nil
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func noRows(err, substitute error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return substitute
	}
	return err
}
