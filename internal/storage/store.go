// Package storage owns backend protection demand and its independent effects.
package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Interest identifies one ordered admission entry, even when it shares a CID
// with another entry. Only Protect can change after the interest is created.
type Interest struct {
	AdmissionID   string
	EntryIndex    int
	PieceCID      string
	ProviderID    string
	RetrievalURL  string
	ObservedAt    time.Time
	RetainedUntil time.Time
	Protect       bool
}

// Binding identifies the single deployment against which this store protects pieces.
type Binding struct {
	ChainID, Genesis, FWSS, Verifier, FilecoinPay, Payer string
}

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

func normalizedBinding(b Binding) (Binding, error) {
	id, ok := new(big.Int).SetString(b.ChainID, 10)
	if !ok || id.Sign() <= 0 || id.BitLen() > 256 || !validHash(b.Genesis) {
		return Binding{}, errors.New("invalid backend chain binding")
	}
	b.ChainID, b.Genesis = id.String(), strings.ToLower(b.Genesis)
	for _, field := range []*string{&b.FWSS, &b.Verifier, &b.FilecoinPay, &b.Payer} {
		if !common.IsHexAddress(*field) || common.HexToAddress(*field) == (common.Address{}) {
			return Binding{}, errors.New("invalid backend contract or payer address")
		}
		*field = strings.ToLower(common.HexToAddress(*field).Hex())
	}
	return b, nil
}

func validHash(text string) bool {
	var hash common.Hash
	if len(text) != 2+2*len(hash) || !strings.HasPrefix(text, "0x") {
		return false
	}
	_, err := hex.Decode(hash[:], []byte(text[2:]))
	return err == nil && hash != (common.Hash{})
}

// InstallBinding is for explicit database initialization, not startup. It
// never overwrites an existing pin.
func (s *Store) InstallBinding(ctx context.Context, tx pgx.Tx, b Binding) error {
	b, err := normalizedBinding(b)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_backend_binding
		(chain_id, genesis, fwss, verifier, filecoin_pay, payer)
		VALUES ($1::text::uint256, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
		b.ChainID, b.Genesis, b.FWSS, b.Verifier, b.FilecoinPay, b.Payer); err != nil {
		return err
	}
	return verifyBinding(ctx, tx, b)
}

// VerifyBinding fails closed when the database has no matching backend pin.
func (s *Store) VerifyBinding(ctx context.Context, b Binding) error {
	b, err := normalizedBinding(b)
	if err != nil {
		return err
	}
	return verifyBinding(ctx, s.pool, b)
}

func verifyBinding(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, b Binding) error {
	var saved Binding
	err := db.QueryRow(ctx, `SELECT chain_id::text, genesis, fwss, verifier, filecoin_pay, payer
		FROM storage_backend_binding WHERE singleton`).Scan(&saved.ChainID, &saved.Genesis, &saved.FWSS, &saved.Verifier, &saved.FilecoinPay, &saved.Payer)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && saved != b {
		return errors.New("configured backend does not match the database pin")
	}
	return err
}

// LockPieces takes the coordination locks in canonical byte order. Call it
// before ApplyInterests and before acquiring FWSS nonce or operation locks.
func (s *Store) LockPieces(ctx context.Context, tx pgx.Tx, cids []string) error {
	keys := make([][]byte, 0, len(cids))
	for _, cid := range cids {
		piece, err := piececid.ParseText(cid)
		if err != nil {
			return err
		}
		keys = append(keys, piece.Bytes)
	}
	if len(keys) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_pieces (piece_cid)
		SELECT DISTINCT cid FROM unnest($1::bytea[]) AS t(cid) ORDER BY cid ON CONFLICT DO NOTHING`, keys); err != nil {
		return err
	}
	return lockPieces(ctx, tx, keys)
}

// The binary form is used for preexisting placement/operation references.
func lockPieces(ctx context.Context, tx pgx.Tx, keys [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT piece_cid FROM storage_pieces WHERE piece_cid = ANY($1::bytea[])
		ORDER BY piece_cid FOR UPDATE`, keys)
	return err
}

func duePiece(ctx context.Context, tx pgx.Tx, key []byte) error {
	_, err := tx.Exec(ctx, `UPDATE storage_pieces SET plan_after = LEAST(plan_after, statement_timestamp()) WHERE piece_cid = $1`, key)
	return err
}

// ApplyInterests applies already-validated entry decisions under their piece
// locks. Omit all source fields in a release/restoration if they are unchanged.
func (s *Store) ApplyInterests(ctx context.Context, tx pgx.Tx, changes []Interest) error {
	for _, change := range changes {
		piece, err := piececid.ParseText(change.PieceCID)
		if err != nil {
			return err
		}
		if err := applyInterest(ctx, tx, piece.Bytes, change); err != nil {
			return fmt.Errorf("apply interest %s/%d: %w", change.AdmissionID, change.EntryIndex, err)
		}
	}
	return nil
}

func applyInterest(ctx context.Context, tx pgx.Tx, key []byte, change Interest) error {
	var existingKey []byte
	var saved Interest
	err := tx.QueryRow(ctx, `SELECT piece_cid, provider_id, retrieval_url, observed_at, retained_until, protect
		FROM storage_interests WHERE admission_id = $1::text::uuid AND entry_index = $2`,
		change.AdmissionID, change.EntryIndex).Scan(&existingKey, &saved.ProviderID, &saved.RetrievalURL, &saved.ObservedAt, &saved.RetainedUntil, &saved.Protect)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if !change.Protect || change.ProviderID == "" || !validURL(change.RetrievalURL) || change.ObservedAt.IsZero() || !change.RetainedUntil.After(change.ObservedAt) {
			return errors.New("new interest requires demand and attributed parked-source evidence")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO storage_interests
			(admission_id, entry_index, piece_cid, provider_id, retrieval_url, observed_at, retained_until, protect)
			VALUES ($1::text::uuid, $2, $3, $4, $5, $6, $7, true)`, change.AdmissionID, change.EntryIndex,
			key, change.ProviderID, change.RetrievalURL, change.ObservedAt, change.RetainedUntil); err != nil {
			return err
		}
		if _, err := saveSource(ctx, tx, key, change.ProviderID, "", change.RetrievalURL, change.ObservedAt, change.RetainedUntil); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		omitted := change.ProviderID == "" && change.RetrievalURL == "" && change.ObservedAt.IsZero() && change.RetainedUntil.IsZero()
		if !bytes.Equal(existingKey, key) || !omitted && (change.ProviderID != saved.ProviderID || change.RetrievalURL != saved.RetrievalURL ||
			!change.ObservedAt.Truncate(time.Microsecond).Equal(saved.ObservedAt) || !change.RetainedUntil.Truncate(time.Microsecond).Equal(saved.RetainedUntil)) {
			return errors.New("interest source and piece identity are immutable")
		}
		if saved.Protect == change.Protect {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_interests SET protect = $3 WHERE admission_id = $1::text::uuid AND entry_index = $2`,
			change.AdmissionID, change.EntryIndex, change.Protect); err != nil {
			return err
		}
	}
	return duePiece(ctx, tx, key)
}

func validURL(text string) bool {
	u, err := url.Parse(text)
	return err == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(text, "#")
}

func saveSource(ctx context.Context, tx pgx.Tx, cid []byte, provider, ref, retrieval string, observed, retained time.Time) (string, error) {
	// Later successful observations may reuse the source; an older observation
	// cannot overwrite newer guarantees or resurrect an explicitly lost copy.
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO storage_staged_sources AS s
		(piece_cid, provider_id, reference, retrieval_url, observed_at, retained_until)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (piece_cid, provider_id, reference) DO UPDATE
		SET retrieval_url = EXCLUDED.retrieval_url, observed_at = EXCLUDED.observed_at,
		    retained_until = CASE WHEN s.unavailable_at IS NULL THEN GREATEST(s.retained_until, EXCLUDED.retained_until) ELSE EXCLUDED.retained_until END,
		    unavailable_at = NULL
		WHERE s.observed_at <= EXCLUDED.observed_at AND (s.unavailable_at IS NULL OR s.unavailable_at < EXCLUDED.observed_at)
		RETURNING id::text`, cid, provider, ref, retrieval, observed, retained).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT id::text FROM storage_staged_sources WHERE piece_cid = $1 AND provider_id = $2 AND reference = $3`,
			cid, provider, ref).Scan(&id)
	}
	return id, err
}

// Progress reports current exact placement work by distinct provider. Physical
// sources alone and canceled placements never count as protection.
type Progress struct {
	EstablishedProviders []string `json:"establishedProviders"`
	PlannedProviders     []string `json:"plannedProviders"`
}

func (s *Store) Progress(ctx context.Context, cid string) (Progress, error) {
	piece, err := piececid.ParseText(cid)
	if err != nil {
		return Progress{}, err
	}
	rows, err := s.pool.Query(ctx, `SELECT provider_id, bool_or(state = 'committed') FROM storage_placements
		WHERE piece_cid = $1 AND state IN ('waiting', 'ready', 'frozen', 'committed') GROUP BY provider_id`, piece.Bytes)
	if err != nil {
		return Progress{}, err
	}
	defer rows.Close()
	p := Progress{EstablishedProviders: []string{}, PlannedProviders: []string{}}
	for rows.Next() {
		var id string
		var established bool
		if err := rows.Scan(&id, &established); err != nil {
			return Progress{}, err
		}
		if established {
			p.EstablishedProviders = append(p.EstablishedProviders, id)
		} else {
			p.PlannedProviders = append(p.PlannedProviders, id)
		}
	}
	slices.Sort(p.EstablishedProviders)
	slices.Sort(p.PlannedProviders)
	return p, rows.Err()
}
