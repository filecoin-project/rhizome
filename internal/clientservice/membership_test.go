package clientservice

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestPostgresDiscoverAppliedMemberships(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	const providerID ProviderID = "devnet-curio"
	constraints := testUploadConstraints()
	u := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", providerID, testUploadScope, constraints))(t)
	const dataset = uint64(math.MaxUint64)
	const piece = uint64(math.MaxUint64 - 1)
	created, pin, creationResult := settledCreation(t, ctx, writer, u, dataset, time.Hour)
	input := acceptance(u, "72")
	input.DatasetID = new(dataset)
	input.AppendCreation = &pin
	admitted := must(writer.Accept(ctx, input))(t)
	requireSameAdmission(t, must(reader.GetAdmission(ctx, admitted.ID))(t), admitted)
	for _, entry := range input.Entries[:2] {
		requireStagedSource(t, ctx, reader, entry)
	}
	if _, err := reader.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef); !errors.Is(err, ErrNotFound) {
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
	if _, err := reader.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("published transaction exposed unapplied membership: %v", err)
	}
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, created.ID)), nil)
	current := must(reader.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef))(t)
	_, err := reader.MembershipForDataset(ctx, input.Call.ChainID, current, piece)
	requireError(t, err, ErrNotFound)
	wake := nextOutcome(t, ctx, reader, admitted.ID)
	requireError(t, reader.applyOutcome(ctx, wake), nil)
	current = must(reader.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef))(t)
	if current.VerifierDatasetID != dataset || current.CreationInclusionRevision <= 0 ||
		current.CreationHash != pin.Block.BlockHash.Hex() || current.CreationTx != creationResult.TxHash {
		t.Fatalf("proving route lost the exact managed creation: %+v", current)
	}
	if _, err := reader.CurrentDataset(ctx, 1, admitted.DatasetRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another chain discovered confirmed dataset: %v", err)
	}
	if m := must(reader.MembershipForDataset(ctx, input.Call.ChainID, current, piece))(t); m.PieceCID != testPieceB ||
		m.AdmissionID != admitted.ID || m.FWSS != testDeployment.FWSS || m.EntryIndex != 1 || m.InclusionRevision <= 0 {
		t.Fatalf("membership lost its exact ordered assignment: %+v", m)
	}
	if m := must(reader.MembershipForDataset(ctx, input.Call.ChainID, current, piece+1))(t); m.PieceCID != testPieceA || m.EntryIndex != 2 {
		t.Fatalf("repeated content did not retain its separate membership: %+v", m)
	}
	claim = must(readerWork.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != admitted.ID {
		t.Fatal("revalidation selected an unrelated operation")
	}
	requireError(t, readerWork.ClearReceipt(ctx, claim, 0), nil)
	wake = nextOutcome(t, ctx, writer, admitted.ID)
	requireError(t, writer.applyOutcome(ctx, wake), nil)
	if _, err := writer.MembershipForDataset(ctx, input.Call.ChainID, current, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned membership still exposed: %v", err)
	}
	if _, err := writer.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale creation still discovered before branch revalidation: %v", err)
	}
	claim = must(readerWork.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != created.ID {
		t.Fatalf("claimed %s, expected stale creation %s", claim.ID, created.ID)
	}
	requireError(t, readerWork.RecordReceipt(ctx, claim, creationResult, time.Hour), nil)
	requireError(t, writer.applyOutcome(ctx, nextOutcome(t, ctx, writer, created.ID)), nil)
	if restored := must(writer.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef))(t); restored != current {
		t.Fatalf("unchanged creation did not recover its identity: %+v", restored)
	}
	if _, err := writer.MembershipForDataset(ctx, input.Call.ChainID, current, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revalidated creation restored the orphaned append: %v", err)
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
	created, pin, creationResult := settledCreation(t, ctx, writer, upload, dataset, 2*time.Hour)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, created.ID)), nil)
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
		input := acceptance(upload, nonce, cid)
		input.AppendCreation = &pin
		a := must(writer.Accept(ctx, input))(t)
		claim := claimFor(a)
		must(tm.ReserveNonce(ctx, claim, 0))(t)
		requireError(t, tm.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: "0x" + strings.Repeat(hash, 64), Raw: []byte{1}}), nil)
		requireError(t, tm.RecordReceipt(ctx, claim, result, delay), nil)
		requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, a.ID)), nil)
		return a
	}

	a := settle("101", testPieceA, "a", receipt("1", 1), time.Hour)
	b := settle("102", testPieceB, "b", receipt("2", 2), 0)
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, b.DatasetRef))(t)
	old := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 2))(t)
	if old.AdmissionID != b.ID {
		t.Fatalf("original piece 2 mapped to %+v, want admission %s", old, b.ID)
	}
	requireError(t, tm.ClearReceipt(ctx, claimFor(b), 0), nil)
	// A receipt on the previous local branch is hidden even before Client
	// consumes any wake; it must not be used for witnesses or discovery.
	for _, piece := range []uint64{1, 2} {
		_, err := reader.MembershipForDataset(ctx, testDeployment.ChainID, current, piece)
		requireError(t, err, ErrNotFound)
	}
	_, err := reader.CurrentDataset(ctx, testDeployment.ChainID, b.DatasetRef)
	requireError(t, err, ErrNotFound)
	requireError(t, tm.ClearReceipt(ctx, claimFor(a), 0), nil)
	requireError(t, tm.RecordReceipt(ctx, claimFor(created), creationResult, time.Hour), nil)

	// B can take A's former ID before A's Client wake is consumed.
	requireError(t, tm.RecordReceipt(ctx, claimFor(b), receipt("3", 1), time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, b.ID)), nil)
	member := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1))(t)
	if member.AdmissionID != b.ID || member.PieceCID != testPieceB || member.InclusionRevision <= old.InclusionRevision {
		t.Fatalf("replacement inclusion did not atomically assign the swapped ID: %+v", member)
	}
	requireError(t, tm.RecordReceipt(ctx, claimFor(a), receipt("4", 2), time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, a.ID)), nil)
	if m := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 2))(t); m.AdmissionID != a.ID || m.PieceCID != testPieceA {
		t.Fatalf("wrong membership for swapped piece 2: %+v", m)
	}

	// Contradictory locally applicable assignments are retryable, not arbitrary.
	settle("103", testPieceA, "c", receipt("5", 1), time.Hour)
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1)
	requireError(t, err, ErrNotFound)
}

func TestPostgresReplacementCreationReusesOnlyVerifierID(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadScope, testUploadConstraints()))(t)
	const dataset = uint64(21)
	original, _, _ := settledCreation(t, ctx, writer, upload, dataset, 0)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, original.ID)), nil)
	old := must(reader.CurrentDataset(ctx, testDeployment.ChainID, original.DatasetRef))(t)
	claim := must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	requireError(t, writer.transactions.ClearReceipt(ctx, claim, 0), nil)
	claim = must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: "0x" + strings.Repeat("6", 64),
		BlockNumber: 2}, time.Hour), nil)

	replacement := must(writer.Accept(ctx, withCreate(acceptance(upload, "72", testPieceB), uint256.FromUint64(55))))(t)
	claim = must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	if claim.ID != replacement.ID {
		t.Fatalf("claimed %s, expected replacement %s", claim.ID, replacement.ID)
	}
	must(writer.transactions.ReserveNonce(ctx, claim, 1))(t)
	requireError(t, writer.transactions.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: "0x" + strings.Repeat("5", 64), Raw: []byte{1}}), nil)
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: "0x" + strings.Repeat("6", 64),
		BlockNumber: 2, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{0}}, time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, replacement.ID)), nil)
	if replacement.DatasetRef == original.DatasetRef {
		t.Fatal("the new creation inherited the replaced dataset's stable identity")
	}
	_, err := reader.CurrentDataset(ctx, testDeployment.ChainID, old.DatasetID)
	requireError(t, err, ErrNotFound)
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, old, 0)
	requireError(t, err, ErrNotFound)
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, replacement.DatasetRef))(t)
	if member := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 0))(t); member.AdmissionID != replacement.ID ||
		member.PieceCID != testPieceB {
		t.Fatalf("reused verifier ID resolved the replaced dataset: %+v", member)
	}
}

func TestPostgresMembershipDoesNotFollowReminedCreation(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	tm := writer.transactions
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadScope, testUploadConstraints()))(t)
	const dataset = uint64(21)
	created, pin, creationResult := settledCreation(t, ctx, writer, upload, dataset, time.Hour)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, created.ID)), nil)

	input := acceptance(upload, "72", testPieceB)
	input.AppendCreation = &pin
	appended := must(writer.Accept(ctx, input))(t)
	claimFor := func(a Admission) txmanager.Claim {
		t.Helper()
		claim := must(tm.ClaimDue(ctx, time.Minute))(t)
		if claim.ID != a.ID {
			t.Fatalf("claimed %s, expected %s", claim.ID, a.ID)
		}
		return claim
	}
	claim := claimFor(appended)
	must(tm.ReserveNonce(ctx, claim, 1))(t)
	hash := "0x" + strings.Repeat("a", 64)
	requireError(t, tm.SaveSigned(ctx, claim, txmanager.SignedTx{Hash: hash, Raw: []byte{1}}), nil)
	appendResult := txmanager.Receipt{TxHash: hash, BlockHash: "0x" + strings.Repeat("b", 64),
		BlockNumber: 8, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{1}}
	requireError(t, tm.RecordReceipt(ctx, claim, appendResult, time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, appended.ID)), nil)
	original := must(reader.CurrentDataset(ctx, testDeployment.ChainID, created.DatasetRef))(t)
	if m := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, original, 1))(t); m.AdmissionID != appended.ID {
		t.Fatalf("original creation did not expose the accepted membership: %+v", m)
	}

	_, err := writer.pool.Exec(ctx, `UPDATE tx_requests SET due_at = clock_timestamp() WHERE id = $1`, pin.RequestID)
	requireError(t, err, nil)
	requireError(t, tm.ClearReceipt(ctx, claimFor(created), 0), nil)
	// Even if both individual Tx outcomes are applicable again, the old
	// append's projection cannot attach to a different creation block.
	requireError(t, tm.RecordReceipt(ctx, claimFor(appended), appendResult, time.Hour), nil)
	creationResult.BlockHash = "0x" + strings.Repeat("c", 64)
	requireError(t, tm.RecordReceipt(ctx, claimFor(created), creationResult, time.Hour), nil)
	requireError(t, reader.applyOutcome(ctx, nextOutcome(t, ctx, reader, created.ID)), nil)
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, created.DatasetRef))(t)
	if current.CreationHash != creationResult.BlockHash || current.CreationTx != original.CreationTx {
		t.Fatalf("wrong incarnation after re-inclusion: %+v", current)
	}
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1)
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
