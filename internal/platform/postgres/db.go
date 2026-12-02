// Package postgres owns the PostgreSQL schema lifecycle.
package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:generate go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.30.0 generate

//go:embed schema.sql
var schema string

//go:embed storage.sql
var storageSchema string

//go:embed networks.sql
var networkSchema string

const schemaVersion = 10

var errNotInstalled = errors.New("database schema is not installed")

// Migrate installs the entire baseline atomically. The version row becomes
// visible only when the schema is ready for all owners.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	return Install(ctx, pool, nil)
}

// Install applies the baseline and optional module-owned initial bindings in
// one transaction. Re-running it does not provision new bindings.
func Install(ctx context.Context, pool *pgxpool.Pool, provision func(context.Context, pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7194287461841165529)`); err != nil {
			return err
		}
		var installed bool
		// Read the catalogs through the statement snapshot after acquiring the
		// lock, rather than resolving the name through the catalog cache.
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_class c
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = current_schema() AND c.relname = 'schema_version'
			)`).Scan(&installed); err != nil {
			return err
		}
		if installed {
			return ready(ctx, tx)
		}
		if _, err := tx.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("install database schema: %w", err)
		}
		if _, err := tx.Exec(ctx, networkSchema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("install chain registry: %w", err)
		}
		if _, err := tx.Exec(ctx, storageSchema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("install storage schema: %w", err)
		}
		if provision != nil {
			if err := provision(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO schema_version (version) VALUES ($1)`, schemaVersion)
		return err
	})
}

// Ready checks the installed version without requiring DDL privileges.
func Ready(ctx context.Context, pool *pgxpool.Pool) error {
	return ready(ctx, pool)
}

func ready(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var version int
	err := db.QueryRow(ctx, `SELECT version FROM schema_version`).Scan(&version)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows), errors.As(err, &pgErr) && pgErr.Code == "42P01":
		return errNotInstalled
	case err != nil:
		return err
	case version != schemaVersion:
		return fmt.Errorf("database schema version %d; expected %d", version, schemaVersion)
	default:
		return nil
	}
}
