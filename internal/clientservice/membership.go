package clientservice

import (
	"context"
	"errors"
	"strings"

	"github.com/filecoin-project/rhizome/internal/clientservice/internal/admission"
	"github.com/jackc/pgx/v5"
)

// ProviderID identifies an upload provider independently of its endpoints.
type ProviderID string

// ProviderRoute retains the configured PDP and direct retrieval endpoints
// that were selected at upload preflight.
type ProviderRoute struct {
	ServiceURL   string
	RetrievalURL string
	CreationURL  string
}

func (r ProviderRoute) PieceURL(cid string) string {
	return strings.TrimRight(r.RetrievalURL, "/") + "/" + cid
}

// Membership is the currently applied client-facing inclusion, not a backend
// placement. The verifier remains authoritative for the challenged PieceCID.
type Membership struct {
	PieceCID   string
	ProviderID ProviderID
	Route      ProviderRoute
}

func (s *Store) Membership(ctx context.Context, chainID int64, dataset, piece uint64) (Membership, error) {
	row, err := s.q.Membership(ctx, admission.MembershipParams{
		ChainID: chainID, Dataset: dataset, Piece: piece,
	})
	return Membership{
		PieceCID: row.PieceCid, ProviderID: ProviderID(row.ProviderID),
		Route: ProviderRoute{ServiceURL: row.ServiceUrl, RetrievalURL: row.RetrievalUrl, CreationURL: row.CreationUrl},
	}, notFound(err)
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
