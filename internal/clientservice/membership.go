package clientservice

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/jackc/pgx/v5"
)

// ProviderID identifies an upload provider independently of its endpoints.
type ProviderID string

// Membership is the currently applied client-facing inclusion, not a backend
// placement. The verifier remains authoritative for the challenged PieceCID.
type Membership struct {
	PieceCID          string
	AdmissionID       string
	EntryIndex        int
	InclusionRevision int64
	FWSS              string
}

func (s *Store) Membership(ctx context.Context, chainID int64, dataset, piece uint64) (Membership, error) {
	rows, err := s.q.Membership(ctx, admission.MembershipParams{
		ChainID: chainID, Dataset: dataset, Piece: piece,
	})
	if err != nil {
		return Membership{}, err
	}
	// No locally applicable mapping and overlapping mappings both need a
	// later chain view. Never pick an arbitrary candidate.
	if len(rows) != 1 {
		return Membership{}, ErrNotFound
	}
	row := rows[0]
	return Membership{PieceCID: row.PieceCid, AdmissionID: row.AdmissionID.String(), EntryIndex: int(row.EntryIndex),
		InclusionRevision: row.InclusionRevision, FWSS: row.Fwss}, nil
}

// NextProvingDataset discovers current datasets in bounded, cyclic key order.
// The cursor is only a scan hint; every dataset remains discoverable on takeover.
func (s *Store) NextProvingDataset(ctx context.Context, chainID int64, fwss string, after uint64) (uint64, error) {
	deployment, err := (Deployment{ChainID: chainID, FWSS: fwss}).normalize()
	if err != nil {
		return 0, err
	}
	params := admission.NextProvingDatasetParams{AfterDataset: after, ChainID: deployment.ChainID, Fwss: deployment.FWSS}
	id, err := s.q.NextProvingDataset(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) && after != 0 {
		params.AfterDataset = 0
		id, err = s.q.NextProvingDataset(ctx, params)
	}
	if err != nil {
		return 0, notFound(err)
	}
	return id, nil
}
