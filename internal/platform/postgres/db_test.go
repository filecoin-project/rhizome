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
	"github.com/jackc/pgx/v5/pgtype"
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

func TestReceiptOutcomeIDs(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const fwss = "0x0000000000000000000000000000000000000001"
	testdb.Deployments(t, ctx, pool, chainevidence.Deployment{ChainID: 1, FWSS: common.HexToAddress(fwss)})
	if _, err := pool.Exec(ctx, `INSERT INTO senders (chain_id, sender) VALUES (1, 'sender')`); err != nil {
		t.Fatal(err)
	}
	var requestID pgtype.UUID
	err := pool.QueryRow(ctx, `INSERT INTO tx_requests (
		id, caller_module, caller_operation_id, wake_key,
		expected_entry_count, chain_id, fwss, sender, target, value, gas_limit, calldata
	) VALUES (gen_random_uuid(), 'client', gen_random_uuid(), gen_random_uuid(), 1, 1, $1, 'sender', $1, 0, 1, '\x01')
	RETURNING id`, fwss).Scan(&requestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes, issued)
		VALUES ($1, 1, 1, 'hash', '\x01', true)`, requestID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                        string
		success, hasDataset, hasIDs bool
		wantValid                   bool
	}{
		{"success_with_both", true, true, true, true},
		{"success_with_dataset_only", true, true, false, false},
		{"success_with_piece_only", true, false, true, false},
		{"proof_success_without_membership_ids", true, false, false, true},
		{"revert_with_both", false, true, true, false},
		{"revert_with_dataset_only", false, true, false, false},
		{"revert_with_piece_only", false, false, true, false},
		{"revert_with_neither", false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pieces := []uint64{}
			if tc.hasIDs {
				pieces = []uint64{math.MaxUint64}
			}
			_, err := pool.Exec(ctx, `INSERT INTO tx_receipts (request_id, attempt_number, block_hash, block_number, success, dataset_id, piece_ids)
				VALUES ($1, 1, $2, 1, $3, CASE WHEN $4 THEN 1 END, $5::numeric[]::uint64[])`, requestID, tc.name, tc.success, tc.hasDataset, pieces)
			if tc.wantValid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "receipts_outcome_ids_check" {
				t.Fatalf("want receipt outcome ID check violation, got %v", err)
			}
		})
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
	var fkErr *pgconn.PgError
	if err := install(wrongContracts); !errors.As(err, &fkErr) || fkErr.Code != "23503" {
		t.Fatalf("want foreign key violation for backend contracts outside the chain pin, got %v", err)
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
