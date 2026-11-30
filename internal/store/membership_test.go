package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPostgresDiscoverStagedAndConfirmedMemberships(t *testing.T) {
	ctx, writer, reader := postgres(t)
	route := ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public/"}.Key()
	u := must(writer.CreateUpload(ctx, "alice", "", route, nil))(t)
	admitted := must(writer.Accept(ctx, acceptance(u, "72")))(t)
	if cid := must(reader.NextSourcePiece(ctx, route, ""))(t); cid != "piece-a" {
		t.Fatalf("first accepted source = %s", cid)
	}
	if cid := must(reader.NextSourcePiece(ctx, route, "piece-a"))(t); cid != "piece-b" {
		t.Fatalf("source scan did not skip repeated extent: %s", cid)
	}
	if _, err := reader.Membership(ctx, 21, 500); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted entry exposed as on-chain membership: %v", err)
	}
	claim := must(writer.ClaimDue(ctx, time.Minute))(t)
	must(writer.ReserveNonce(ctx, claim, 4))(t)
	signed := SignedTx{Hash: "0x" + strings.Repeat("c", 64), Raw: []byte{1}}
	requireError(t, writer.SaveSigned(ctx, claim, signed), nil)
	block := "0x" + strings.Repeat("d", 64)
	requireError(t, writer.RecordReceipt(ctx, claim, Receipt{
		BlockHash: block, BlockNumber: 101, Success: true, DatasetID: "21", PieceIDs: []string{"500", "501", "502"},
	}, 0), nil)
	if id := must(reader.NextProvingDataset(ctx, 0))(t); id != 21 {
		t.Fatalf("proving dataset = %d, want 21", id)
	}
	if m := must(reader.Membership(ctx, 21, 501))(t); m.PieceCID != "piece-b" || m.Provider != route {
		t.Fatalf("membership lost its ordered source: %+v", m)
	}
	if m := must(reader.Membership(ctx, 21, 502))(t); m.PieceCID != "piece-a" {
		t.Fatalf("repeated content did not retain its separate membership: %+v", m)
	}
	claim = must(reader.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != admitted.ID {
		t.Fatal("revalidation selected an unrelated operation")
	}
	requireError(t, reader.ClearReceipt(ctx, claim, 0), nil)
	if _, err := writer.Membership(ctx, 21, 501); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned membership still exposed: %v", err)
	}
	if _, err := writer.NextProvingDataset(ctx, 21); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned dataset still discovered: %v", err)
	}
}
