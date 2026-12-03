package storage

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
)

func TestPostgresBackendRegistrationPinsIncarnationAndCountsDistinctProviders(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	db, other := New(pools[0]), New(pools[1])
	address := func(ch string) string { return "0x" + strings.Repeat(ch, 40) }
	hash := func(ch string) string { return "0x" + strings.Repeat(ch, 64) }
	chain := chainevidence.Deployment{ChainID: 314, FWSS: common.HexToAddress(address("1")),
		Verifier: common.HexToAddress(address("2")), FilecoinPay: common.HexToAddress(address("3"))}
	if err := postgres.Install(ctx, pools[0], func(ctx context.Context, tx pgx.Tx) error {
		if err := chainevidence.InstallDeployment(ctx, tx, chain); err != nil {
			return err
		}
		return db.InstallBinding(ctx, tx, Binding{ChainID: chain.ChainID, FWSS: chain.FWSS.Hex(),
			Verifier: chain.Verifier.Hex(), FilecoinPay: chain.FilecoinPay.Hex(), Payer: address("4")})
	}); err != nil {
		t.Fatal(err)
	}

	r := DatasetRegistration{ProviderID: "A",
		Payer: address("4"), Payee: address("5"), Profile: placementprofile.Standard, Branch: 1,
		Creation: Inclusion{TxHash: hash("1"), BlockHash: hash("2"), BlockNumber: 35, DataSetID: 8,
			ClientDataSetID: uint256.Int{23: 1, 31: 105}, Success: true, Finalized: true}}
	mustRegister := func(s *Store, registration DatasetRegistration) string {
		t.Helper()
		id, err := s.RegisterDataset(ctx, registration)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	assessment := testAssessment("A", "B")
	reader := &Worker{store: other, bindings: projectProviderSQLBindings(map[string]Provider{
		"A": {ID: "A", Payee: address("5")},
		"B": {ID: "B", Payee: address("6")},
	}, assessment)}
	count := func(want int) {
		t.Helper()
		got, err := reader.EligibleDestinations(ctx, r.Profile)
		if err != nil || got != want {
			t.Fatalf("eligible providers = %d, %v; want %d", got, err, want)
		}
	}
	id := mustRegister(db, r)
	for _, query := range []string{
		`UPDATE storage_datasets SET assigned_dataset_id = 987 WHERE id = $1::text::uuid`,
		`UPDATE storage_datasets SET profile = 'different-profile' WHERE id = $1::text::uuid`,
	} {
		if _, err := other.pool.Exec(ctx, query, id); err == nil {
			t.Fatalf("changed a pinned registration with %s", query)
		}
	}
	if got := mustRegister(other, r); got != id {
		t.Fatalf("replay returned %s, want original %s", got, id)
	}
	sibling := r
	sibling.Creation.TxHash, sibling.Creation.DataSetID, sibling.Creation.ClientDataSetID = hash("3"), 9, uint256.Int{}
	second := mustRegister(db, sibling)
	count(1)
	mismatched := &Worker{store: other, bindings: projectProviderSQLBindings(map[string]Provider{
		"A": {ID: "A", Payee: address("6")},
		"B": {ID: "B", Payee: address("5")},
	}, assessment)}
	if got, err := mismatched.EligibleDestinations(ctx, r.Profile); err != nil || got != 0 {
		t.Fatalf("mismatched configured payee counted as eligible: %d, %v", got, err)
	}
	if err := other.SetDatasetEligible(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if err := other.SetDatasetEligible(ctx, second, false); err != nil {
		t.Fatal(err)
	}
	mustRegister(db, r)
	count(0)

	replacement := r
	replacement.ProviderID, replacement.Payee = "B", address("6")
	replacement.Creation.BlockHash = hash("4")
	if _, err := other.RegisterDataset(ctx, replacement); err == nil {
		t.Fatal("registered another incarnation while the numeric dataset ID was still live")
	}
	if err := db.MarkDatasetLost(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := other.SetDatasetEligible(ctx, id, true); err == nil {
		t.Fatal("re-enabled a lost incarnation")
	}
	replacementID := mustRegister(other, replacement)
	if replacementID == id {
		t.Fatal("replacement reused the lost incarnation")
	}
	count(1)
	if _, err := other.pool.Exec(ctx, `UPDATE storage_datasets SET access_mode = 'restricted', access_scope = 'tenant'
		WHERE id = $1::text::uuid`, replacementID); err != nil {
		t.Fatal(err)
	}
	count(0)
	replacement.Branch++
	if _, err := db.RegisterDataset(ctx, replacement); err == nil {
		t.Fatal("registered against a different reconciliation basis")
	}
}
