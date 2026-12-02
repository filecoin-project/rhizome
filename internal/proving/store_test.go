package proving

import (
	"bytes"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestProofScopeRetainsLegacyEncoding(t *testing.T) {
	cfg := evm.Config{
		ChainID:  math.MaxInt64,
		Verifier: common.HexToAddress("0x52908400098527886e0f7030069857d2e4169ee7"),
		FWSS:     common.HexToAddress("0x0000000000000000000000000000000000000002"),
		Sender:   common.HexToAddress("0x0000000000000000000000000000000000000003"),
	}
	const retained = "devnet-proof/65e6e4dd873a343a8d16ddd703451ec9ad977e8ceebf811fcfda8b877a019a3b"
	if got := NewWorker(nil, nil, nil, nil, cfg, nil, nil).ProofScope(); got != retained {
		t.Fatalf("proof scope = %s, want retained scope %s", got, retained)
	}
}

func TestPostgresProofActionHandoffSurvivesLeaseTakeover(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	first, next := NewStore(pools[0]), NewStore(pools[1])
	requests := txmanager.NewStore(pools[1], txmanager.Wakes{Proving: WakeProofOutcome})
	value, ok := uint256.FromBig(new(big.Int).Lsh(big.NewInt(9), 128))
	if !ok {
		t.Fatal("invalid fixture call value")
	}
	call := txmanager.Call{ChainID: 314159, Value: value, GasLimit: 110_000, Data: []byte{5, 6, 7, 8},
		Sender: "0x0000000000000000000000000000000000000001", Target: "0x0000000000000000000000000000000000000002"}
	if err := postgres.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	const fwss = "0x0000000000000000000000000000000000000004"
	if err := pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		if err := chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: call.ChainID, FWSS: common.HexToAddress(fwss), Verifier: common.HexToAddress(call.Target),
			FilecoinPay: common.HexToAddress("0x0000000000000000000000000000000000000003"),
		}); err != nil {
			return err
		}
		return chainevidence.EnsureBasis(ctx, tx, call.ChainID)
	}); err != nil {
		t.Fatal(err)
	}
	basis, err := requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	const scope, dataset = "test-proof", uint64(72)
	if err := first.RegisterDataset(ctx, scope, call.ChainID, fwss, dataset); err != nil {
		t.Fatal(err)
	}
	const otherFWSS = "0x0000000000000000000000000000000000000005"
	if err := pgx.BeginFunc(ctx, pools[0], func(tx pgx.Tx) error {
		return chainevidence.InstallDeployment(ctx, tx, chainevidence.Deployment{
			ChainID: call.ChainID, FWSS: common.HexToAddress(otherFWSS), Verifier: common.HexToAddress(call.Target),
			FilecoinPay: common.HexToAddress("0x0000000000000000000000000000000000000003"),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.RegisterDataset(ctx, "other-proof", call.ChainID, otherFWSS, dataset); err != nil {
		t.Fatal(err)
	}
	required, err := first.RequiredDeployments(ctx)
	if err != nil || len(required) != 2 || required[0] != (Deployment{ChainID: call.ChainID, FWSS: fwss, Scope: scope}) ||
		required[1] != (Deployment{ChainID: call.ChainID, FWSS: otherFWSS, Scope: "other-proof"}) {
		t.Fatalf("retained proof deployment scopes = %+v, %v", required, err)
	}
	otherClaim, err := next.Claim(ctx, "other-proof", time.Minute)
	if err != nil || otherClaim.Dataset != dataset {
		t.Fatalf("other deployment did not retain an independent dataset lease: %+v, %v", otherClaim, err)
	}
	original, err := first.Claim(ctx, scope, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pools[1].Exec(ctx, `UPDATE fulfillment_dataset_work SET lease_until = clock_timestamp() WHERE id = $1`, original.id); err != nil {
		t.Fatal(err)
	}
	takeover, err := next.Claim(ctx, scope, time.Minute)
	if err != nil || takeover.Dataset != dataset {
		t.Fatalf("takeover lost proof dataset %d: %+v, %v", dataset, takeover, err)
	}
	if err := first.EnqueueAction(ctx, original, requests, basis, "stale", []byte("old challenge"), true, call); !errors.Is(err, ErrLostLease) {
		t.Fatalf("stale action publish: %v", err)
	}
	if _, err := requests.ClaimDue(ctx, time.Minute); !errors.Is(err, txmanager.ErrNotFound) {
		t.Fatalf("expired dataset claim escaped to the transaction executor: %v", err)
	}
	if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error { return chainevidence.AdvanceBasis(ctx, tx, call.ChainID) }); err != nil {
		t.Fatal(err)
	}
	if err := next.EnqueueAction(ctx, takeover, requests, basis, "old branch", []byte("old challenge"), true, call); !errors.Is(err, ErrDatasetChanged) {
		t.Fatalf("old-branch action publish: %v", err)
	}
	basis, err = requests.CurrentBasis(ctx, call.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.EnqueueAction(ctx, takeover, requests, basis, "current", []byte("new challenge"), true, call); err != nil {
		t.Fatal(err)
	}
	executionScopes, err := requests.RequiredScopes(ctx)
	if err != nil || len(executionScopes) != 1 || executionScopes[0] != (txmanager.ExecutionScope{
		ChainID: call.ChainID, FWSS: fwss, Sender: call.Sender, Target: call.Target,
	}) {
		t.Fatalf("retained proof execution scopes = %+v, %v", executionScopes, err)
	}
	claim, err := requests.ClaimDue(ctx, time.Minute)
	if err != nil || !bytes.Equal(claim.Call.Data, call.Data) || claim.Call.Value != call.Value {
		t.Fatalf("approved action did not retain the exact executable request: %+v, %v", claim, err)
	}
	var actionID pgtype.UUID
	if err := actionID.Scan(claim.ID); err != nil {
		t.Fatal(err)
	}
	intent, err := first.GetAction(ctx, scope, actionID)
	if err != nil || intent.Dataset != dataset || intent.Key != "current" || string(intent.Expected) != "new challenge" {
		t.Fatalf("request lacks its matching current proof intent: %+v, %v", intent, err)
	}

	// A later wake targets this registered work key without reopening the
	// action slot. A wake arriving during a claim survives its finish.
	wake := func() {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pools[1], func(tx pgx.Tx) error { return WakeProofOutcome(ctx, tx, takeover.id, actionID) }); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	active, err := first.Claim(ctx, scope, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wake()
	if err := first.Finish(ctx, active, waitForWake); err != nil {
		t.Fatal(err)
	}
	woken, err := next.Claim(ctx, scope, time.Minute)
	if err != nil || woken.Dataset != dataset {
		t.Fatalf("wake accepted during the claim was lost: %+v, %v", woken, err)
	}
}
