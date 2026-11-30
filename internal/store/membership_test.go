package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPostgresDiscoverStagedAndConfirmedMemberships(t *testing.T) {
	ctx, writer, reader := postgres(t)
	const providerID ProviderID = "devnet-curio"
	route := ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public/"}
	u := must(writer.CreateUpload(ctx, "alice", "key", providerID, route, UploadConstraints{}))(t)
	admitted := must(writer.Accept(ctx, acceptance(u, "72")))(t)
	rotatedRoute := ProviderRoute{ServiceURL: "http://new-curio/pdp", RetrievalURL: "http://new-curio/public"}
	replay := must(reader.CreateUpload(ctx, "alice", "key", providerID, rotatedRoute, UploadConstraints{}))(t)
	if replay.ID != u.ID || replay.ProviderID != providerID || replay.Route != route {
		t.Fatalf("replayed upload lost its original route: %+v", replay)
	}
	if fresh := must(reader.CreateUpload(ctx, "alice", "new-key", providerID, rotatedRoute, UploadConstraints{}))(t); fresh.Route != rotatedRoute {
		t.Fatalf("fresh upload did not use rotated route: %+v", fresh)
	}
	if _, err := reader.NextSourcePiece(ctx, "another-provider", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another provider discovered accepted source: %v", err)
	}
	if cid := must(reader.NextSourcePiece(ctx, providerID, ""))(t); cid != "piece-a" {
		t.Fatalf("first accepted source = %s", cid)
	}
	if cid := must(reader.NextSourcePiece(ctx, providerID, "piece-a"))(t); cid != "piece-b" {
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
	if id := must(reader.NextProvingDataset(ctx, providerID, 0))(t); id != 21 {
		t.Fatalf("proving dataset = %d, want 21", id)
	}
	if _, err := reader.NextProvingDataset(ctx, "another-provider", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another provider discovered confirmed dataset: %v", err)
	}
	if m := must(reader.Membership(ctx, 21, 501))(t); m.PieceCID != "piece-b" || m.ProviderID != providerID || m.Route != route {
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
	if _, err := writer.NextProvingDataset(ctx, providerID, 21); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned dataset still discovered: %v", err)
	}
}
