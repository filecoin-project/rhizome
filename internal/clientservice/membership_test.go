package clientservice

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/txmanager"
)

func TestPostgresDiscoverAppliedMemberships(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	const providerID ProviderID = "devnet-curio"
	route := ProviderRoute{ServiceURL: "http://curio/pdp", RetrievalURL: "http://curio/public/", CreationURL: "http://curio/tus"}
	constraints := testUploadConstraints()
	u := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", providerID, route, constraints))(t)
	const dataset = uint64(math.MaxUint64)
	const piece = uint64(math.MaxUint64)
	input := acceptance(u, "72")
	input.DatasetID = new(dataset)
	input.PreflightBlockNumber = math.MaxUint64
	admitted := must(writer.Accept(ctx, input))(t)
	requireSameAdmission(t, must(reader.GetAdmission(ctx, admitted.ID))(t), admitted)
	rotatedRoute := ProviderRoute{ServiceURL: "http://new-curio/pdp", RetrievalURL: "http://new-curio/public", CreationURL: "http://new-curio/tus"}
	if fresh := must(reader.CreateDeploymentUpload(ctx, testDeployment, "alice", providerID, rotatedRoute, constraints))(t); fresh.Route != rotatedRoute {
		t.Fatalf("fresh upload did not use rotated route: %+v", fresh)
	}
	if _, err := reader.Membership(ctx, input.Call.ChainID, dataset, 500); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted entry exposed as on-chain membership: %v", err)
	}

	writerWork, readerWork := writer.transactions, reader.transactions
	claim := must(writerWork.ClaimDue(ctx, time.Minute))(t)
	must(writerWork.ReserveNonce(ctx, claim, 4))(t)
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("c", 64), Raw: []byte{1}}
	requireError(t, writerWork.SaveSigned(ctx, claim, signed), nil)
	block := "0x" + strings.Repeat("d", 64)
	requireError(t, writerWork.RecordReceipt(ctx, claim, txmanager.Receipt{
		BlockHash: block, BlockNumber: 101, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{500, piece, 502},
	}, 0), nil)
	status := must(reader.DeploymentStatusByHash(ctx, testDeployment, signed.Hash))(t)
	if status.DatasetID == nil || *status.DatasetID != dataset || len(status.PieceIDs) != 3 || status.PieceIDs[1] != piece {
		t.Fatalf("status lost uint64 IDs or entry order: %+v", status)
	}
	if _, err := reader.Membership(ctx, input.Call.ChainID, dataset, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("published transaction exposed unapplied membership: %v", err)
	}
	wake := nextOutcome(t, ctx, reader, admitted.ID)
	requireError(t, reader.applyOutcome(ctx, wake), nil)
	if id := must(reader.NextProvingDataset(ctx, input.Call.ChainID, input.AddNonce.FWSS, dataset-1))(t); id != dataset {
		t.Fatalf("proving dataset = %d, want %d", id, dataset)
	}
	if id := must(reader.NextProvingDataset(ctx, input.Call.ChainID, input.AddNonce.FWSS, dataset))(t); id != dataset {
		t.Fatalf("wrapped proving dataset = %d, want %d", id, dataset)
	}
	if _, err := reader.NextProvingDataset(ctx, 1, input.AddNonce.FWSS, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another chain discovered confirmed dataset: %v", err)
	}
	if _, err := reader.NextProvingDataset(ctx, input.Call.ChainID, "0x"+strings.Repeat("e", 40), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another FWSS discovered confirmed dataset: %v", err)
	}
	if m := must(reader.Membership(ctx, input.Call.ChainID, dataset, piece))(t); m.PieceCID != testPieceB || m.ProviderID != providerID || m.Route != route {
		t.Fatalf("membership lost its ordered source: %+v", m)
	}
	if m := must(reader.Membership(ctx, input.Call.ChainID, dataset, 502))(t); m.PieceCID != testPieceA {
		t.Fatalf("repeated content did not retain its separate membership: %+v", m)
	}
	claim = must(readerWork.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != admitted.ID {
		t.Fatal("revalidation selected an unrelated operation")
	}
	requireError(t, readerWork.ClearReceipt(ctx, claim, 0), nil)
	wake = nextOutcome(t, ctx, writer, admitted.ID)
	requireError(t, writer.applyOutcome(ctx, wake), nil)
	if _, err := writer.Membership(ctx, input.Call.ChainID, dataset, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned membership still exposed: %v", err)
	}
	if _, err := writer.NextProvingDataset(ctx, input.Call.ChainID, input.AddNonce.FWSS, dataset); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned dataset still discovered: %v", err)
	}
	// Retirement does not advance the applied revision or consume the wake.
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, admitted.ID)), nil)
}
