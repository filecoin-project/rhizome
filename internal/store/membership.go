package store

import (
	"context"
	"errors"
	"strings"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/admission"
	"github.com/jackc/pgx/v5"
)

// ProviderID identifies an upload provider independently of its endpoints.
type ProviderID string

// ProviderRoute retains the configured PDP and direct retrieval endpoints
// that were selected at upload preflight.
type ProviderRoute struct {
	ServiceURL   string
	RetrievalURL string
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

func (s *Store) Membership(ctx context.Context, dataset, piece uint64) (Membership, error) {
	row, err := s.q.Membership(ctx, admission.MembershipParams{
		Dataset: db.NumericFromUint64(dataset), Piece: db.NumericFromUint64(piece),
	})
	return Membership{
		PieceCID: row.PieceCid, ProviderID: ProviderID(row.ProviderID),
		Route: ProviderRoute{ServiceURL: row.ServiceUrl, RetrievalURL: row.RetrievalUrl},
	}, notFound(err)
}

// NextProvingDataset discovers current datasets in bounded, cyclic key order.
// The cursor is only a scan hint; every dataset remains discoverable on takeover.
func (s *Store) NextProvingDataset(ctx context.Context, providerID ProviderID, after uint64) (uint64, error) {
	params := admission.NextProvingDatasetParams{AfterDataset: db.NumericFromUint64(after), ProviderID: string(providerID)}
	id, err := s.q.NextProvingDataset(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) && after != 0 {
		params.AfterDataset = db.NumericFromUint64(0)
		id, err = s.q.NextProvingDataset(ctx, params)
	}
	if err != nil {
		return 0, notFound(err)
	}
	return db.NumericToUint64(id)
}

// NextSourcePiece finds the next distinct accepted piece attributed to this
// configured Upload SP. Start fulfillment before client receipt application;
// accepted intent stays discoverable across restarts. A conclusive revert is
// not new backend work. Already-issued operations reconcile independently.
func (s *Store) NextSourcePiece(ctx context.Context, providerID ProviderID, after string) (string, error) {
	params := admission.NextSourcePieceParams{ProviderID: string(providerID), AfterPiece: after}
	cid, err := s.q.NextSourcePiece(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) && after != "" {
		params.AfterPiece = ""
		cid, err = s.q.NextSourcePiece(ctx, params)
	}
	return cid, notFound(err)
}
