package store

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/testdb"
)

func postgres(t *testing.T) (context.Context, *Store, *Store) {
	t.Helper()
	ctx, pools := testdb.Postgres(t, 2)
	s1, s2 := New(pools[0]), New(pools[1])
	if err := db.Migrate(ctx, pools[0]); err != nil {
		t.Fatal(err)
	}
	return ctx, s1, s2
}

func must[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func requireError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v; want %v", got, want)
	}
}

var testUploadRoute = ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public"}

func TestPostgresUploadIdempotency(t *testing.T) {
	ctx, one, two := postgres(t)
	size := uint64(128)
	constraints := UploadConstraints{Size: &size}
	start := make(chan struct{})
	type result struct {
		upload Upload
		err    error
	}
	results := make(chan result, 2)
	for store, route := range map[*Store]ProviderRoute{one: testUploadRoute, two: {ServiceURL: "http://other/pdp", RetrievalURL: "http://other/public"}} {
		go func() {
			<-start
			u, err := store.CreateUpload(ctx, "alice", "key", "provider-A", route, constraints)
			results <- result{u, err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.upload.ID != b.upload.ID || a.upload.Route != b.upload.Route {
		t.Fatalf("uploads do not replay one retained route: %+v, %+v", a, b)
	}
	otherSize := uint64(129)
	_, err := two.CreateUpload(ctx, "alice", "key", "provider-A", testUploadRoute, UploadConstraints{Size: &otherSize})
	requireError(t, err, ErrConflict)
	_, err = two.GetUpload(ctx, "bob", a.upload.ID)
	requireError(t, err, ErrNotFound)
	bob := must(two.CreateUpload(ctx, "bob", "key", "provider-C", testUploadRoute, constraints))(t)
	if bob.ID == a.upload.ID || bob.ProviderID != "provider-C" {
		t.Fatalf("client-scoped key returned another client's route: %+v", bob)
	}
	u := must(one.CreateUpload(ctx, "alice", "", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	v := must(one.CreateUpload(ctx, "alice", "", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	if u.ID == v.ID {
		t.Fatal("independent requests without an idempotency key reused an upload ID")
	}
}

func acceptance(upload Upload, nonce string) Acceptance {
	return Acceptance{
		Client:               upload.Client,
		ClientDatasetID:      "54",
		RoutedDatasetID:      "21",
		PreflightBlockHash:   "0x" + strings.Repeat("c", 64),
		PreflightBlockNumber: 98,
		AddNonce: NonceKey{
			ChainID: "314159",
			FWSS:    "0x" + strings.Repeat("a", 40),
			Payer:   "0x" + strings.Repeat("b", 40),
			Nonce:   nonce,
		},
		Binding: []byte("authorized meaning for nonce " + nonce),
		Entries: []Entry{{UploadID: upload.ID, PieceCID: "piece-a"}, {UploadID: upload.ID, PieceCID: "piece-b"}, {UploadID: upload.ID, PieceCID: "piece-a"}},
		Call: Call{
			ChainID:  "314159",
			Sender:   "0x" + strings.Repeat("c", 40),
			Target:   "0x" + strings.Repeat("d", 40),
			Value:    "0",
			GasLimit: 100_000,
			Data:     []byte{1, 2, 3, 4},
		},
	}
}

func withCreate(a Acceptance, nonce string) Acceptance {
	key := a.AddNonce
	key.Nonce = nonce
	a.CreateNonce = &key
	a.ClientDatasetID = nonce
	a.RoutedDatasetID = ""
	return a
}

func TestPostgresAcceptanceClaimsAreAtomic(t *testing.T) {
	ctx, one, two := postgres(t)
	upload := must(one.CreateUpload(ctx, "alice", "", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	a := withCreate(acceptance(upload, "11"), "10")
	b := withCreate(acceptance(upload, "10"), "11")
	start := make(chan struct{})
	type result struct {
		admission Admission
		err       error
	}
	results := make(chan result, 2)
	for store, input := range map[*Store]Acceptance{one: a, two: b} {
		go func() {
			<-start
			accepted, err := store.Accept(ctx, input)
			results <- result{accepted, err}
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	requireError(t, winner.err, nil)
	requireError(t, loser.err, ErrConflict)
	accepted := winner.admission
	created := must(two.FindByNonce(ctx, *accepted.CreateNonce))(t)
	added := must(two.FindByNonce(ctx, accepted.AddNonce))(t)
	if created.ID != accepted.ID || added.ID != accepted.ID {
		t.Fatalf("add and create claims have different owners: %q and %q", added.ID, created.ID)
	}

	// Equivalent authorization transport must never replace the first exact call
	// or reuse one entry for the repeated PieceCID.
	alternative := must(two.CreateUpload(ctx, "alice", "", "provider-B", testUploadRoute, UploadConstraints{}))(t)
	retry := accepted.Acceptance
	retry.Call.Data = []byte{9, 8, 7, 6}
	retry.Call.GasLimit++
	retry.PreflightBlockNumber++
	retry.PreflightBlockHash = "0x" + strings.Repeat("d", 64)
	retry.Entries = append([]Entry(nil), retry.Entries...)
	for i := range retry.Entries {
		retry.Entries[i].UploadID = alternative.ID
	}
	replayed := must(two.Accept(ctx, retry))(t)
	if replayed.ID != accepted.ID || !bytes.Equal(replayed.Call.Data, a.Call.Data) ||
		replayed.Call.GasLimit != a.Call.GasLimit || replayed.PreflightBlockHash != a.PreflightBlockHash ||
		replayed.PreflightBlockNumber != a.PreflightBlockNumber || !reflect.DeepEqual(replayed.Entries, a.Entries) {
		t.Fatalf("replay changed the accepted call, view, or ordered entries: %+v", replayed)
	}
	retry.Entries[0], retry.Entries[1] = retry.Entries[1], retry.Entries[0]
	_, err := two.LookupAcceptance(ctx, retry)
	requireError(t, err, ErrConflict)

	// The loser of a later create nonce collision must not consume its free add nonce.
	collision := withCreate(acceptance(upload, "9"), accepted.CreateNonce.Nonce)
	_, err = two.Accept(ctx, collision)
	requireError(t, err, ErrConflict)
	_, err = two.FindByNonce(ctx, collision.AddNonce)
	requireError(t, err, ErrNotFound)

	bob := must(two.CreateUpload(ctx, "bob", "", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	wrongSource := withCreate(acceptance(upload, "13"), "14")
	wrongSource.Entries[1].UploadID = bob.ID
	_, err = one.Accept(ctx, wrongSource)
	requireError(t, err, ErrNotFound)
	wrongSource.Entries[1].UploadID = upload.ID
	must(two.Accept(ctx, wrongSource))(t)
}

func TestPostgresSignedTakeoverAndReceiptReorg(t *testing.T) {
	ctx, one, two := postgres(t)
	upload := must(one.CreateUpload(ctx, "alice", "", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	input := acceptance(upload, "81")
	input.Call.GasLimit = math.MaxUint64
	input.PreflightBlockNumber = math.MaxUint64 - 1
	a := must(one.Accept(ctx, input))(t)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != "" {
		t.Fatalf("unpublished admission returned hash %q", hash)
	}
	first := must(one.ClaimDue(ctx, time.Minute))(t)
	_, err := one.ReserveNonce(ctx, first, math.MaxUint64)
	requireError(t, err, ErrInvalid)
	const chainNonce = uint64(math.MaxUint64 - 4)
	nonce := must(one.ReserveNonce(ctx, first, chainNonce))(t)
	if first.ID != a.ID || nonce != chainNonce {
		t.Fatalf("unexpected first reservation: claim %q nonce %d", first.ID, nonce)
	}
	if first.Call.GasLimit != input.Call.GasLimit || first.PreflightBlockNumber != input.PreflightBlockNumber {
		t.Fatalf("claim lost gas limit or preflight block number: %+v", first.Acceptance)
	}
	signed := SignedTx{Hash: "0x" + strings.Repeat("e", 64), Raw: []byte{0xfa, 0xce}}
	requireError(t, one.SaveSigned(ctx, first, signed), nil)
	if hash := must(two.FirstHash(ctx, a.ID))(t); hash != signed.Hash {
		t.Fatalf("retained first hash = %q, want %q", hash, signed.Hash)
	}
	status := must(two.StatusByHash(ctx, strings.ToUpper(signed.Hash)))(t)
	if status.Hash != signed.Hash || status.Client != a.Client || status.Create ||
		status.RoutedDatasetID != a.RoutedDatasetID || status.PieceCount != len(a.Entries) || status.Success != nil {
		t.Fatalf("unexpected pending append status: %+v", status)
	}
	byHash := must(two.GetAdmission(ctx, a.ID))(t)
	if byHash.State != StateSigned || !reflect.DeepEqual(byHash.Signed, &signed) {
		t.Fatalf("signed response alias not recoverable before broadcast: %+v", byHash)
	}
	_, err = one.pool.Exec(ctx, `UPDATE admissions SET lease_until = clock_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	requireError(t, one.MarkSubmitted(ctx, first, 0), ErrLostClaim)
	takeover := must(two.ClaimDue(ctx, time.Minute))(t)
	if takeover.ID != a.ID || takeover.Generation <= first.Generation || !reflect.DeepEqual(takeover.Signed, &signed) ||
		takeover.SenderNonce == nil || *takeover.SenderNonce != nonce {
		t.Fatalf("takeover lost durable assignment or bytes: %+v", takeover)
	}
	requireError(t, one.SaveSigned(ctx, first, signed), ErrLostClaim)
	requireError(t, two.SaveSigned(ctx, takeover, SignedTx{Hash: signed.Hash, Raw: []byte{0xff}}), ErrConflict)

	b := must(one.Accept(ctx, acceptance(upload, "82")))(t)
	second := must(one.ClaimDue(ctx, time.Minute))(t)
	if second.ID != b.ID {
		t.Fatalf("claim = %q, want independent work %q", second.ID, b.ID)
	}
	_, err = one.ReserveNonce(ctx, second, chainNonce+1)
	requireError(t, err, ErrSenderBusy)
	requireError(t, one.Retry(ctx, second, 0), nil)

	receipt := Receipt{BlockHash: "0x" + strings.Repeat("1", 64), BlockNumber: math.MaxUint64 - 1, Success: true,
		DatasetID: "21", PieceIDs: []string{"500", "501", "502"}, Raw: []byte("attributed receipt")}
	wrongRoute := receipt
	wrongRoute.DatasetID = "22"
	requireError(t, two.RecordReceipt(ctx, takeover, wrongRoute, time.Hour), ErrInvalid)
	requireError(t, two.RecordReceipt(ctx, takeover, receipt, time.Hour), nil)
	status = must(one.StatusByHash(ctx, signed.Hash))(t)
	if status.Success == nil || !*status.Success || status.DatasetID != receipt.DatasetID ||
		!reflect.DeepEqual(status.PieceIDs, receipt.PieceIDs) {
		t.Fatalf("status lost the current receipt's dataset or ordered piece IDs: %+v", status)
	}
	confirmed := must(one.GetAdmission(ctx, a.ID))(t)
	if confirmed.State != StateConfirmed || !reflect.DeepEqual(confirmed.Receipt, &receipt) {
		t.Fatalf("status lost the receipt or ordered piece IDs: %+v", confirmed)
	}
	second = must(one.ClaimDue(ctx, time.Minute))(t)
	if next := must(one.ReserveNonce(ctx, second, chainNonce))(t); second.ID != b.ID || next != chainNonce+1 {
		t.Fatalf("stale chain read reused an earlier nonce: claim %q nonce %d", second.ID, next)
	}

	_, err = one.pool.Exec(ctx, `UPDATE admissions SET due_at = clock_timestamp() - interval '1 second' WHERE id = $1::text::uuid`, a.ID)
	requireError(t, err, nil)
	if age := must(two.OldestDue(ctx))(t); age != 0 {
		t.Fatalf("oldest unresolved work includes settled receipt rechecks: age = %s", age)
	}
	old := must(two.ClaimDue(ctx, time.Minute))(t)
	conflicting := receipt
	conflicting.PieceIDs = []string{"501", "502", "503"}
	requireError(t, two.RecordReceipt(ctx, old, conflicting, time.Hour), ErrConflict)
	requireError(t, two.ClearReceipt(ctx, old, 0), nil)
	status = must(one.StatusByHash(ctx, signed.Hash))(t)
	if status.Success != nil || status.DatasetID != "" || len(status.PieceIDs) != 0 {
		t.Fatalf("status still includes the orphaned receipt: %+v", status)
	}
	old = must(two.ClaimDue(ctx, time.Minute))(t)
	if old.ID != a.ID || old.Receipt != nil || old.State != StateSubmitted || !reflect.DeepEqual(old.Signed, &signed) {
		t.Fatalf("orphaned outcome lost original replay identity: %+v", old)
	}
	if replayNonce := must(two.ReserveNonce(ctx, old, chainNonce+1))(t); replayNonce != nonce {
		t.Fatalf("orphaned transaction was assigned nonce %d, want original %d", replayNonce, nonce)
	}
	reincluded := receipt
	reincluded.BlockHash = "0x" + strings.Repeat("2", 64)
	reincluded.BlockNumber++
	requireError(t, two.RecordReceipt(ctx, old, reincluded, time.Hour), nil)
	c := must(two.Accept(ctx, acceptance(upload, "83")))(t)
	third := must(two.ClaimDue(ctx, time.Minute))(t)
	if third.ID != c.ID {
		t.Fatalf("claim = %q, want third admission %q", third.ID, c.ID)
	}
	_, err = two.ReserveNonce(ctx, third, chainNonce+2)
	requireError(t, err, ErrSenderBusy)

	signedB := SignedTx{Hash: "0x" + strings.Repeat("f", 64), Raw: []byte{0xfa, 0xcf}}
	requireError(t, one.SaveSigned(ctx, second, signedB), nil)
	requireError(t, one.MarkSubmitted(ctx, second, 0), nil)
	second = must(two.ClaimDue(ctx, time.Minute))(t)
	if second.ID != b.ID || second.State != StateSubmitted {
		t.Fatalf("submitted transaction did not remain due for reconciliation: %+v", second)
	}
	reverted := Receipt{BlockHash: "0x" + strings.Repeat("3", 64), BlockNumber: 103}
	requireError(t, two.RecordReceipt(ctx, second, reverted, time.Hour), nil)
	status = must(one.StatusByHash(ctx, signedB.Hash))(t)
	if status.Success == nil || *status.Success {
		t.Fatalf("status did not report the reverted receipt: %+v", status)
	}
	failed := must(one.GetAdmission(ctx, b.ID))(t)
	if failed.State != StateReverted || failed.Receipt == nil || failed.Receipt.Success || failed.Receipt.BlockHash != reverted.BlockHash {
		t.Fatalf("reverted receipt was not retained: %+v", failed)
	}
	if next := must(two.ReserveNonce(ctx, third, chainNonce+1))(t); next != chainNonce+2 {
		t.Fatalf("reverted transaction did not consume sender nonce: got %d, want %d", next, chainNonce+2)
	}
}
