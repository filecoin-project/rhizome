// Package store persists upload routing, accepted admissions, and transaction work.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound   = errors.New("store: not found")
	ErrConflict   = errors.New("store: conflicting request")
	ErrLostClaim  = errors.New("store: work claim expired or superseded")
	ErrSenderBusy = senderlane.ErrBusy
	ErrInvalid    = errors.New("store: invalid input or transition")
)

//go:embed schema.sql
var schema string

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Ready checks that the runtime schema is installed without requiring migration
// privileges. Migration installs all tables atomically.
func (s *Store) Ready(ctx context.Context) error {
	var installed bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('rhizome_admissions') IS NOT NULL`).Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return errors.New("store: database schema is not installed")
	}
	return nil
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

// Migrate serializes schema installation across processes using this database.
func (s *Store) Migrate(ctx context.Context) error {
	return s.begin(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7194287461841165529)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS rhizome_schema_migrations (version integer PRIMARY KEY)`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO rhizome_schema_migrations VALUES (1) ON CONFLICT DO NOTHING`)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := senderlane.Install(ctx, tx); err != nil {
			return fmt.Errorf("install sender lane: %w", err)
		}
		if _, err := tx.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("install schema version 1: %w", err)
		}
		return nil
	})
}

type UploadConstraints struct {
	PieceCID string
	Size     *uint64
}

func (c UploadConstraints) equal(other UploadConstraints) bool {
	if c.PieceCID != other.PieceCID {
		return false
	}
	if c.Size == nil || other.Size == nil {
		return c.Size == other.Size
	}
	return *c.Size == *other.Size
}

type Upload struct {
	ID, Client, IdempotencyKey string
	ProviderID                 ProviderID
	Route                      ProviderRoute
	Constraints                UploadConstraints
}

const uploadColumns = `id::text, client, coalesce(idempotency_key, ''), provider_id, service_url, retrieval_url,
	coalesce(piece_cid, ''), piece_size`

func (s *Store) CreateUpload(ctx context.Context, client, idempotencyKey string, providerID ProviderID, route ProviderRoute, constraints UploadConstraints) (Upload, error) {
	if client == "" || providerID == "" || route.ServiceURL == "" || route.RetrievalURL == "" {
		return Upload{}, fmt.Errorf("%w: client, provider and route are required", ErrInvalid)
	}
	upload, err := scanUpload(s.pool.QueryRow(ctx, `
		INSERT INTO rhizome_uploads (client, idempotency_key, provider_id, service_url, retrieval_url, piece_cid, piece_size)
		VALUES ($1, nullif($2, ''), $3, $4, $5, nullif($6, ''), $7)
		ON CONFLICT (client, idempotency_key) DO NOTHING
		RETURNING `+uploadColumns,
		client, idempotencyKey, providerID, route.ServiceURL, route.RetrievalURL, constraints.PieceCID, constraints.Size))
	if !errors.Is(err, ErrNotFound) {
		return upload, err
	}

	// Use a new statement snapshot after a concurrent winner commits.
	upload, err = scanUpload(s.pool.QueryRow(ctx, `SELECT `+uploadColumns+`
		FROM rhizome_uploads WHERE client = $1 AND idempotency_key = $2`, client, idempotencyKey))
	if err == nil && !upload.Constraints.equal(constraints) {
		return Upload{}, ErrConflict
	}
	return upload, err
}

func (s *Store) GetUpload(ctx context.Context, client, id string) (Upload, error) {
	var uid pgtype.UUID
	if err := uid.Scan(id); err != nil {
		return Upload{}, ErrNotFound
	}
	return scanUpload(s.pool.QueryRow(ctx, `SELECT `+uploadColumns+`
		FROM rhizome_uploads WHERE client = $1 AND id = $2`, client, uid))
}

func scanUpload(row pgx.Row) (Upload, error) {
	var upload Upload
	err := row.Scan(&upload.ID, &upload.Client, &upload.IdempotencyKey, &upload.ProviderID,
		&upload.Route.ServiceURL, &upload.Route.RetrievalURL, &upload.Constraints.PieceCID, &upload.Constraints.Size)
	return upload, notFound(err)
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func hexWord(s string, digits int) (string, error) {
	if len(s) == digits+2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	if len(s) != digits || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	}) != -1 {
		return "", fmt.Errorf("%w: expected %d hex digits", ErrInvalid, digits)
	}
	return "0x" + strings.ToLower(s), nil
}

func uint256(s string) (string, error) {
	if len(s) == 0 || len(s) > 78 || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
		return "", fmt.Errorf("%w: expected unsigned 256-bit decimal", ErrInvalid)
	}
	const maxUint256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	if len(s) == len(maxUint256) && s > maxUint256 {
		return "", fmt.Errorf("%w: decimal exceeds 256 bits", ErrInvalid)
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return "0", nil
	}
	return s, nil
}
