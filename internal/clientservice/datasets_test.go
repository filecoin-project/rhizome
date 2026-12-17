package clientservice

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/txfixture"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestPostgresAppendRequiresExactPublishedCreation(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	create := withCreate(acceptance(upload, "71", testPieceA), uint256.FromUint64(54))
	create.Call.Value = uint256.FromUint64(1000)
	appendIntent := acceptance(upload, "72", testPieceB)
	unknown := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	appendIntent.AppendCreation = &txmanager.AppendCreation{RequestID: unknown,
		Block: evm.View{BlockNumber: 8, BlockHash: common.HexToHash("0xaa")}}
	// No locally owned creation means neither a new stable dataset nor demand.
	_, err := reader.Accept(ctx, appendIntent)
	requireError(t, err, ErrNotFound)
	requireAcceptanceWrites(t, ctx, writer, 0, 0, 0)
	created := must(writer.Accept(ctx, create))(t)
	var admissionID pgtype.UUID
	requireError(t, admissionID.Scan(created.ID), nil)
	appendIntent.AppendCreation.RequestID = admissionID
	reject := func(attempt Acceptance, want error) {
		t.Helper()
		_, err := reader.Accept(ctx, attempt)
		requireError(t, err, want)
		requireAcceptanceWrites(t, ctx, writer, 1, 1, 2)
	}
	reject(appendIntent, txmanager.ErrCreationUnpublished)

	hash := "0x" + strings.Repeat("b", 64)
	claim := issueAdmission(t, ctx, writer, created.ID, create.AdmissionData, 0, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
	reject(appendIntent, txmanager.ErrCreationUnpublished)
	if _, err := reader.CurrentDataset(ctx, testDeployment.ChainID, created.DatasetRef); err != ErrNotFound {
		t.Fatalf("signed creation exposed unpublished membership: %v", err)
	}

	requireError(t, writer.transactions.RecordReceipt(ctx, claim, txmanager.Receipt{TxHash: hash, BlockHash: appendIntent.AppendCreation.Block.BlockHash.Hex(),
		BlockNumber: appendIntent.AppendCreation.Block.BlockNumber, Success: true, DatasetID: appendIntent.DatasetID, PieceIDs: []uint64{0}}, time.Hour), nil)
	wrong := appendIntent
	wrong.AppendCreation = new(*appendIntent.AppendCreation)
	wrong.AppendCreation.RequestID = unknown
	reject(wrong, ErrNotFound)
	wrong.AppendCreation.RequestID = admissionID
	wrong.AppendCreation.Block.BlockNumber++
	reject(wrong, txmanager.ErrCreationUnpublished)
	wrong.AppendCreation.Block = appendIntent.AppendCreation.Block
	wrong.AppendCreation.Block.BlockHash = common.HexToHash("0xbb")
	reject(wrong, txmanager.ErrCreationUnpublished)
	wrong.AppendCreation.Block = appendIntent.AppendCreation.Block
	wrong.DatasetID = new(*appendIntent.DatasetID + 1)
	reject(wrong, txmanager.ErrCreationUnpublished)

	accepted := must(reader.Accept(ctx, appendIntent))(t)
	appended := savedRequest(t, ctx, writer, accepted.ID)
	if accepted.DatasetRef != created.DatasetRef || !sameOptional(appended.AppendCreation, appendIntent.AppendCreation) {
		t.Fatalf("append did not retain the published creation: %+v", appended)
	}
	current := must(reader.CurrentDataset(ctx, testDeployment.ChainID, created.DatasetRef))(t)
	if current.CreationTx != hash || current.VerifierDatasetID != *appendIntent.DatasetID {
		t.Fatalf("published creation did not bind the stable dataset: %+v", current)
	}
}

func TestPostgresStaleSourceCannotCreateDemand(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	input := withCreate(acceptance(upload, "72"), uint256.FromUint64(54))
	source := input.Entries[0].Source
	source.ObservedAt = source.ObservedAt.Add(-time.Minute)
	cutoff := source.ObservedAt.Add(time.Second)
	_, err := writer.pool.Exec(ctx, `INSERT INTO storage_staged_sources
		(piece_cid, provider_id, reference, retrieval_url, observed_at, retained_until, unavailable_at)
		VALUES ($1, $2, '', $3, $4, $5, $6)`, source.PieceCID, source.ProviderID, source.RetrievalURL,
		source.ObservedAt.Add(-time.Second), source.RetainedUntil, cutoff)
	requireError(t, err, nil)
	reject := func(attempt Acceptance, want error) {
		t.Helper()
		_, err := reader.Accept(ctx, attempt)
		requireError(t, err, want)
		requireAcceptanceWrites(t, ctx, writer, 0, 0, 0)
		var residual bool
		requireError(t, writer.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM client_datasets)
			OR EXISTS (SELECT 1 FROM piece_work) OR EXISTS (SELECT 1 FROM storage_staged_sources WHERE piece_cid <> $1)`,
			source.PieceCID).Scan(&residual), nil)
		if residual {
			t.Fatal("source veto left a dataset, planning key or another piece's staged source")
		}
	}
	reject(input, storage.ErrStagedSourceUnavailable)
	// A newer live observation also wins over stale preflight, even if its
	// guarantee does not reach the deadline.
	_, err = writer.pool.Exec(ctx, `UPDATE storage_staged_sources
		SET unavailable_at = NULL, observed_at = $1, retained_until = $2`, cutoff, input.MinimumSourceUntil.Add(-time.Second))
	requireError(t, err, nil)
	reject(input, storage.ErrStagedSourceUnavailable)

	source.ObservedAt = cutoff.Add(time.Second)
	accepted := must(reader.Accept(ctx, input))(t)
	requireAcceptanceWrites(t, ctx, writer, 1, 3, 2)
	requireAcceptedAdmission(t, ctx, writer, accepted, input)
}

func TestPostgresAppendRejectsPreflightFromKnownOldBasis(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	created, pin, receipt := settledCreation(t, ctx, writer, upload, 21, time.Hour)
	input := acceptance(upload, "72", testPieceA)
	input.AppendCreation = &pin
	oldBasis := must(writer.CurrentAdmissionBasis(ctx, testDeployment.ChainID))(t)
	input.observedBasis = &oldBasis
	requireUnpublished := func() {
		t.Helper()
		_, err := reader.Accept(ctx, input)
		requireError(t, err, txmanager.ErrCreationUnpublished)
		requireAcceptanceWrites(t, ctx, writer, 1, 1, 2)
	}
	requireError(t, pgx.BeginFunc(ctx, writer.pool, func(tx pgx.Tx) error {
		if _, err := chainevidence.LockBasis(ctx, tx, testDeployment.ChainID); err != nil {
			return err
		}
		return chainevidence.AdvanceBasis(ctx, tx, testDeployment.ChainID)
	}), nil)
	requireUnpublished()
	currentBasis := must(reader.CurrentAdmissionBasis(ctx, testDeployment.ChainID))(t)
	input.observedBasis = &currentBasis
	requireUnpublished()
	claim := txfixture.Claim(t, ctx, reader.transactions, testAdmissionConfig, created.ID)
	requireError(t, reader.transactions.RecordReceipt(ctx, claim, receipt, time.Hour), nil)
	input.observedBasis = &oldBasis
	requireUnpublished()
	input.observedBasis = &currentBasis
	must(reader.Accept(ctx, input))(t)
	requireAcceptanceWrites(t, ctx, writer, 2, 2, 3)
}

func settledCreation(t *testing.T, ctx context.Context, writer *Store, upload Upload, dataset uint64, delay time.Duration) (AcceptedAdmission, txmanager.AppendCreation, txmanager.Receipt) {
	t.Helper()
	create := withCreate(acceptance(upload, "71", testPieceA), uint256.FromUint64(54))
	created := must(writer.Accept(ctx, create))(t)
	var admissionID pgtype.UUID
	requireError(t, admissionID.Scan(created.ID), nil)
	pin := txmanager.AppendCreation{RequestID: admissionID,
		Block: evm.View{BlockNumber: 2, BlockHash: common.HexToHash("0x" + strings.Repeat("3", 64))}}
	hash := "0x" + strings.Repeat("4", 64)
	claim := issueAdmission(t, ctx, writer, created.ID, create.AdmissionData, 0, txmanager.SignedTx{Hash: hash, Raw: []byte{1}})
	receipt := txmanager.Receipt{TxHash: hash, BlockHash: pin.Block.BlockHash.Hex(), BlockNumber: pin.Block.BlockNumber,
		Success: true, DatasetID: &dataset, PieceIDs: []uint64{0}}
	requireError(t, writer.transactions.RecordReceipt(ctx, claim, receipt, delay), nil)
	return created, pin, receipt
}
