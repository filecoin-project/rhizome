// Package testdb provides isolated PostgreSQL schemas for integration tests.
package testdb

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	postgres "github.com/fergusstrange/embedded-postgres/v2"
	"github.com/fergusstrange/embedded-postgres/v2/eptest"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres/pgcodec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres opens n pools sharing one fresh schema on a disposable instance
// unless TEST_DATABASE_URL is set. Callers install their own migrations.
func Postgres(t *testing.T, n int) (context.Context, []*pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		pg := eptest.Start(t, postgres.DefaultConfig().Version(postgres.V17).Port(0).Password(rand.Text()))
		url = pg.ConnectionURL()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)

	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgxpool.NewWithConfig(ctx, config.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	name := pgx.Identifier{"rhizome_test_" + strings.ToLower(rand.Text())}.Sanitize()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The test context is canceled before cleanup runs.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, `DROP SCHEMA `+name+` CASCADE`); err != nil {
			t.Error(err)
		}
	})

	config.ConnConfig.RuntimeParams["search_path"] = name
	config.AfterConnect = pgcodec.AfterConnect
	pools := make([]*pgxpool.Pool, n)
	for i := range pools {
		pool, err := pgxpool.NewWithConfig(ctx, config.Copy())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		pools[i] = pool
	}
	return ctx, pools
}

// Deployments installs the immutable chain bindings needed by an isolated test.
func Deployments(t *testing.T, ctx context.Context, pool *pgxpool.Pool, deployments ...chainevidence.Deployment) {
	t.Helper()
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		for _, d := range deployments {
			if err := chainevidence.InstallDeployment(ctx, tx, d); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
