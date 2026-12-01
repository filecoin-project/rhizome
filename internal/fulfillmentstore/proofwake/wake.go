// Package proofwake exposes Proving's transaction outcome wake.
package proofwake

import (
	"context"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/db/fulfillment"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const Module = "proving"

// Wake makes the dataset due and identifies the request to reconcile without
// locking action or dataset state. Distinct actions retain distinct hints.
func Wake(ctx context.Context, tx pgx.Tx, datasetID, actionID pgtype.UUID) error {
	q := fulfillment.New(tx)
	n, err := q.WakeDataset(ctx, datasetID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unregistered proving wake: %s", datasetID.String())
	}
	return q.AddOutcomeHint(ctx, fulfillment.AddOutcomeHintParams{DatasetID: datasetID, ActionID: actionID})
}
