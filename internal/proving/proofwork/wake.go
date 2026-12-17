// Package proofwork exposes Proving's scheduling write to outcome publishers.
package proofwork

import (
	"context"

	"github.com/filecoin-project/rhizome/internal/proving/internal/proofsql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// WakeDataset makes a Client dataset due in the outcome transaction.
func WakeDataset(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID, chainID int64) error {
	return proofsql.New(tx).WakeDataset(ctx, proofsql.WakeDatasetParams{DatasetID: datasetID, ChainID: chainID})
}
