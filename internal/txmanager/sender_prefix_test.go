package txmanager_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/txfixture"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestPostgresNewerAdmissionIssueWaitsForReopenedProofNonce(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	requests := txmanager.NewStore(pools[0])
	proofID, call := enqueueProof(t, ctx, pools[0], requests)
	original := evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
	admissionSigned := evm.Signed{Hash: common.HexToHash("0x02"), Raw: []byte{2}}
	obs, logger := workerTelemetry(t, ctx)
	policy := &proofPolicyFixture{t: t, id: proofID, call: call, valid: true, original: original, nonce: 31}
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
	worker := txmanager.New(txmanager.NewStore(pools[1]), chain, proofConfig(call), obs, logger, policy)
	pass := func(calls ...string) {
		t.Helper()
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	schedule := func(id string, delay time.Duration) {
		t.Helper()
		_, err := pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() + $1::interval
			WHERE id = $2::text::uuid`, delay, id)
		requireError(t, err, nil)
	}
	pass("sender nonce", "sign", "broadcast")
	policy.mined, policy.block = original.Hash, common.HexToHash("0x11")
	schedule(proofID.String(), 0)
	pass()
	schedule(proofID.String(), time.Hour)

	admissions := admissionsForTest(pools[0], requests)
	input := acceptance(scopedUploads(t, ctx, admissions), 91)
	input.Call.Sender, input.Call.Target = call.Sender, call.Target
	admission := must(admissions.Accept(ctx, input))(t)
	chain.sign = func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
		if nonce != 32 {
			t.Fatalf("newer admission nonce = %d, want 32", nonce)
		}
		return admissionSigned
	}
	chain.broadcast = func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, admissionSigned.Raw) {
			t.Fatalf("newer admission sent %x, want %x", raw, admissionSigned.Raw)
		}
		return nil
	}
	chain.receipt = func(_ context.Context, hash common.Hash, _ []byte, _ uint256.Int) *evm.Inclusion {
		if hash != admissionSigned.Hash {
			t.Fatalf("looked up %s, want newer admission %s", hash, admissionSigned.Hash)
		}
		return nil
	}
	pass("sender nonce", "sign", "broadcast")
	schedule(admission.ID, time.Hour)

	schedule(proofID.String(), 0)
	pass("canonical") // Orphan the consumed lower nonce.
	older := txfixture.ClaimIssued(t, ctx, requests, proofConfig(call), proofID.String(), 31, txmanager.SignedTx{Hash: original.Hash.Hex(), Raw: original.Raw})
	if older.Receipt != nil {
		t.Fatalf("orphaned proof lost the original unresolved nonce: %+v", older)
	}
	schedule(admission.ID, 0)
	pass("receipt") // Lookup is safe, but rebroadcast must wait for the lower nonce.

	requireError(t, requests.RecordReceipt(ctx, older, txmanager.Receipt{TxHash: original.Hash.Hex(),
		BlockHash: common.HexToHash("0x22").Hex(), BlockNumber: 101, Success: true}, time.Hour), nil)
	schedule(admission.ID, 0)
	pass("receipt", "broadcast")
}

func TestPostgresReopenedNonceBlocksReservationAndReplacementSigning(t *testing.T) {
	ctx, pools := testdb.Postgres(t, 2)
	requireError(t, postgres.Migrate(ctx, pools[0]), nil)
	installDeployment(t, ctx, pools[0], deployment.FWSS)
	requests := txmanager.NewStore(pools[0])
	lower, call := enqueueProof(t, ctx, pools[0], requests)
	obs, logger := workerTelemetry(t, ctx)

	older := evm.Signed{Hash: common.HexToHash("0x10"), Raw: []byte{10}}
	newer := evm.Signed{Hash: common.HexToHash("0x01"), Raw: []byte{1}}
	cancel := evm.Signed{Hash: common.HexToHash("0x02"), Raw: []byte{2}}
	policy := &proofPolicyFixture{t: t, id: lower, call: call, valid: true, original: older, nonce: 31}
	want := older
	chain := &proofTransportFixture{takeoverChain: &takeoverChain{t: t, nonce: 31}}
	chain.sign = func(nonce uint64, _ []byte, _ uint256.Int, _ uint64) evm.Signed {
		if want.Hash == newer.Hash && nonce != 32 {
			t.Fatalf("takeover signed nonce %d, want reserved nonce 32", nonce)
		}
		return want
	}
	chain.replace = func(raw, _ []byte, _ uint64) evm.Signed {
		if !bytes.Equal(raw, newer.Raw) {
			t.Fatalf("replacement used wrong original: %x", raw)
		}
		return cancel
	}
	chain.broadcast = func(_ context.Context, raw []byte) error {
		if !bytes.Equal(raw, want.Raw) {
			t.Fatalf("sent %x, want %x", raw, want.Raw)
		}
		return nil
	}
	worker := txmanager.New(txmanager.NewStore(pools[1]), chain, proofConfig(call), obs, logger, policy)
	wakeOnly := func(id string) {
		t.Helper()
		_, err := pools[0].Exec(ctx, `UPDATE tx_requests SET due_at = CASE WHEN id = $1::text::uuid
			THEN clock_timestamp() ELSE clock_timestamp() + interval '1 hour' END`, id)
		requireError(t, err, nil)
	}
	pass := func(calls ...string) {
		t.Helper()
		wakeOnly(policy.id.String())
		chain.want = calls
		requireError(t, worker.ReconcileOne(ctx, ctx), nil)
		chain.requireDone()
	}
	claimLower := func() txmanager.Claim {
		t.Helper()
		wakeOnly(lower.String())
		return txfixture.Claim(t, ctx, requests, proofConfig(call), lower.String())
	}
	settle := func(block string) {
		t.Helper()
		requireError(t, requests.RecordReceipt(ctx, claimLower(), txmanager.Receipt{TxHash: older.Hash.Hex(),
			BlockHash: common.HexToHash(block).Hex(), BlockNumber: 100, Success: true}, time.Hour), nil)
	}
	pass("sender nonce", "sign", "broadcast")
	settle("0x11")

	// The first owner reserved, then stopped before signing.
	policy.id, _ = enqueueProof(t, ctx, pools[0], requests)
	policy.original, policy.cancel, policy.nonce = newer, cancel, 32
	reserved := txfixture.Claim(t, ctx, requests, proofConfig(call), policy.id.String())
	if nonce := must(requests.AssignNonce(ctx, reserved, 31))(t); nonce != 32 {
		t.Fatalf("reserved nonce %d, want 32", nonce)
	}
	requireError(t, requests.Retry(ctx, reserved, time.Hour), nil)
	requireError(t, requests.ClearReceipt(ctx, claimLower(), time.Hour), nil)
	want = newer
	pass() // No signing until the lower nonce settles.
	settle("0x22")
	pass("sign", "broadcast")

	// This time the newer proof escaped and expired. Lookup remains safe,
	// but even a same-nonce cancellation must wait to be signed.
	policy.valid = false
	requireError(t, requests.ClearReceipt(ctx, claimLower(), time.Hour), nil)
	pass()
	if len(policy.lookups) != 1 || policy.lookups[0] != newer.Hash {
		t.Fatalf("blocked replacement must still check the original: %v", policy.lookups)
	}
	settle("0x33")
	want = cancel
	pass("replace", "broadcast")
}
