package clientservice

import (
	"context"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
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

func (s *Store) MembershipForDataset(ctx context.Context, chainID int64, incarnation DatasetIncarnation, piece uint64) (Membership, error) {
	rows, err := s.q.MembershipForDataset(ctx, admission.MembershipForDatasetParams{
		ChainID: chainID, DatasetRef: incarnation.DatasetID, DatasetID: incarnation.VerifierDatasetID, Piece: piece,
		CreationRevision: incarnation.CreationInclusionRevision, CreationBlock: incarnation.CreationBlock,
		CreationHash: incarnation.CreationHash, CreationTx: incarnation.CreationTx,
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
	cid, err := piececid.ParseBinary(row.PieceCid)
	if err != nil {
		return Membership{}, err
	}
	return Membership{PieceCID: cid.String(), AdmissionID: row.AdmissionID.String(), EntryIndex: int(row.EntryIndex),
		InclusionRevision: row.InclusionRevision, FWSS: row.Fwss}, nil
}
