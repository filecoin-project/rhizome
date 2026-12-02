package postgres

import (
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestBaselineInstall(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	first, second := pools[0], pools[1]
	if err := Ready(ctx, second); !errors.Is(err, errNotInstalled) {
		t.Fatalf("readiness before installation: %v", err)
	}

	// Force a DDL failure after the admission tables have been created.
	if _, err := first.Exec(ctx, `CREATE TABLE proof_actions ()`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, first); err == nil {
		t.Fatal("installation succeeded despite a conflicting table")
	}
	if err := Ready(ctx, second); !errors.Is(err, errNotInstalled) {
		t.Fatalf("readiness after failed installation: %v", err)
	}
	if _, err := first.Exec(ctx, `DROP TABLE proof_actions`); err != nil {
		t.Fatal(err)
	}

	// Both installers must succeed on retry. Any DDL left behind by the
	// failed attempt would prevent the baseline from installing.
	result := make(chan error, 1)
	go func() { result <- Migrate(ctx, first) }()
	err := Migrate(ctx, second)
	if otherErr := <-result; err != nil || otherErr != nil {
		t.Fatalf("concurrent installation: %v, %v", err, otherErr)
	}
	if err := Ready(ctx, second); err != nil {
		t.Fatalf("readiness after installation: %v", err)
	}
}

func TestUnsignedNumericRoundTrip(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	if err := Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	for _, want := range []uint64{0, uint64(math.MaxInt64) + 1, 10_000_000_000_000_000_000, math.MaxUint64} {
		var got uint64
		err := pools[0].QueryRow(ctx, `SELECT $1::numeric::uint64`, want).Scan(&got)
		if err != nil || got != want {
			t.Fatalf("round trip %d: got %d, %v", want, got, err)
		}
	}

	var overflow uint64
	if err := pools[0].QueryRow(ctx, `SELECT $1::numeric + 1`, uint64(math.MaxUint64)).Scan(&overflow); err == nil {
		t.Fatal("accepted a numeric greater than MaxUint64")
	}

	limit := new(big.Int).Lsh(big.NewInt(1), 256)
	max := new(big.Int).Sub(limit, big.NewInt(1))
	wide, _ := uint256.FromBig(max)
	power, _ := uint256.FromBig(new(big.Int).Exp(big.NewInt(10), big.NewInt(72), nil))
	for _, want := range []*uint256.Int{nil, new(uint256.Int), &wide, &power} {
		var got *uint256.Int
		err := pools[0].QueryRow(ctx, `SELECT $1::numeric::uint256`, want).Scan(&got)
		if err != nil || (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Fatalf("uint256 round trip %v: got %v, %v", want, got, err)
		}
	}
	var invalid uint256.Int
	if err := pools[0].QueryRow(ctx, `SELECT NULL::numeric`).Scan(&invalid); err == nil {
		t.Fatal("decoded NULL into a required uint256")
	}
	if err := pools[0].QueryRow(ctx, `SELECT $1::numeric + 1`, wide).Scan(&invalid); err == nil {
		t.Fatal("decoded a numeric greater than MaxUint256")
	}
	for _, invalidValue := range []string{"-1", "0.5", "NaN", "Infinity"} {
		if err := pools[0].QueryRow(ctx, `SELECT $1::text::numeric`, invalidValue).Scan(&invalid); err == nil {
			t.Errorf("decoded %s as uint256", invalidValue)
		}
	}
}

func TestUnsignedDomainsRejectOutOfRange(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	if err := Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`SELECT (-1)::uint64`,
		`SELECT 18446744073709551616::uint64`,
		`SELECT 18446744073709551615::assignable_sender_nonce`,
		`SELECT (-1)::uint256`,
		`SELECT 115792089237316195423570985008687907853269984665640564039457584007913129639936::uint256`,
	} {
		_, err := pools[0].Exec(ctx, query)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Errorf("%s: want check violation, got %v", query, err)
		}
	}
}

func TestDeploymentRegistryIsImmutable(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	d := chainevidence.Deployment{ChainID: 314, Verifier: common.HexToAddress("0x1"),
		FilecoinPay: common.HexToAddress("0x2"), FWSS: common.HexToAddress("0x3")}
	testdb.Deployments(t, ctx, pool, d, d)
	other := d
	other.ChainID++
	testdb.Deployments(t, ctx, pool, other)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := chainevidence.LockBasis(ctx, tx, d.ChainID); err != nil {
			return err
		}
		return chainevidence.AdvanceBasis(ctx, tx, d.ChainID)
	}); err != nil {
		t.Fatal(err)
	}
	testdb.Deployments(t, ctx, pool, d) // A repeat install preserves the current fork counter.
	for _, scope := range []struct{ chain, branch int64 }{{d.ChainID, 2}, {other.ChainID, 1}} {
		var branch int64
		if err := pool.QueryRow(ctx, `SELECT branch FROM chain_networks WHERE chain_id = $1`, scope.chain).Scan(&branch); err != nil || branch != scope.branch {
			t.Fatalf("chain %d branch = %d, %v; want %d", scope.chain, branch, err, scope.branch)
		}
	}

	for _, tc := range []struct {
		name   string
		change func(*chainevidence.Deployment)
	}{
		{"fwss", func(d *chainevidence.Deployment) { d.FWSS = common.HexToAddress("0x4") }},
		{"verifier", func(d *chainevidence.Deployment) { d.Verifier = common.HexToAddress("0x4") }},
		{"filecoin_pay", func(d *chainevidence.Deployment) { d.FilecoinPay = common.HexToAddress("0x4") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conflict := d
			tc.change(&conflict)
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return chainevidence.InstallDeployment(ctx, tx, conflict)
			}); err == nil {
				t.Fatal("installed a conflicting binding for a registered chain")
			}
			if err := chainevidence.VerifyDeployment(ctx, pool, conflict); err == nil {
				t.Fatal("verified a conflicting binding for a registered chain")
			}
		})
	}
	for _, query := range []string{
		`UPDATE chain_networks SET fwss = 'changed' WHERE chain_id = 314`,
		`UPDATE chain_networks SET branch = 3, verifier = 'changed' WHERE chain_id = 314`,
		`DELETE FROM chain_networks WHERE chain_id = 314`,
	} {
		_, err := pool.Exec(ctx, query)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "P0001" {
			t.Fatalf("%s: want immutable binding error, got %v", query, err)
		}
	}
	if err := chainevidence.VerifyDeployment(ctx, pool, d); err != nil {
		t.Fatal(err)
	}
}

func TestBackendBindingIsPinned(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	pool := pools[0]
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	d := chainevidence.Deployment{ChainID: 314, FWSS: common.HexToAddress("0x1"),
		Verifier: common.HexToAddress("0x2"), FilecoinPay: common.HexToAddress("0x3")}
	otherChain := d
	otherChain.ChainID++
	testdb.Deployments(t, ctx, pool, d, otherChain)
	binding := storage.Binding{ChainID: d.ChainID, FWSS: d.FWSS.Hex(), Verifier: d.Verifier.Hex(),
		FilecoinPay: d.FilecoinPay.Hex(), Payer: common.HexToAddress("0x4").Hex()}
	writer, reader := storage.New(pool), storage.New(pools[1])
	install := func(b storage.Binding) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return writer.InstallBinding(ctx, tx, b) })
	}

	wrongContracts := binding
	wrongContracts.FWSS = wrongContracts.Verifier
	if err := install(wrongContracts); err == nil {
		t.Fatal("installed a backend with contracts outside the chain pin")
	}
	if err := reader.VerifyBinding(ctx, binding); err == nil {
		t.Fatal("failed installation left a backend pin")
	}
	if err := install(binding); err != nil {
		t.Fatal(err)
	}
	if err := install(binding); err != nil {
		t.Fatalf("reinstalling the same backend binding: %v", err)
	}
	wrongPayer, wrongChain := binding, binding
	wrongPayer.Payer = common.HexToAddress("0x5").Hex()
	wrongChain.ChainID = otherChain.ChainID
	for _, conflict := range []storage.Binding{wrongPayer, wrongChain} {
		if err := install(conflict); err == nil {
			t.Fatalf("reinstalled a conflicting backend binding: %+v", conflict)
		}
		if err := reader.VerifyBinding(ctx, conflict); err == nil {
			t.Fatalf("verified a conflicting backend binding: %+v", conflict)
		}
	}
	_, err := pool.Exec(ctx, `UPDATE storage_backend_binding SET payer = $1 WHERE singleton`, wrongPayer.Payer)
	var immutableErr *pgconn.PgError
	if !errors.As(err, &immutableErr) || immutableErr.Code != "P0001" {
		t.Fatalf("want immutable backend binding error, got %v", err)
	}
	if err := reader.VerifyBinding(ctx, binding); err != nil {
		t.Fatal(err)
	}
}
