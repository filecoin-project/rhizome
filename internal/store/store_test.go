package store

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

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

func TestPostgresRepeatedPreflightCreatesDistinctUploads(t *testing.T) {
	ctx, one, two := postgres(t)
	size := uint64(128)
	constraints := UploadConstraints{Size: &size}
	first := must(one.CreateUpload(ctx, "alice", "provider-A", testUploadRoute, constraints))(t)
	second := must(two.CreateUpload(ctx, "alice", "provider-A", testUploadRoute, constraints))(t)
	if first.ID == second.ID {
		t.Fatal("identical preflights reused an upload ID")
	}

	got := must(two.GetUpload(ctx, "alice", first.ID))(t)
	if !reflect.DeepEqual(got, first) {
		t.Fatalf("second preflight changed the first upload: got %+v, want %+v", got, first)
	}
	_, err := two.GetUpload(ctx, "bob", first.ID)
	requireError(t, err, ErrNotFound)
}

func acceptance(upload Upload, nonce string) Acceptance {
	return Acceptance{
		Client:               upload.Client,
		ClientDatasetID:      "54",
		DatasetID:            "21",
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
	a.DatasetID = ""
	return a
}

func TestPostgresAcceptanceClaimsAreAtomic(t *testing.T) {
	ctx, one, two := postgres(t)
	upload := must(one.CreateUpload(ctx, "alice", "provider-A", testUploadRoute, UploadConstraints{}))(t)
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
	alternative := must(two.CreateUpload(ctx, "alice", "provider-B", testUploadRoute, UploadConstraints{}))(t)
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

	bob := must(two.CreateUpload(ctx, "bob", "provider-A", testUploadRoute, UploadConstraints{}))(t)
	wrongSource := withCreate(acceptance(upload, "13"), "14")
	wrongSource.Entries[1].UploadID = bob.ID
	_, err = one.Accept(ctx, wrongSource)
	requireError(t, err, ErrNotFound)
	wrongSource.Entries[1].UploadID = upload.ID
	must(two.Accept(ctx, wrongSource))(t)
}
