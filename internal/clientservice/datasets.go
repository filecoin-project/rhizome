package clientservice

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// DatasetIncarnation is the currently applicable creation of a stable Client
// dataset, as published by the local creation's applied outcome.
type DatasetIncarnation struct {
	DatasetID                 pgtype.UUID
	VerifierDatasetID         uint64
	CreationInclusionRevision int64
	CreationBlock             uint64
	CreationHash, CreationTx  string
}

func (s *Store) CurrentDataset(ctx context.Context, chainID int64, id pgtype.UUID) (DatasetIncarnation, error) {
	return currentDataset(ctx, s.q, chainID, id)
}

// LockCurrentDataset requires the caller to hold the chain basis lock first.
func (s *Store) LockCurrentDataset(ctx context.Context, tx pgx.Tx, chainID int64, id pgtype.UUID) (DatasetIncarnation, error) {
	q := s.q.WithTx(tx)
	if _, err := q.LockDataset(ctx, admission.LockDatasetParams{ID: id, ChainID: chainID}); err != nil {
		return DatasetIncarnation{}, notFound(err)
	}
	return currentDataset(ctx, q, chainID, id)
}

func currentDataset(ctx context.Context, q *admission.Queries, chainID int64, id pgtype.UUID) (DatasetIncarnation, error) {
	row, err := q.CurrentDataset(ctx, admission.CurrentDatasetParams{ID: id, ChainID: chainID})
	if err != nil {
		return DatasetIncarnation{}, notFound(err)
	}
	return DatasetIncarnation{DatasetID: id, VerifierDatasetID: row.DatasetID, CreationInclusionRevision: row.InclusionRevision,
		CreationBlock: row.CreationBlock, CreationHash: row.CreationHash, CreationTx: row.CreationTx}, nil
}

// TrackedCreation finds the Client-owned creation request; Txmanager owns the
// evidence for it, including an observation made before outcome publication.
func (s *Store) TrackedCreation(ctx context.Context, deployment Deployment, client, payer string, clientID uint256.Int,
	view evm.View, chain admissionChain) (pgtype.UUID, *evm.Inclusion, string, error) {
	payer, err := hexWord(payer, 40)
	if err != nil {
		return pgtype.UUID{}, nil, "", err
	}
	row, err := s.q.ManagedCreation(ctx, admission.ManagedCreationParams{ChainID: deployment.ChainID, Fwss: deployment.FWSS,
		Client: client, Payer: payer, ClientDatasetID: clientID})
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, nil, "", nil
	}
	if err != nil {
		return pgtype.UUID{}, nil, "", err
	}
	inclusion, err := s.transactions.ResolveCreation(ctx, row.TransactionRequestID, view, chain)
	return row.TransactionRequestID, inclusion, row.RequiredProfile, err
}

func bindDataset(ctx context.Context, q *admission.Queries, a Acceptance) (pgtype.UUID, error) {
	if a.CreateNonce == nil {
		id, err := q.LockDatasetForAppend(ctx, admission.LockDatasetForAppendParams{ChainID: a.AddNonce.ChainID,
			Payer: a.AddNonce.Payer, ClientDatasetID: a.ClientDatasetID, Fwss: a.FWSS, Payee: a.Payee,
			RequiredProfile: a.RequiredProfile, Client: a.Client, CreationRequestID: a.AppendCreation.RequestID})
		return id, notFound(err)
	}
	id, err := q.InsertDataset(ctx, admission.InsertDatasetParams{ChainID: a.AddNonce.ChainID, Fwss: a.FWSS,
		Payer: a.AddNonce.Payer, Payee: a.Payee, ClientDatasetID: a.ClientDatasetID, RequiredProfile: a.RequiredProfile})
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, ErrConflict
	}
	return id, err
}
