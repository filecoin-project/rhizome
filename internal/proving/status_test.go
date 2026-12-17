package proving

import (
	"errors"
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
	enqueue := func(lease Lease, preconditions string) error {
		t.Helper()
		basis, err := requests.CurrentBasis(ctx, cfg.ChainID)
		requireProofError(t, err)
		incarnation, err := admissions.CurrentDataset(ctx, cfg.ChainID, client.datasetID)
		requireProofError(t, err)
		return saved.EnqueueAction(ctx, lease, admissions, requests, basis, incarnation, worker.fwss,
			[]byte(preconditions), true, call)
	}
	include := func(preconditions string, n uint64) (pgtype.UUID, txmanager.Receipt) {
		t.Helper()
		requireProofError(t, enqueue(claimWork(), preconditions))
		claim, receipt := issueProofFixture(t, ctx, pool, requests, cfg, n)
		var id pgtype.UUID
		requireProofError(t, id.Scan(claim.ID))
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
	oldProof := proofStatus{DatasetID: "72", TxHash: oldReceipt.TxHash}
	newer, newReceipt := include("new action", 42)
	assertStatus("latest applicable proof is visible before a dataset worker runs",
		proofStatus{DatasetID: "72", TxHash: newReceipt.TxHash})
	otherCfg := cfg
	otherCfg.ChainID++
	otherWorker := NewWorker(saved, admissions, nil, requests, nil, otherCfg, nil, nil)
	otherStatus, err := otherWorker.readStatus(ctx)
	requireProofError(t, err)
	if len(otherStatus.Proofs) != 0 {
		t.Fatalf("status on chain %d includes proofs from chain %d: %+v", otherCfg.ChainID, cfg.ChainID, otherStatus.Proofs)
	}

	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}))
	record(client.requestID, client.receipt)
	assertStatus("neither proof is validated on the current branch")
	record(old, oldReceipt)
	assertStatus("older proof remains usable when the newest is stale", oldProof)

	requireProofError(t, requests.ClearReceipt(ctx, claimRequest(newer), 0))
	cancelHash := common.BigToHash(uintArg(43))
	chain := &proofIssueChain{cancel: true, signed: evm.Signed{Hash: cancelHash, Raw: cancelHash[:]}}
	chain.issue(t, ctx, requests, cfg)
	canceled := txmanager.Receipt{TxHash: cancelHash.Hex(), BlockHash: cancelHash.Hex(), BlockNumber: 43, Success: true}
	record(newer, canceled)
	assertStatus("a successful cancellation is not a proof", oldProof)

	retireCreation := func() {
		t.Helper()
		requireProofError(t, requests.ClearReceipt(ctx, claimRequest(client.requestID), time.Hour))
		record(old, oldReceipt)
		record(newer, canceled)
	}
	replacement := client.receipt
	replacement.BlockHash = common.BigToHash(uintArg(101)).Hex()
	retireCreation()
	record(client.requestID, replacement)
	assertStatus("a reused numeric ID is not the original creation")
	replacementAction, replacementProof := include("proof for reused numeric ID", 44)
	assertStatus("proof for the new creation", proofStatus{DatasetID: "72", TxHash: replacementProof.TxHash})

	retireCreation()
	requireProofError(t, requests.ClearReceipt(ctx, claimRequest(replacementAction), time.Hour))
	record(client.requestID, client.receipt)
	assertStatus("proof for the restored exact creation is usable again", oldProof)

	// Seed accepted finality; Tx worker tests cover acquiring it from the chain.
	_, err = pool.Exec(ctx, `UPDATE tx_requests SET receipt_finalized = true, due_at = NULL WHERE id = $1`, old)
	requireProofError(t, err)
	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}))
	record(client.requestID, client.receipt)
	assertStatus("finalized proof remains applicable across a branch change", oldProof)

	assertBlocked := func(lease Lease, outcome string) {
		t.Helper()
		if err := enqueue(lease, "next proof"); !errors.Is(err, ErrDatasetChanged) {
			t.Fatalf("stale %s did not block enqueue: %v", outcome, err)
		}
	}
	// Claim the stale cancellation first: the executor prioritizes stale
	// receipts over the pending replacement action.
	cancelClaim := claimRequest(newer)
	reverted := replacementProof
	reverted.BlockNumber = 45
	reverted.BlockHash = common.BigToHash(uintArg(45)).Hex()
	reverted.Success = false
	record(replacementAction, reverted)
	lease := claimWork()
	assertBlocked(lease, "cancellation")
	requireProofError(t, requests.RecordReceipt(ctx, cancelClaim, canceled, time.Hour))
	requireProofError(t, enqueue(lease, "obsolete before issue"))
	(&proofIssueChain{cancel: true}).reconcile(t, ctx, requests, cfg)

	// Revalidate everything except the revert. Once it applies again,
	// neither the stopped request nor either applicable failure may block.
	requireProofError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return chainevidence.AdvanceBasis(ctx, tx, cfg.ChainID)
	}))
	record(client.requestID, client.receipt)
	record(newer, canceled)
	lease = claimWork()
	assertBlocked(lease, "revert")
	record(replacementAction, reverted)
	requireProofError(t, enqueue(lease, "next proof"))
}
