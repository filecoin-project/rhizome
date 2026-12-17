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

func TestPostgresOrderedMembershipAndRevalidation(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	const providerID ProviderID = "devnet-curio"
	constraints := testUploadConstraints()
	u := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", providerID, constraints))(t)
	const dataset = uint64(math.MaxUint64)
	const piece = uint64(math.MaxUint64 - 1)
	created, pin, creationResult := settledCreation(t, ctx, writer, u, dataset, time.Hour)
	input := acceptance(u, "72")
	input.DatasetID = new(dataset)
	input.AppendCreation = &pin
	admitted := must(writer.Accept(ctx, input))(t)
	requireAcceptedAdmission(t, must(reader.GetAdmission(ctx, admitted.ID))(t), admitted, input)
	for _, entry := range input.Entries {
		requireStagedSource(t, ctx, reader, entry.Source)
	}
	current := must(reader.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef))(t)
	_, err := reader.MembershipForDataset(ctx, input.Call.ChainID, current, piece)
	requireError(t, err, ErrNotFound)

	writerWork, readerWork := writer.transactions, reader.transactions
	signed := txmanager.SignedTx{Hash: "0x" + strings.Repeat("c", 64), Raw: []byte{1}}
	claim := issueAdmission(t, ctx, writer, admitted.ID, input.AdmissionData, 4, signed)
	block := "0x" + strings.Repeat("d", 64)
	requireError(t, writerWork.RecordReceipt(ctx, claim, txmanager.Receipt{
		BlockHash: block, BlockNumber: 101, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{piece - 1, piece, piece + 1},
	}, 0), nil)
	status := must(reader.DeploymentStatusByHash(ctx, testDeployment, signed.Hash))(t)
	if status.DatasetID == nil || *status.DatasetID != dataset || len(status.PieceIDs) != 3 || status.PieceIDs[1] != piece {
		t.Fatalf("status lost uint64 IDs or entry order: %+v", status)
	}
	if current.VerifierDatasetID != dataset ||
		current.CreationHash != pin.Block.BlockHash.Hex() || current.CreationTx != creationResult.TxHash {
		t.Fatalf("proving route lost the exact managed creation: %+v", current)
	}
	if _, err := reader.CurrentDataset(ctx, 1, admitted.DatasetRef); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another chain discovered confirmed dataset: %v", err)
	}
	if m := must(reader.MembershipForDataset(ctx, input.Call.ChainID, current, piece))(t); m.PieceCID != testPieceB ||
		m.AdmissionID != admitted.ID || m.FWSS != testDeployment.FWSS || m.EntryIndex != 1 {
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
	if restored := must(writer.CurrentDataset(ctx, input.Call.ChainID, admitted.DatasetRef))(t); restored != current {
		t.Fatalf("unchanged creation did not recover its identity: %+v", restored)
	}
	if _, err := writer.MembershipForDataset(ctx, input.Call.ChainID, current, piece); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revalidated creation restored the orphaned append: %v", err)
	}
}

func TestPostgresInclusionRangesSurviveForkSwappingAssignedIDs(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	tm := writer.transactions
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadConstraints()))(t)
	const dataset = uint64(21)
	created, pin, creationResult := settledCreation(t, ctx, writer, upload, dataset, 2*time.Hour)
	receipt := func(block string, piece uint64) txmanager.Receipt {
		return txmanager.Receipt{BlockHash: "0x" + strings.Repeat(block, 64), BlockNumber: 8,
			Success: true, DatasetID: new(dataset), PieceIDs: []uint64{piece}}
	}
	claimFor := func(a AcceptedAdmission) txmanager.Claim {
		t.Helper()
		claim := must(tm.ClaimDue(ctx, time.Minute))(t)
		if claim.ID != a.ID {
			t.Fatalf("claimed %s, expected %s", claim.ID, a.ID)
		}
		return claim
	}
	settle := func(senderNonce uint64, nonce, cid, hash string, result txmanager.Receipt, delay time.Duration) AcceptedAdmission {
		t.Helper()
		input := acceptance(upload, nonce, cid)
		input.AppendCreation = &pin
		a := must(writer.Accept(ctx, input))(t)
		claim := issueAdmission(t, ctx, writer, a.ID, input.AdmissionData, senderNonce, txmanager.SignedTx{Hash: "0x" + strings.Repeat(hash, 64), Raw: []byte{1}})
		requireError(t, tm.RecordReceipt(ctx, claim, result, delay), nil)
		return a
	}

	a := settle(1, "101", testPieceA, "a", receipt("1", 1), time.Hour)
	b := settle(2, "102", testPieceB, "b", receipt("2", 2), 0)
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, b.DatasetRef))(t)
	old := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 2))(t)
	if old.AdmissionID != b.ID {
		t.Fatalf("original piece 2 mapped to %+v, want admission %s", old, b.ID)
	}
	requireError(t, tm.ClearReceipt(ctx, claimFor(b), 0), nil)
	// Receipts on the previous local branch cannot authorize witnesses.
	for _, piece := range []uint64{1, 2} {
		_, err := reader.MembershipForDataset(ctx, testDeployment.ChainID, current, piece)
		requireError(t, err, ErrNotFound)
	}
	_, err := reader.CurrentDataset(ctx, testDeployment.ChainID, b.DatasetRef)
	requireError(t, err, ErrNotFound)
	// Hold A's stale receipt during creation revalidation: an applicable
	// creation by itself must not make an old assignment visible.
	staleA := claimFor(a)
	requireError(t, tm.RecordReceipt(ctx, claimFor(created), creationResult, time.Hour), nil)
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1)
	requireError(t, err, ErrNotFound)
	requireError(t, tm.ClearReceipt(ctx, staleA, 0), nil)

	// B can take A's former ID on the new branch.
	requireError(t, tm.RecordReceipt(ctx, claimFor(b), receipt("3", 1), time.Hour), nil)
	member := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1))(t)
	if member.AdmissionID != b.ID || member.PieceCID != testPieceB {
		t.Fatalf("replacement inclusion did not atomically assign the swapped ID: %+v", member)
	}
	requireError(t, tm.RecordReceipt(ctx, claimFor(a), receipt("4", 2), time.Hour), nil)
	if m := must(reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 2))(t); m.AdmissionID != a.ID || m.PieceCID != testPieceA {
		t.Fatalf("wrong membership for swapped piece 2: %+v", m)
	}

	// Contradictory locally applicable assignments are retryable, not arbitrary.
	settle(3, "103", testPieceA, "c", receipt("5", 1), time.Hour)
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1)
	requireError(t, err, ErrNotFound)
}

func TestPostgresReplacementCreationReusesOnlyVerifierID(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadConstraints()))(t)
	const dataset = uint64(21)
	original, _, _ := settledCreation(t, ctx, writer, upload, dataset, 0)
	old := must(reader.CurrentDataset(ctx, testDeployment.ChainID, original.DatasetRef))(t)
	claim := must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	requireError(t, writer.transactions.ClearReceipt(ctx, claim, 0), nil)
	claim = must(writer.transactions.ClaimDue(ctx, time.Minute))(t)
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: "0x" + strings.Repeat("6", 64),
		BlockNumber: 2}, time.Hour), nil)

	input := withCreate(acceptance(upload, "72", testPieceB), uint256.FromUint64(55))
	replacement := must(writer.Accept(ctx, input))(t)
	claim = issueAdmission(t, ctx, writer, replacement.ID, input.AdmissionData, 1, txmanager.SignedTx{Hash: "0x" + strings.Repeat("5", 64), Raw: []byte{1}})
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, txmanager.Receipt{BlockHash: "0x" + strings.Repeat("6", 64),
		BlockNumber: 2, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{0}}, time.Hour), nil)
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
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-a", testUploadConstraints()))(t)
	const dataset = uint64(21)
	created, pin, creationResult := settledCreation(t, ctx, writer, upload, dataset, time.Hour)

	input := acceptance(upload, "72", testPieceB)
	input.AppendCreation = &pin
	appended := must(writer.Accept(ctx, input))(t)
	claimFor := func(a AcceptedAdmission) txmanager.Claim {
		t.Helper()
		claim := must(tm.ClaimDue(ctx, time.Minute))(t)
		if claim.ID != a.ID {
			t.Fatalf("claimed %s, expected %s", claim.ID, a.ID)
		}
		return claim
	}
	hash := "0x" + strings.Repeat("a", 64)
	claim := issueAdmission(t, ctx, writer, appended.ID, input.AdmissionData, 1, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
	appendResult := txmanager.Receipt{TxHash: hash, BlockHash: "0x" + strings.Repeat("b", 64),
		BlockNumber: 8, Success: true, DatasetID: new(dataset), PieceIDs: []uint64{1}}
	requireError(t, tm.RecordReceipt(ctx, claim, appendResult, time.Hour), nil)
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
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, created.DatasetRef))(t)
	if current.CreationHash != creationResult.BlockHash || current.CreationTx != original.CreationTx {
		t.Fatalf("wrong incarnation after re-inclusion: %+v", current)
	}
	_, err = reader.MembershipForDataset(ctx, testDeployment.ChainID, current, 1)
	requireError(t, err, ErrNotFound)
}
