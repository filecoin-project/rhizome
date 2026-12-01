package fulfillmentstore

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/testdb"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5/pgxpool"
)

func postgres(t *testing.T) (context.Context, *pgxpool.Pool, *Store) {
	t.Helper()
	ctx, pools := testdb.Postgres(t, 1)
	pool := pools[0]
	checkError(t, db.Migrate(ctx, pool), nil)
	return ctx, pool, New(pool)
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		checkError(t, err, nil)
		return v
	}
}

func checkError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v; want %v", got, want)
	}
}

func TestPostgresLeaseTakeoverFencesStaleOwner(t *testing.T) {
	ctx, pool, first := postgres(t)
	second := New(pool)
	a := must(first.Acquire(ctx, "devnet", time.Minute))(t)
	_, err := second.Acquire(ctx, a.Scope, time.Minute)
	checkError(t, err, ErrLeaseHeld)

	record := must(first.Save(ctx, a, "backend/a", 0, []byte("creating")))(t)
	// Expire via the database clock without sleeping or depending on scheduling.
	_, err = pool.Exec(ctx, `UPDATE fulfillment_leases SET lease_until = clock_timestamp() WHERE scope = $1`, a.Scope)
	checkError(t, err, nil)
	_, err = first.Save(ctx, a, "backend/a", record.Revision, []byte("expired phase"))
	checkError(t, err, ErrLostLease)
	b := must(second.Acquire(ctx, a.Scope, time.Minute))(t)
	_, err = first.Save(ctx, a, "backend/a", record.Revision, []byte("stale phase"))
	checkError(t, err, ErrLostLease)
	checkError(t, first.Release(ctx, a), ErrLostLease)

	must(second.Save(ctx, b, "backend/a", record.Revision, []byte("created")))(t)
	_, err = second.Save(ctx, b, "backend/a", record.Revision, []byte("lost update"))
	checkError(t, err, ErrConflict)
	for _, key := range []string{"literal!%_b", "literal!%_a", "literal!%Xa", "literal!AB"} {
		must(second.Save(ctx, b, key, 0, []byte(key)))(t)
	}
	listed := must(second.List(ctx, b.Scope, "literal!%_", 2))(t)
	if len(listed) != 2 || listed[0].Key != "literal!%_a" || listed[1].Key != "literal!%_b" {
		t.Fatalf("literal prefix returned unexpected records: %+v", listed)
	}
	cursor := must(second.NextRecord(ctx, b.Scope, "literal!%_", ""))(t)
	if cursor.Key != "literal!%_a" {
		t.Fatalf("record sweep started at %q; want literal!%%_a", cursor.Key)
	}
	cursor = must(second.NextRecord(ctx, b.Scope, "literal!%_", cursor.Key))(t)
	if cursor.Key != "literal!%_b" {
		t.Fatalf("record sweep advanced to %q; want literal!%%_b", cursor.Key)
	}
	_, err = second.NextRecord(ctx, b.Scope, "literal!%_", cursor.Key)
	checkError(t, err, ErrNotFound)
}

func TestPostgresProofAndAdmissionsShareNonceLaneAcrossReorg(t *testing.T) {
	ctx, pool, db := postgres(t)
	admissions := store.New(pool, storage.New(pool))
	work := txmanager.NewStore(pool)
	lease := must(db.Acquire(ctx, "devnet", time.Minute))(t)
	call := store.Call{
		ChainID: "314159", Sender: word("c", 40), Target: word("d", 40), Value: "0",
		GasLimit: math.MaxUint64, Data: []byte{1, 2, 3},
	}
	deployment := store.Deployment{ChainID: call.ChainID, FWSS: word("a", 40)}
	route := store.ProviderRoute{
		ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public", CreationURL: "http://curio/tus",
	}
	const cid = "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy"
	now := time.Now()
	size := uint64(128)
	upload := must(admissions.CreateDeploymentUpload(ctx, deployment, "alice", "curio", route,
		store.UploadConstraints{PieceCID: cid, Size: &size, MaxSize: 1024, CreationDeadline: now.Add(time.Hour)}))(t)
	source := store.Entry{UploadID: upload.ID, PieceCID: cid, ObservedAt: now, RetainedUntil: now.Add(time.Hour), WitnessReady: true}
	accept := func(nonce string) txmanager.Claim {
		t.Helper()
		accepted := must(admissions.Accept(ctx, store.Acceptance{
			Client: upload.Client, ClientDatasetID: "54", DatasetID: "21",
			PreflightBlockHash: word("a", 64), PreflightBlockNumber: 98,
			AddNonce: store.NonceKey{ChainID: deployment.ChainID, FWSS: deployment.FWSS, Payer: word("b", 40), Nonce: nonce},
			Binding:  []byte("call " + nonce), Entries: []store.Entry{source}, Call: call,
		}))(t)
		claim := must(work.ClaimDue(ctx, time.Hour))(t)
		if claim.ID != accepted.ID {
			t.Fatalf("claimed admission %s; want %s", claim.ID, accepted.ID)
		}
		return claim
	}
	settleAdmission := func(claim txmanager.Claim, hash, block string) {
		t.Helper()
		checkError(t, work.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: hash, Raw: []byte("signed admission")}), nil)
		checkError(t, work.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: block, BlockNumber: 100}, time.Hour), nil)
	}
	first := accept("1")
	if n := must(work.ReserveNonce(ctx, first, 10))(t); n != 10 {
		t.Fatalf("first admission nonce = %d; want 10", n)
	}
	key := "dataset/21/prove/12"
	expected := []byte("challenge=12")
	must(db.PrepareProof(ctx, lease, key, call, expected))(t)
	_, err := db.ReserveProofNonce(ctx, lease, key, 10)
	checkError(t, err, ErrSenderBusy)
	settleAdmission(first, word("1", 64), word("2", 64))
	_, err = db.ReserveProofNonce(ctx, lease, key, math.MaxUint64)
	checkError(t, err, ErrInvalid)
	if n := must(db.ReserveProofNonce(ctx, lease, key, 10))(t); n != 11 {
		t.Fatalf("proof nonce = %d; want 11 from shared floor", n)
	}
	pending := must(db.ReservedProof(ctx, lease.Scope, call.ChainID, call.Sender))(t)
	if pending.Key != key || pending.SenderNonce == nil || *pending.SenderNonce != 11 ||
		!bytes.Equal(pending.Expected, expected) || !sameCall(pending.Call, call) {
		t.Fatalf("reservation did not preserve exact proof preparation: %+v", pending)
	}
	differentGas := call
	differentGas.GasLimit--
	_, err = db.PrepareProof(ctx, lease, key, differentGas, expected)
	checkError(t, err, ErrConflict)

	second := accept("2")
	_, err = work.ReserveNonce(ctx, second, 10)
	checkError(t, err, senderlane.ErrBusy)

	// A replacement coordinator inherits the proof reservation. A stale
	// coordinator must not be able to cancel it and unblock the admission.
	_, err = pool.Exec(ctx, `UPDATE fulfillment_leases SET lease_until = clock_timestamp() WHERE scope = $1`, lease.Scope)
	checkError(t, err, nil)
	takeover := must(db.Acquire(ctx, lease.Scope, time.Minute))(t)
	checkError(t, db.CancelProof(ctx, lease, key), ErrLostLease)
	lease = takeover
	if n := must(db.ReserveProofNonce(ctx, lease, key, 20))(t); n != 11 {
		t.Fatalf("proof takeover assigned nonce %d; want retained 11", n)
	}
	_, err = work.ReserveNonce(ctx, second, 10)
	checkError(t, err, senderlane.ErrBusy)

	// Re-including a historical admission may not release the active proof.
	_, err = pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE caller_operation_id = $1::text::uuid`, first.ID)
	checkError(t, err, nil)
	recheck := must(work.ClaimDue(ctx, time.Hour))(t)
	if recheck.ID != first.ID {
		t.Fatalf("claimed admission %s for recheck; want %s", recheck.ID, first.ID)
	}
	checkError(t, work.ClearReceipt(ctx, recheck, 0), nil)
	replay := must(work.ClaimDue(ctx, time.Hour))(t)
	if n := must(work.ReserveNonce(ctx, replay, 11))(t); replay.ID != first.ID || n != 10 {
		t.Fatalf("replayed admission %s with nonce %d; want %s at nonce 10", replay.ID, n, first.ID)
	}
	checkError(t, work.RecordReceipt(ctx, replay, txmanager.Receipt{
		BlockHash: word("a", 64), BlockNumber: 101,
	}, time.Hour), nil)
	_, err = work.ReserveNonce(ctx, second, 10)
	checkError(t, err, senderlane.ErrBusy)
	signed := txmanager.SignedTx{Hash: word("3", 64), Raw: []byte("original tx")}
	cancel := txmanager.SignedTx{Hash: word("4", 64), Raw: []byte("cancel with same nonce")}
	checkError(t, db.SaveProofSigned(ctx, lease, key, signed), nil)
	checkError(t, db.MarkProofBroadcast(ctx, lease, key), nil)
	checkError(t, db.CancelProof(ctx, lease, key), ErrInvalid)
	checkError(t, db.SaveProofCancellation(ctx, lease, key, cancel), nil)
	wrongCancel := cancel
	wrongCancel.Raw = []byte("different tx")
	checkError(t, db.SaveProofCancellation(ctx, lease, key, wrongCancel), ErrConflict)
	cancellationReceipt := ProofReceipt{TxHash: cancel.Hash, BlockHash: word("5", 64), BlockNumber: math.MaxUint64, Success: true, Raw: []byte("receipt")}
	unmatched := cancellationReceipt
	unmatched.TxHash = word("6", 64)
	checkError(t, db.RecordProofReceipt(ctx, lease, key, unmatched), ErrInvalid)
	checkError(t, db.RecordProofReceipt(ctx, lease, key, cancellationReceipt), nil)
	wrongNumber := cancellationReceipt
	wrongNumber.BlockNumber--
	checkError(t, db.RecordProofReceipt(ctx, lease, key, wrongNumber), ErrConflict)
	resolved := must(db.GetProof(ctx, lease.Scope, key))(t)
	if resolved.Receipt == nil || resolved.Receipt.TxHash != cancel.Hash || resolved.Receipt.BlockNumber != cancellationReceipt.BlockNumber ||
		!bytes.Equal(resolved.Receipt.Raw, cancellationReceipt.Raw) ||
		resolved.Signed == nil || !bytes.Equal(resolved.Signed.Raw, signed.Raw) ||
		resolved.Cancellation == nil || !bytes.Equal(resolved.Cancellation.Raw, cancel.Raw) {
		t.Fatalf("retained attempts or receipt changed after cancellation: %+v", resolved)
	}
	swept := must(db.NextResolvedProof(ctx, lease.Scope, ""))(t)
	if swept.Key != key || swept.Receipt == nil || swept.Receipt.TxHash != cancel.Hash {
		t.Fatalf("reorg sweep missed a resolved cancellation: %+v", swept)
	}
	_, err = db.NextResolvedProof(ctx, lease.Scope, swept.Key)
	checkError(t, err, ErrNotFound)
	// Receipt reconciliation after the fork needs a fresh branch observation.
	checkError(t, work.Retry(ctx, second, 0), nil)
	second = must(work.ClaimDue(ctx, time.Hour))(t)
	if n := must(work.ReserveNonce(ctx, second, 10))(t); n != 12 {
		t.Fatalf("next admission nonce = %d; want 12 after proof cancellation", n)
	}
	_, err = db.ReservedProof(ctx, lease.Scope, call.ChainID, call.Sender)
	checkError(t, err, ErrNotFound)
	checkError(t, db.ClearProofReceipt(ctx, lease, key, cancellationReceipt.BlockHash), nil)
	checkError(t, db.RecordProofReceipt(ctx, lease, key, cancellationReceipt), nil)
	newKey := "dataset/21/prove/20"
	must(db.PrepareProof(ctx, lease, newKey, call, []byte("challenge=20")))(t)
	_, err = db.ReserveProofNonce(ctx, lease, newKey, 10)
	checkError(t, err, ErrSenderBusy)
	settleAdmission(second, word("7", 64), word("8", 64))

	if n := must(db.ReserveProofNonce(ctx, lease, newKey, 10))(t); n != 13 {
		t.Fatalf("new proof nonce = %d; want 13", n)
	}
	checkError(t, db.ClearProofReceipt(ctx, lease, key, cancellationReceipt.BlockHash), nil)
	orphaned := must(db.EarliestUnresolvedProof(ctx, lease.Scope, call.ChainID, call.Sender))(t)
	if orphaned.Key != key || orphaned.Signed == nil || orphaned.Receipt != nil {
		t.Fatalf("reorg sweep did not prioritize the escaped lower nonce: %+v", orphaned)
	}
	if n := must(db.ReserveProofNonce(ctx, lease, key, 13))(t); n != 11 {
		t.Fatalf("orphaned proof nonce = %d; want its original 11", n)
	}
	originalReceipt := ProofReceipt{TxHash: signed.Hash, BlockHash: word("9", 64), BlockNumber: 111, Success: true}
	checkError(t, db.RecordProofReceipt(ctx, lease, key, originalReceipt), nil)
	if proof := must(db.ReservedProof(ctx, lease.Scope, call.ChainID, call.Sender))(t); proof.Key != newKey {
		t.Fatalf("re-included older proof cleared newer reservation: %+v", proof)
	}
	if proof := must(db.EarliestUnresolvedProof(ctx, lease.Scope, call.ChainID, call.Sender))(t); proof.Key != newKey {
		t.Fatalf("unresolved lookup missed unsigned reservation: %+v", proof)
	}
	checkError(t, db.CancelProof(ctx, lease, newKey), nil)
	finalKey := "dataset/21/prove/21"
	must(db.PrepareProof(ctx, lease, finalKey, call, []byte("challenge=21")))(t)
	if n := must(db.ReserveProofNonce(ctx, lease, finalKey, 10))(t); n != 13 {
		t.Fatalf("reused nonce = %d; want 13 after unescaped action was dropped", n)
	}
	checkError(t, db.CancelProof(ctx, lease, finalKey), nil)
	boundaryKey := "dataset/21/prove/22"
	must(db.PrepareProof(ctx, lease, boundaryKey, call, expected))(t)
	const lastNonce = math.MaxUint64 - 1
	if n := must(db.ReserveProofNonce(ctx, lease, boundaryKey, lastNonce))(t); n != lastNonce {
		t.Fatalf("boundary proof nonce = %d; want %d", n, uint64(lastNonce))
	}
	if n := must(db.ReserveProofNonce(ctx, lease, boundaryKey, 0))(t); n != lastNonce {
		t.Fatalf("retained boundary proof nonce = %d; want %d", n, uint64(lastNonce))
	}
	if proof := must(db.GetProof(ctx, lease.Scope, boundaryKey))(t); proof.SenderNonce == nil || *proof.SenderNonce != lastNonce {
		t.Fatalf("boundary proof nonce did not round-trip: %+v", proof)
	}
}

func word(value string, digits int) string { return "0x" + strings.Repeat(value, digits) }
