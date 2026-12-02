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
	constraints := testUploadConstraints()
	u := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", providerID, testUploadScope, constraints))(t)
	const dataset = uint64(math.MaxUint64)
	const piece = uint64(math.MaxUint64 - 1)
	input := acceptance(u, "72")
	input.DatasetID = new(dataset)
	admitted := must(writer.Accept(ctx, input))(t)
	requireSameAdmission(t, must(reader.GetAdmission(ctx, admitted.ID))(t), admitted)
	for _, entry := range input.Entries[:2] {
		requireStagedSource(t, ctx, reader, entry)
	}
	if _, err := reader.Membership(ctx, input.Call.ChainID, dataset, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted entry exposed as on-chain membership: %v", err)
	}

	writerWork, readerWork := writer.transactions, reader.transactions
	claim := must(writerWork.ClaimDue(ctx, time.Minute))(t)
	must(writerWork.ReserveNonce(ctx, claim, 4))(t)
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("c", 64), Raw: []byte{1}}
	requireError(t, writerWork.SaveSigned(ctx, claim, signed), nil)
	block := "0x" + strings.Repeat("d", 64)
	requireError(t, writerWork.RecordReceipt(ctx, claim, txmanager.Receipt{
		BlockHash: block, BlockNumber: 101, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{piece - 1, piece, piece + 1},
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
	if m := must(reader.Membership(ctx, input.Call.ChainID, dataset, piece))(t); m.PieceCID != testPieceB ||
		m.AdmissionID != admitted.ID || m.FWSS != testDeployment.FWSS || m.EntryIndex != 1 || m.InclusionRevision <= 0 {
		t.Fatalf("membership lost its exact ordered assignment: %+v", m)
	}
	if m := must(reader.Membership(ctx, input.Call.ChainID, dataset, piece+1))(t); m.PieceCID != testPieceA || m.EntryIndex != 2 {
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
	for _, pending := range must(reader.q.DueOutcomes(ctx, initialOutcomeCursor()))(t) {
		if pending.AdmissionID.String() == admitted.ID {
			t.Fatal("orphaned inclusion still has an unconsumed wake")
		}
	}
}

func TestPostgresInclusionRangesSurviveForkSwappingAssignedIDs(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	tm := writer.transactions
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadScope, testUploadConstraints()))(t)
	const dataset = uint64(21)
	receipt := func(block string, piece uint64) txmanager.Receipt {
		return txmanager.Receipt{BlockHash: "0x" + strings.Repeat(block, 64), BlockNumber: 8,
			Success: true, DatasetID: new(dataset), PieceIDs: []uint64{piece}}
	}
	claimFor := func(a Admission) txmanager.Claim {
		t.Helper()
		claim := must(tm.ClaimDue(ctx, time.Minute))(t)
		if claim.ID != a.ID {
			t.Fatalf("claimed %s, expected %s", claim.ID, a.ID)
		}
		return claim
	}
	settle := func(nonce, cid, hash string, result txmanager.Receipt, delay time.Duration) Admission {
		t.Helper()
		a := must(writer.Accept(ctx, acceptance(upload, nonce, cid)))(t)
		claim := claimFor(a)
		must(tm.ReserveNonce(ctx, claim, 0))(t)
		requireError(t, tm.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: "0x" + strings.Repeat(hash, 64), Raw: []byte{1}}), nil)
		requireError(t, tm.RecordReceipt(ctx, claim, result, delay), nil)
		requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, a.ID)), nil)
		return a
	}

	a := settle("101", testPieceA, "a", receipt("1", 1), time.Hour)
	b := settle("102", testPieceB, "b", receipt("2", 2), 0)
	old := must(reader.Membership(ctx, testDeployment.ChainID, dataset, 2))(t)
	if old.AdmissionID != b.ID {
		t.Fatalf("original piece 2 mapped to %+v, want admission %s", old, b.ID)
	}
	requireError(t, tm.ClearReceipt(ctx, claimFor(b), 0), nil)
	// A receipt on the previous local branch is hidden even before Client
	// consumes any wake; it must not be used for witnesses or discovery.
	for _, piece := range []uint64{1, 2} {
		_, err := reader.Membership(ctx, testDeployment.ChainID, dataset, piece)
		requireError(t, err, ErrNotFound)
	}
	_, err := reader.NextProvingDataset(ctx, testDeployment.ChainID, testDeployment.FWSS, 0)
	requireError(t, err, ErrNotFound)
	requireError(t, tm.ClearReceipt(ctx, claimFor(a), 0), nil)

	// B can take A's former ID before A's Client wake is consumed.
	requireError(t, tm.RecordReceipt(ctx, claimFor(b), receipt("3", 1), time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, b.ID)), nil)
	member := must(reader.Membership(ctx, testDeployment.ChainID, dataset, 1))(t)
	if member.AdmissionID != b.ID || member.PieceCID != testPieceB || member.InclusionRevision <= old.InclusionRevision {
		t.Fatalf("replacement inclusion did not atomically assign the swapped ID: %+v", member)
	}
	requireError(t, tm.RecordReceipt(ctx, claimFor(a), receipt("4", 2), time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, a.ID)), nil)
	if m := must(reader.Membership(ctx, testDeployment.ChainID, dataset, 2))(t); m.AdmissionID != a.ID || m.PieceCID != testPieceA {
		t.Fatalf("wrong membership for swapped piece 2: %+v", m)
	}

	// Contradictory locally applicable assignments are retryable, not arbitrary.
	settle("103", testPieceA, "c", receipt("5", 1), time.Hour)
	_, err = reader.Membership(ctx, testDeployment.ChainID, dataset, 1)
	requireError(t, err, ErrNotFound)
}

func TestInclusionStartRejectsInexactAssignments(t *testing.T) {
	const maxID = uint64(math.MaxUint64)
	dataset := uint64(21)
	for _, tc := range []struct {
		name string
		ids  []uint64
		want uint64
		err  error
	}{
		{"ends at uint64 maximum", []uint64{maxID - 2, maxID - 1, maxID}, maxID - 2, nil},
		{"wrong count", []uint64{4, 5}, 0, ErrInvalid},
		{"gap", []uint64{4, 5, 7}, 0, ErrInvalid},
		{"out of order", []uint64{5, 4, 6}, 0, ErrInvalid},
		{"repeated assigned ID", []uint64{4, 4, 5}, 0, ErrInvalid},
		{"overflow", []uint64{maxID - 1, maxID, 0}, 0, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, err := inclusionStart(&txmanager.Receipt{Success: true, DatasetID: &dataset, PieceIDs: tc.ids}, &dataset, 3)
			requireError(t, err, tc.err)
			if first != tc.want {
				t.Fatalf("first assigned piece ID = %d, want %d", first, tc.want)
			}
		})
	}
	_, err := inclusionStart(&txmanager.Receipt{Success: true, DatasetID: new(uint64(22)), PieceIDs: []uint64{4}}, &dataset, 1)
	requireError(t, err, ErrInvalid)
}
