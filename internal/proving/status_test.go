package proving

import (
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestPostgresProofStatusSelectsLatestApplicable(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	requireProofError(t, postgres.Migrate(ctx, pool))
	cfg := evm.Config{ChainID: 314159, FWSS: common.HexToAddress("0x4"),
		Verifier: common.HexToAddress("0x2"), Sender: common.HexToAddress("0x1")}
	saved := NewStore(pool)
	requests := txmanager.NewStore(pool, txmanager.Wakes{Dataset: WakeDataset})
	admissions := clientservice.NewStore(pool, requests, storage.New(pool))
	worker := NewWorker(saved, admissions, nil, requests, nil, cfg, nil, nil)
	client := newProofClientDataset(t, ctx, pool, requests, cfg, 72)
	call := txmanager.Call{ChainID: cfg.ChainID, Sender: cfg.Sender.Hex(), Target: cfg.Verifier.Hex(), GasLimit: 110_000, Data: []byte{2}}

	claimWork := func() Lease {
		t.Helper()
		lease, err := saved.Claim(ctx, cfg.ChainID, time.Minute)
		requireProofError(t, err)
		return lease
	}
	reconcile := func() {
		t.Helper()
		allowed, err := saved.ReconcileOutcome(ctx, claimWork(), requests)
		requireProofError(t, err)
		if allowed {
			t.Fatal("expected an outcome to apply")
		}
	}
	claimRequest := func(id pgtype.UUID) txmanager.Claim {
		t.Helper()
		forceProofRequestDue(t, ctx, pool, id)
		claim, err := requests.ClaimDue(ctx, time.Minute)
		requireProofError(t, err)
		if claim.ID != id.String() {
			t.Fatalf("claimed %s, expected %s", claim.ID, id)
		}
		return claim
	}
	record := func(id pgtype.UUID, receipt txmanager.Receipt) {
		t.Helper()
		requireProofError(t, requests.RecordReceipt(ctx, claimRequest(id), receipt, time.Hour))
	}
	include := func(key string, n uint64) (pgtype.UUID, txmanager.Receipt) {
		t.Helper()
		basis, err := requests.CurrentBasis(ctx, cfg.ChainID)
		requireProofError(t, err)
		incarnation, err := admissions.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
		requireProofError(t, err)
		requireProofError(t, saved.EnqueueAction(ctx, claimWork(), admissions, requests, basis, incarnation, worker.fwss,
			worker.scope, key, []byte(key), true, call))
		claim, err := requests.ClaimDue(ctx, time.Minute)
		requireProofError(t, err)
		var id pgtype.UUID
		requireProofError(t, id.Scan(claim.ID))
		_, err = requests.ReserveNonce(ctx, claim, 1)
		requireProofError(t, err)
		hash := common.BigToHash(uintArg(n)).Hex()
		// Seed the possibly issued transaction without starting the external sender.
		_, err = pool.Exec(ctx, `WITH saved AS (
			INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes, issued)
			VALUES ($1, 1, $2, $3, '\x01', true) RETURNING request_id
		) UPDATE tx_requests SET state = 'signed' WHERE id = (SELECT request_id FROM saved)`, id, cfg.ChainID, hash)
		requireProofError(t, err)
		receipt := txmanager.Receipt{TxHash: hash, BlockHash: hash, BlockNumber: n, Success: true}
		requireProofError(t, requests.RecordReceipt(ctx, claim, receipt, time.Hour))
		return id, receipt
	}
	assertStatus := func(label string, want ...proofStatus) {
		t.Helper()
		got, err := worker.readStatus(ctx)
		requireProofError(t, err)
		if got.Proofs == nil || !slices.Equal(got.Proofs, want) {
			t.Fatalf("%s: proofs = %#v; want %#v", label, got.Proofs, want)
		}
	}

	old, oldReceipt := include("old action", 41)
	reconcile()
	oldProof := proofStatus{DatasetID: "72", TxHash: oldReceipt.TxHash}
	newer, newReceipt := include("new action", 42)
	assertStatus("new receipt is not yet applied", oldProof)
	reconcile()
	assertStatus("latest applied proof", proofStatus{DatasetID: "72", TxHash: newReceipt.TxHash})

	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}))
	record(client.requestID, client.receipt)
	assertStatus("neither proof is validated on the current branch")
	record(old, oldReceipt)
	assertStatus("older proof remains usable when the newest is stale", oldProof)
	reconcile()

	requireProofError(t, requests.ClearReceipt(ctx, claimRequest(newer), time.Hour))
	cancelHash := common.BigToHash(uintArg(43)).Hex()
	_, err := pool.Exec(ctx, `INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes, issued)
		VALUES ($1, 2, $2, $3, '\x02', true)`, newer, cfg.ChainID, cancelHash)
	requireProofError(t, err)
	canceled := txmanager.Receipt{TxHash: cancelHash, BlockHash: cancelHash, BlockNumber: 43, Success: true}
	record(newer, canceled)
	reconcile()
	assertStatus("a successful cancellation is not a proof", oldProof)

	retireCreation := func() {
		t.Helper()
		requireProofError(t, requests.ClearReceipt(ctx, claimRequest(client.requestID), time.Hour))
		record(old, oldReceipt)
		record(newer, canceled)
	}
	applyCreation := func(receipt txmanager.Receipt) {
		t.Helper()
		record(client.requestID, receipt)
		projectProofCreation(t, ctx, pool, requests, client.requestID)
	}
	replacement := client.receipt
	replacement.BlockHash = common.BigToHash(uintArg(101)).Hex()
	retireCreation()
	applyCreation(replacement)
	assertStatus("a reused numeric ID is not the original creation")
	reconcile()
	reconcile()
	replacementAction, replacementProof := include("proof for reused numeric ID", 44)
	reconcile()
	assertStatus("proof for the new creation", proofStatus{DatasetID: "72", TxHash: replacementProof.TxHash})

	retireCreation()
	requireProofError(t, requests.ClearReceipt(ctx, claimRequest(replacementAction), time.Hour))
	applyCreation(client.receipt)
	assertStatus("the original creation is usable under a new inclusion revision", oldProof)
}
