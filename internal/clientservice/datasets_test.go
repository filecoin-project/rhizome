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

func TestPostgresAppendRequiresExactPublishedCreation(t *testing.T) {
	ctx, writer, reader := newAdmissionStores(t)
	upload := must(writer.CreateDeploymentUpload(ctx, testDeployment, "alice", "provider-A", testUploadConstraints()))(t)
	created, pin, receipt := settledCreation(t, ctx, writer, upload, 21, time.Hour)
	input := acceptance(upload, "72", testPieceB)
	input.AppendCreation = &pin
	route := appendRoute{Deployment: testDeployment, client: input.Client, payer: input.AddNonce.Payer,
		payee: input.Payee, sender: input.Call.Sender, target: input.Call.Target}
	requireMissing := func(scope appendRoute) {
		t.Helper()
		_, err := reader.publishedAppendCreation(ctx, scope, *input.DatasetID)
		requireError(t, err, ErrNotFound)
	}
	wrong := route
	wrong.ChainID++
	requireMissing(wrong)
	wrong = route
	for _, field := range []*string{&wrong.FWSS, &wrong.client, &wrong.payer, &wrong.payee, &wrong.sender, &wrong.target} {
		original := *field
		*field = "0x" + strings.Repeat("f", 40)
		requireMissing(wrong)
		*field = original
	}
	oldBasis := must(writer.CurrentAdmissionBasis(ctx, testDeployment.ChainID))(t)
	input.observedBasis = &oldBasis
	reject := func(attempt Acceptance) {
		t.Helper()
		_, err := reader.Accept(ctx, attempt)
		requireError(t, err, txmanager.ErrCreationNotFound)
		requireAcceptanceWrites(t, ctx, writer, 1, 1, 2)
		var residual bool
		requireError(t, writer.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM storage_staged_sources WHERE piece_cid = $1)
			OR EXISTS (SELECT 1 FROM piece_work WHERE piece_cid = $1)`, input.Entries[0].PieceCID).Scan(&residual), nil)
		if residual {
			t.Fatal("stale preflight left a staged source or planning key")
		}
	}
	for _, wrongPin := range []txmanager.AppendCreation{
		{RequestID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, Block: pin.Block},
		{RequestID: pin.RequestID, Block: evm.View{BlockNumber: pin.Block.BlockNumber + 1, BlockHash: pin.Block.BlockHash}},
		{RequestID: pin.RequestID, Block: evm.View{BlockNumber: pin.Block.BlockNumber, BlockHash: common.HexToHash("0xbb")}},
	} {
		wrong := input
		wrong.AppendCreation = &wrongPin
		reject(wrong)
	}
	wrongIntent := input
	wrongIntent.Call.Sender = "0x" + strings.Repeat("f", 40)
	reject(wrongIntent)
	wrongIntent = input
	wrongIntent.DatasetID = new(*input.DatasetID + 1)
	reject(wrongIntent)

	requireError(t, pgx.BeginFunc(ctx, writer.pool, func(tx pgx.Tx) error {
		if _, err := chainevidence.LockBasis(ctx, tx, testDeployment.ChainID); err != nil {
			return err
		}
		return chainevidence.AdvanceBasis(ctx, tx, testDeployment.ChainID)
	}), nil)
	reject(input)
	requireMissing(route)
	currentBasis := must(reader.CurrentAdmissionBasis(ctx, testDeployment.ChainID))(t)
	input.observedBasis = &currentBasis
	reject(input)
	claim := txfixture.Claim(t, ctx, reader.transactions, testAdmissionConfig, created.ID)
	requireError(t, reader.transactions.RecordReceipt(ctx, claim, receipt, time.Hour), nil)
	input.observedBasis = &oldBasis
	reject(input)
	input.observedBasis = &currentBasis
	accepted := must(reader.Accept(ctx, input))(t)
	appended := savedRequest(t, ctx, writer, accepted.ID)
	if accepted.DatasetRef != created.DatasetRef || !sameOptional(appended.AppendCreation, &pin) {
		t.Fatalf("append did not retain the published creation: %+v", appended)
	}
	requireAcceptanceWrites(t, ctx, writer, 2, 2, 3)

	inFlight := acceptance(upload, "74", testPieceB)
	preflight := must(reader.publishedAppendCreation(ctx, route, *inFlight.DatasetID))(t)
	inFlight.AppendCreation, inFlight.observedBasis = &preflight.pin, &currentBasis

	// Hold the append so the issuer below takes the competing creation.
	txfixture.Claim(t, ctx, writer.transactions, testAdmissionConfig, accepted.ID)
	// Another receipt for this assigned ID may still apply until its worker
	// rechecks the conflicting block. Admission must not pick either one.
	duplicate := withCreate(acceptance(upload, "73", testPieceA), uint256.FromUint64(55))
	competing := must(writer.Accept(ctx, duplicate))(t)
	competingReceipt := receipt
	competingReceipt.TxHash, competingReceipt.BlockHash = "0x"+strings.Repeat("6", 64), "0x"+strings.Repeat("5", 64)
	competingClaim := issueAdmission(t, ctx, writer, competing.ID, duplicate.AdmissionData, 1,
		txmanager.SignedTx{Hash: competingReceipt.TxHash, Raw: []byte{1}})
	requireError(t, writer.transactions.RecordReceipt(ctx, competingClaim, competingReceipt, time.Hour), nil)
	requireMissing(route)
	if basis := must(reader.CurrentAdmissionBasis(ctx, testDeployment.ChainID))(t); basis != currentBasis {
		t.Fatal("competing publication changed the branch")
	}
	_, err := reader.Accept(ctx, inFlight)
	requireError(t, err, txmanager.ErrCreationNotFound)
	requireAcceptanceWrites(t, ctx, writer, 3, 3, 5)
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
