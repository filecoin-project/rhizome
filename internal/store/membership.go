package store

import (
	"context"
	"errors"
	"strconv"
	"strings"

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
	var m Membership
	err := s.pool.QueryRow(ctx, `SELECT e.piece_cid, u.provider_id, u.service_url, u.retrieval_url
		FROM rhizome_admissions a
		JOIN rhizome_receipts r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
		JOIN rhizome_entries e ON e.admission_id = a.id
		JOIN rhizome_uploads u ON u.id = e.upload_id
		WHERE r.success AND r.dataset_id = $1::text::numeric AND r.piece_ids[e.entry_index + 1] = $2
		ORDER BY a.id LIMIT 1`, strconv.FormatUint(dataset, 10), strconv.FormatUint(piece, 10)).
		Scan(&m.PieceCID, &m.ProviderID, &m.Route.ServiceURL, &m.Route.RetrievalURL)
	return m, notFound(err)
}

// NextProvingDataset discovers current datasets in bounded, cyclic key order.
// The cursor is only a scan hint; every dataset remains discoverable on takeover.
func (s *Store) NextProvingDataset(ctx context.Context, providerID ProviderID, after uint64) (uint64, error) {
	const next = `SELECT r.dataset_id::text
		FROM rhizome_admissions a
		JOIN rhizome_receipts r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
		WHERE r.success AND r.dataset_id > $1::text::numeric
		  AND EXISTS (SELECT 1 FROM rhizome_entries e JOIN rhizome_uploads u ON u.id = e.upload_id
		              WHERE e.admission_id = a.id AND u.provider_id = $2)
		ORDER BY r.dataset_id LIMIT 1`
	var id string
	err := s.pool.QueryRow(ctx, next, strconv.FormatUint(after, 10), providerID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) && after != 0 {
		err = s.pool.QueryRow(ctx, next, "0", providerID).Scan(&id)
	}
	if err != nil {
		return 0, notFound(err)
	}
	return strconv.ParseUint(id, 10, 64)
}

// NextSourcePiece finds the next distinct accepted piece attributed to this
// configured Upload SP. Start fulfillment before client receipt application;
// accepted intent stays discoverable across restarts. A conclusive revert is
// not new backend work. Already-issued operations reconcile independently.
func (s *Store) NextSourcePiece(ctx context.Context, providerID ProviderID, after string) (string, error) {
	const next = `SELECT e.piece_cid FROM rhizome_entries e
		JOIN rhizome_uploads u ON u.id = e.upload_id
		JOIN rhizome_admissions a ON a.id = e.admission_id
		WHERE u.provider_id = $1 AND e.piece_cid > $2 AND a.state <> 'reverted'
		ORDER BY e.piece_cid LIMIT 1`
	var cid string
	err := s.pool.QueryRow(ctx, next, providerID, after).Scan(&cid)
	if errors.Is(err, pgx.ErrNoRows) && after != "" {
		err = s.pool.QueryRow(ctx, next, providerID, "").Scan(&cid)
	}
	return cid, notFound(err)
}
