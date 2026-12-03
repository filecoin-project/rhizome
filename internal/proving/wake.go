package proving

import (
	"context"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/proving/internal/proofsql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// RegisterDataset creates a work row for a Client dataset in its acceptance
// transaction. Later admissions do not reschedule an existing claim.
func RegisterDataset(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID, chainID int64) error {
	return proofsql.New(tx).RegisterDataset(ctx, proofsql.RegisterDatasetParams{DatasetID: datasetID, ChainID: chainID})
}

// WakeDataset updates scheduling without taking the Client dataset lock.
func WakeDataset(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID) error {
	q := proofsql.New(tx)
	n, err := q.WakeDataset(ctx, datasetID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unregistered proving wake: %s", datasetID.String())
	}
	return nil
}
