package storage

import (
	"context"
	"errors"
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
	providers := map[string]Provider{
		"A": {ID: "A", Payee: address("5"), ReplicaEligible: true},
		"B": {ID: "B", Payee: address("6"), ReplicaEligible: true},
		"C": {ID: "C", Payee: address("7"), ReplicaEligible: true},
	}
	reader := &Worker{store: other, bindings: projectProviderSQLBindings(providers)}
	requireCapacity := func(w *Worker, profile string, want bool) {
		t.Helper()
		got, err := w.HasEnoughEligibleDestinations(ctx, profile)
		if err != nil || got != want {
			t.Fatalf("enough eligible destinations for %q = %t, %v; want %t", profile, got, err, want)
		}
	}
	id := mustRegister(db, r)
	requireReplay := func(s *Store) {
		t.Helper()
		if got := mustRegister(s, r); got != id {
			t.Fatalf("replay returned %s, want original %s", got, id)
		}
	}
	for _, query := range []string{
		`UPDATE storage_datasets SET assigned_dataset_id = 987 WHERE id = $1::text::uuid`,
		`UPDATE storage_datasets SET profile = 'different-profile' WHERE id = $1::text::uuid`,
	} {
		if _, err := other.pool.Exec(ctx, query, id); err == nil {
			t.Fatalf("changed a pinned registration with %s", query)
		}
	}
	requireReplay(other)
	sibling := r
	sibling.Creation.TxHash, sibling.Creation.DataSetID, sibling.Creation.ClientDataSetID = hash("3"), 9, uint256.Int{}
	sibling.Payee = address("8")
	if _, err := other.RegisterDataset(ctx, sibling); !errors.Is(err, ErrWritableDatasetConflict) {
		t.Fatalf("registering a second writable dataset at a different payee for the same provider and profile: %v", err)
	}
	sibling.Payee = r.Payee
	b := r
	b.ProviderID, b.Payee = "B", address("6")
	b.Creation.TxHash, b.Creation.DataSetID, b.Creation.ClientDataSetID = hash("5"), 10, uint256.FromUint64(10)
	mustRegister(db, b)
	requireCapacity(reader, r.Profile, false)

	c := r
	c.ProviderID, c.Payee = "C", address("7")
	c.Creation.TxHash, c.Creation.DataSetID, c.Creation.ClientDataSetID = hash("6"), 11, uint256.FromUint64(11)
	thirdProvider := mustRegister(db, c)
	requireCapacity(reader, r.Profile, true)
	requireCapacity(reader, "different-profile", false)
	mismatched := &Worker{store: other, bindings: projectProviderSQLBindings(map[string]Provider{
		"A": providers["A"],
		"B": {ID: "B", Payee: providers["C"].Payee, ReplicaEligible: true},
		"C": {ID: "C", Payee: providers["B"].Payee, ReplicaEligible: true},
	})}
	requireCapacity(mismatched, r.Profile, false)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reader.HasEnoughEligibleDestinations(canceled, r.Profile); !errors.Is(err, context.Canceled) {
		t.Fatalf("failed eligibility read = %v; want context cancellation", err)
	}

	if err := other.SetDatasetEligible(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	requireReplay(db)
	requireCapacity(reader, r.Profile, false)
	second := mustRegister(db, sibling)
	if err := other.SetDatasetEligible(ctx, id, true); !errors.Is(err, ErrWritableDatasetConflict) {
		t.Fatalf("re-enabling the previous dataset while the successor is writable: %v", err)
	}
	requireCapacity(reader, r.Profile, true)
	if err := other.SetDatasetEligible(ctx, second, false); err != nil {
		t.Fatal(err)
	}

	replacement := r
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
	requireReplay(db)
	requireCapacity(reader, r.Profile, true)
	if _, err := other.pool.Exec(ctx, `UPDATE storage_datasets SET access_mode = 'restricted', access_scope = 'tenant'
		WHERE id = $1::text::uuid`, replacementID); err != nil {
		t.Fatal(err)
	}
	requireCapacity(reader, r.Profile, false)
	if err := db.SetDatasetEligible(ctx, second, true); err != nil {
		t.Fatal(err)
	}
	requireCapacity(reader, r.Profile, true)
	if err := db.MarkDatasetLost(ctx, thirdProvider); err != nil {
		t.Fatal(err)
	}
	requireCapacity(reader, r.Profile, false)
	replacement.Branch++
	if _, err := db.RegisterDataset(ctx, replacement); err == nil {
		t.Fatal("registered against a different reconciliation basis")
	}
}

func TestConfiguredDestinationShortfallDoesNotNeedDatabase(t *testing.T) {
	w := &Worker{bindings: projectProviderSQLBindings(map[string]Provider{
		"A": {ID: "A", ReplicaEligible: true},
		"B": {ID: "B", ReplicaEligible: true},
		"C": {ID: "C"},
	})}
	if enough, err := w.HasEnoughEligibleDestinations(context.Background(), placementprofile.Standard); err != nil || enough {
		t.Fatalf("two eligible providers among three configured = %t, %v; want known shortfall", enough, err)
	}
}
