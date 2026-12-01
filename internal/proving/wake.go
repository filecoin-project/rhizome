package proving

import (
	"context"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/proving/internal/proofsql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// WakeProofOutcome makes the dataset due and identifies the action to reconcile
// without locking action or dataset state. Distinct actions retain distinct hints.
func WakeProofOutcome(ctx context.Context, tx pgx.Tx, datasetID, actionID pgtype.UUID) error {
	q := proofsql.New(tx)
	n, err := q.WakeDataset(ctx, datasetID)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("unregistered proving wake: %s", datasetID.String())
	}
	return q.AddOutcomeHint(ctx, proofsql.AddOutcomeHintParams{DatasetID: datasetID, ActionID: actionID})
}
