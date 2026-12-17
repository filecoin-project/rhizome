package clientservice

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// DatasetIncarnation is the applicable creation of a stable Client dataset.
type DatasetIncarnation struct {
	DatasetID                pgtype.UUID
	VerifierDatasetID        uint64
	CreationBlock            uint64
	CreationHash, CreationTx string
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
	return DatasetIncarnation{DatasetID: id, VerifierDatasetID: row.DatasetID,
		CreationBlock: row.CreationBlock, CreationHash: row.CreationHash, CreationTx: row.CreationTx}, nil
}

type appendRoute struct {
	Deployment
	client, payer, payee, sender, target string
}

type publishedCreation struct {
	pin      txmanager.AppendCreation
	clientID uint256.Int
	profile  string
}

func (s *Store) publishedAppendCreation(ctx context.Context, route appendRoute, datasetID uint64) (publishedCreation, error) {
	creation, err := s.transactions.PublishedAppendCreation(ctx, txmanager.ExecutionScope{
		ChainID: route.ChainID, FWSS: route.FWSS, Sender: route.sender, Target: route.target,
	}, route.client, route.payer, route.payee, datasetID)
	if errors.Is(err, txmanager.ErrCreationNotFound) {
		err = ErrNotFound
	}
	return publishedCreation{pin: creation.Pin, clientID: creation.ClientDatasetID, profile: creation.RequiredProfile}, err
}

func bindDataset(ctx context.Context, q *admission.Queries, a AdmissionData) (pgtype.UUID, error) {
	if a.CreateNonce == nil {
		id, err := q.LockDatasetForAppend(ctx, admission.LockDatasetForAppendParams{ChainID: a.AddNonce.ChainID,
			Payer: a.AddNonce.Payer, ClientDatasetID: a.ClientDatasetID, Fwss: a.FWSS, Payee: a.Payee,
			RequiredProfile: a.RequiredProfile, Client: a.Client, CreationRequestID: a.AppendCreation.RequestID})
		if errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, txmanager.ErrCreationNotFound
		}
		return id, err
	}
	id, err := q.InsertDataset(ctx, admission.InsertDatasetParams{ChainID: a.AddNonce.ChainID, Fwss: a.FWSS,
		Payer: a.AddNonce.Payer, Payee: a.Payee, ClientDatasetID: a.ClientDatasetID, RequiredProfile: a.RequiredProfile})
	if errors.Is(err, pgx.ErrNoRows) {
		return pgtype.UUID{}, ErrConflict
	}
	return id, err
}
