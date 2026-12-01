package clientservice

import (
	"context"
	"fmt"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// WakeAdmissionOutcome marks a registered admission due in the publisher's
// transaction. The publisher must hold the transaction request lock.
func WakeAdmissionOutcome(ctx context.Context, tx pgx.Tx, admissionID pgtype.UUID) error {
	n, err := admission.New(tx).WakeOutcome(ctx, admissionID)
	if err == nil && n != 1 {
		return fmt.Errorf("unregistered admission wake: %s", admissionID.String())
	}
	return err
}
