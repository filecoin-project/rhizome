package fulfillmentstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func postgres(t *testing.T) (context.Context, *pgxpool.Pool, *Store, *store.Store) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	admin := must(pgxpool.New(ctx, url))(t)
	t.Cleanup(admin.Close)
	name := pgx.Identifier{"rhizome_fulfillment_test_" + strings.ToLower(rand.Text())}.Sanitize()
	_, err := admin.Exec(ctx, `CREATE SCHEMA `+name)
	checkError(t, err, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := admin.Exec(ctx, `DROP SCHEMA `+name+` CASCADE`)
		if err != nil {
			t.Error(err)
		}
	})
	config := must(pgxpool.ParseConfig(url))(t)
	config.ConnConfig.RuntimeParams["search_path"] = name
	pool := must(pgxpool.NewWithConfig(ctx, config))(t)
	t.Cleanup(pool.Close)
	legacy, workflow := store.New(pool), New(pool)
	checkError(t, legacy.Migrate(ctx), nil)
	checkError(t, workflow.Migrate(ctx), nil)
	return ctx, pool, workflow, legacy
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

func TestPostgresLeaseTakeoverKeepsExactProviderRequest(t *testing.T) {
	ctx, pool, first, _ := postgres(t)
	second := New(pool)
	a := must(first.Acquire(ctx, "devnet", time.Minute))(t)
	_, err := second.Acquire(ctx, a.Scope, time.Minute)
	checkError(t, err, ErrLeaseHeld)

	request := []byte(`{"clientRequestID":"stable-create", "piece":"piece-a"}`)
	key := "backend/a/create"
	must(first.PrepareAction(ctx, a, key, "create", request))(t)
	record := must(first.Save(ctx, a, "backend/a", 0, []byte("creating")))(t)
	// Expire via the database clock without sleeping or depending on scheduling.
	_, err = pool.Exec(ctx, `UPDATE rhizome_fulfillment_leases SET lease_until = clock_timestamp() WHERE scope = $1`, a.Scope)
	checkError(t, err, nil)
	_, err = first.CompleteAction(ctx, a, key, request, []byte("stale result"))
	checkError(t, err, ErrLostLease)
	b := must(second.Acquire(ctx, a.Scope, time.Minute))(t)
	_, err = first.Save(ctx, a, "backend/a", record.Revision, []byte("stale phase"))
	checkError(t, err, ErrLostLease)
	checkError(t, first.Release(ctx, a), ErrLostLease)

	saved := must(second.GetAction(ctx, b.Scope, key))(t)
	if !bytes.Equal(saved.Request, request) || saved.Result != nil {
		t.Fatalf("pending request changed across lease acquisition: %+v", saved)
	}
	changed := []byte(`{"clientRequestID":"stable-create", "piece":"piece-b"}`)
	_, err = second.PrepareAction(ctx, b, key, "create", changed)
	checkError(t, err, ErrConflict)
	_, err = second.CompleteAction(ctx, b, key, changed, []byte("wrong action"))
	checkError(t, err, ErrConflict)
	result := []byte(`{"curioDataSetId":15}`)
	must(second.CompleteAction(ctx, b, key, request, result))(t)
	_, err = second.CompleteAction(ctx, b, key, request, []byte("other outcome"))
	checkError(t, err, ErrConflict)
	if saved := must(second.GetAction(ctx, b.Scope, key))(t); !bytes.Equal(saved.Result, result) {
		t.Fatalf("committed result = %s; want %s", saved.Result, result)
	}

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
	ctx, _, db, admissions := postgres(t)
	lease := must(db.Acquire(ctx, "devnet", time.Minute))(t)
	call := store.Call{
		ChainID: "314159", Sender: word("c", 40), Target: word("d", 40), Value: "0",
		GasLimit: 100_000, Data: []byte{1, 2, 3},
	}
	upload := must(admissions.CreateUpload(ctx, "alice", "upload", "curio", []byte("binding")))(t)
	accept := func(nonce string) store.Claim {
		t.Helper()
		accepted := must(admissions.Accept(ctx, store.Acceptance{
			Client: upload.Client, ClientDatasetID: "54", RoutedDatasetID: "21",
			PreflightBlockHash: word("a", 64), PreflightBlockNumber: 98,
			AddNonce: store.NonceKey{ChainID: call.ChainID, FWSS: word("a", 40), Payer: word("b", 40), Nonce: nonce},
			Binding:  []byte("call " + nonce), Entries: []store.Entry{{UploadID: upload.ID, PieceCID: "piece-a"}}, Call: call,
		}))(t)
		claim := must(admissions.ClaimDue(ctx, time.Hour))(t)
		if claim.ID != accepted.ID {
			t.Fatalf("claimed admission %s; want %s", claim.ID, accepted.ID)
		}
		return claim
	}
	settleAdmission := func(claim store.Claim, hash, block string) {
		t.Helper()
		checkError(t, admissions.SaveSigned(ctx, claim, store.SignedTx{Hash: hash, Raw: []byte("signed admission")}), nil)
		checkError(t, admissions.RecordReceipt(ctx, claim, store.Receipt{BlockHash: block, BlockNumber: 100}, time.Hour), nil)
	}
	first := accept("1")
	if n := must(admissions.ReserveNonce(ctx, first, 10))(t); n != 10 {
		t.Fatalf("first admission nonce = %d; want 10", n)
	}
	key := "dataset/21/prove/12"
	expected := []byte("challenge=12")
	must(db.PrepareProof(ctx, lease, key, call, expected))(t)
	_, err := db.ReserveProofNonce(ctx, lease, key, 10)
	checkError(t, err, ErrSenderBusy)
	settleAdmission(first, word("1", 64), word("2", 64))
	if n := must(db.ReserveProofNonce(ctx, lease, key, 10))(t); n != 11 {
		t.Fatalf("proof nonce = %d; want 11 from shared floor", n)
	}
	pending := must(db.ReservedProof(ctx, lease.Scope, call.ChainID, call.Sender))(t)
	if pending.Key != key || pending.SenderNonce == nil || *pending.SenderNonce != 11 ||
		!bytes.Equal(pending.Expected, expected) || !sameCall(pending.Call, call) {
		t.Fatalf("reservation did not preserve exact proof preparation: %+v", pending)
	}
	differentGas := call
	differentGas.GasLimit++
	_, err = db.PrepareProof(ctx, lease, key, differentGas, expected)
	checkError(t, err, ErrConflict)

	second := accept("2")
	_, err = admissions.ReserveNonce(ctx, second, 10)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("legacy admission worker reserved the proof lane or got nonretryable error: %v", err)
	}
	signed := store.SignedTx{Hash: word("3", 64), Raw: []byte("original tx")}
	cancel := store.SignedTx{Hash: word("4", 64), Raw: []byte("cancel with same nonce")}
	checkError(t, db.SaveProofSigned(ctx, lease, key, signed), nil)
	checkError(t, db.MarkProofBroadcast(ctx, lease, key), nil)
	checkError(t, db.CancelProof(ctx, lease, key), ErrInvalid)
	checkError(t, db.SaveProofCancellation(ctx, lease, key, cancel), nil)
	wrongCancel := cancel
	wrongCancel.Raw = []byte("different tx")
	checkError(t, db.SaveProofCancellation(ctx, lease, key, wrongCancel), ErrConflict)
	cancellationReceipt := ProofReceipt{TxHash: cancel.Hash, BlockHash: word("5", 64), BlockNumber: 111, Success: true, Raw: []byte("receipt")}
	unmatched := cancellationReceipt
	unmatched.TxHash = word("6", 64)
	checkError(t, db.RecordProofReceipt(ctx, lease, key, unmatched), ErrInvalid)
	checkError(t, db.RecordProofReceipt(ctx, lease, key, cancellationReceipt), nil)
	resolved := must(db.GetProof(ctx, lease.Scope, key))(t)
	if resolved.Receipt == nil || resolved.Receipt.TxHash != cancel.Hash || !bytes.Equal(resolved.Receipt.Raw, cancellationReceipt.Raw) ||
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
	if n := must(admissions.ReserveNonce(ctx, second, 10))(t); n != 12 {
		t.Fatalf("next admission nonce = %d; want 12 after proof cancellation", n)
	}
	settleAdmission(second, word("7", 64), word("8", 64))

	newKey := "dataset/21/prove/20"
	must(db.PrepareProof(ctx, lease, newKey, call, []byte("challenge=20")))(t)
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
}

func word(value string, digits int) string { return "0x" + strings.Repeat(value, digits) }
