package txmanager_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestPostgresNewerAdmissionIssueWaitsForReopenedProofNonce(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	requests := newTxStore(pools[0])
	proofID, call := enqueueProof(t, ctx, pools[0], requests)
	original := evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
	admissionSigned := txmanager.SignedTx{Hash: common.HexToHash("0x02").Hex(), Raw: []byte{2}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	obs, _, err := telemetry.New(ctx, logger, false)
	requireError(t, err, nil)
	policy := &proofPolicyFixture{t: t, id: proofID, call: call, valid: true}
	chain := &takeoverChain{t: t, nonce: 31,
		sign: func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
			if nonce != 31 {
				t.Fatalf("proof nonce = %d, want 31", nonce)
			}
			return original
		},
		broadcast: func(_ context.Context, raw []byte) error {
			if !bytes.Equal(raw, original.Raw) {
				t.Fatalf("wrong original proof bytes: %x", raw)
			}
			return nil
		},
		canonical: func(_ uint64, hash common.Hash) bool {
			if hash != policy.block {
				t.Fatalf("checking wrong proof receipt block: %s", hash)
			}
			return false
		},
	}
	worker := txmanager.New(newTxStore(pools[1]), chain, proofConfig(call), obs, logger, policy)
	pass := func(calls ...string) {
		t.Helper()
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	dueProof := func() {
		t.Helper()
		_, err := pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1`, proofID)
		requireError(t, err, nil)
	}
	pass("sender nonce", "sign", "broadcast")
	policy.mined, policy.block = original.Hash, common.HexToHash("0x11")
	dueProof()
	pass()

	admissions := clientservice.NewStore(pools[0], requests, storage.New(pools[0]))
	input := acceptance(scopedUploads(t, ctx, admissions), 91)
	input.Call.Sender, input.Call.Target = call.Sender, call.Target
	admission := must(admissions.Accept(ctx, input))(t)
	newer := must(requests.ClaimDue(ctx, time.Hour))(t)
	if n := must(requests.ReserveNonce(ctx, newer, 31))(t); newer.ID != admission.ID || n != 32 {
		t.Fatalf("newer admission reserved an unexpected nonce: %s %d", newer.ID, n)
	}
	requireError(t, requests.SaveSigned(ctx, newer, admissionSigned), nil)

	dueProof()
	pass("canonical") // Orphan the consumed lower nonce.
	older := must(requests.ClaimDue(ctx, time.Hour))(t)
	if older.ID != proofID.String() || older.SenderNonce == nil || *older.SenderNonce != 31 || older.Receipt != nil {
		t.Fatalf("orphaned proof lost the original unresolved nonce: %+v", older)
	}
	requireError(t, requests.Retry(ctx, newer, 0), nil)
	pass() // Older recovery is in progress. The assigned newer nonce may not issue.

	requireError(t, requests.RecordReceipt(ctx, older, txmanager.Receipt{TxHash: original.Hash.Hex(),
		BlockHash: common.HexToHash("0x22").Hex(), BlockNumber: 101, Success: true}, time.Hour), nil)
	_, err = pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE caller_operation_id = $1::text::uuid`, admission.ID)
	requireError(t, err, nil)
	chain.broadcast = func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, admissionSigned.Raw) {
			t.Fatalf("recovering lower nonce replaced the newer durable attempt: %x", raw)
		}
		return nil
	}
	pass("broadcast")
}
