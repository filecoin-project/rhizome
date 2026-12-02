// Package storage owns backend protection demand and its independent effects.
package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Interest identifies one ordered admission entry, even when it shares a CID
// with another entry. Only Protect can change after the interest is created.
type Interest struct {
	AdmissionID string
	EntryIndex  int
	PieceCID    string
	Protect     bool
}

// StagedSource is an admission-time observation of a parked copy identified
// by provider and PieceCID. Retention does not establish witness validity.
type StagedSource struct {
	PieceCID, ProviderID, RetrievalURL string
	ObservedAt, RetainedUntil          time.Time
}

// Binding identifies the single deployment against which this store protects pieces.
type Binding struct {
	// Keep the decimal string in frozen intent and authorization digest JSON.
	ChainID                            int64 `json:",string"`
	FWSS, Verifier, FilecoinPay, Payer string
}

type Store struct {
	pool *pgxpool.Pool
	q    *storagesql.Queries
}

func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool, q: storagesql.New(pool)} }

func timestamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

func normalizedBinding(b Binding) (Binding, error) {
	if b.ChainID <= 0 {
		return Binding{}, errors.New("invalid backend chain binding")
	}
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
		(chain_id, fwss, verifier, filecoin_pay, payer)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		b.ChainID, b.FWSS, b.Verifier, b.FilecoinPay, b.Payer); err != nil {
		return err
	}
	return verifyBinding(ctx, storagesql.New(tx), b)
}

// VerifyBinding fails closed when the database has no matching backend pin.
func (s *Store) VerifyBinding(ctx context.Context, b Binding) error {
	b, err := normalizedBinding(b)
	if err != nil {
		return err
	}
	return verifyBinding(ctx, s.q, b)
}

func verifyBinding(ctx context.Context, q *storagesql.Queries, b Binding) error {
	row, err := q.VerifyBinding(ctx)
	saved := Binding{ChainID: row.ChainID, FWSS: row.Fwss, Verifier: row.Verifier, FilecoinPay: row.FilecoinPay, Payer: row.Payer}
	if errors.Is(err, pgx.ErrNoRows) || err == nil && saved != b {
		return errors.New("configured backend does not match the database pin")
	}
	return err
}

// LockPieces takes the coordination locks in canonical byte order. Call it
// before recording staged sources, applying interests, or acquiring FWSS
// nonce or operation locks.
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
	if err := storagesql.New(tx).EnsurePieces(ctx, keys); err != nil {
		return err
	}
	return lockPieces(ctx, tx, keys)
}

// The binary form is used for preexisting placement/operation references.
func lockPieces(ctx context.Context, tx pgx.Tx, keys [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	return storagesql.New(tx).LockPieces(ctx, keys)
}

func duePiece(ctx context.Context, tx pgx.Tx, key []byte) error {
	return storagesql.New(tx).WakePiece(ctx, key)
}

// RecordStagedSources records attributed parking observations under the piece
// locks and wakes reconciliation atomically when an observation changes a source.
func (s *Store) RecordStagedSources(ctx context.Context, tx pgx.Tx, sources []StagedSource) error {
	for _, source := range sources {
		piece, err := piececid.ParseText(source.PieceCID)
		if err != nil {
			return err
		}
		if source.ProviderID == "" || !validURL(source.RetrievalURL) || source.ObservedAt.IsZero() || !source.RetainedUntil.After(source.ObservedAt) {
			return errors.New("staged source requires provider, retrieval URL, and retention evidence")
		}
		changed, err := saveSource(ctx, tx, piece.Bytes, source.ProviderID, "", source.RetrievalURL, source.ObservedAt, source.RetainedUntil)
		if err != nil {
			return err
		}
		if changed {
			if err := duePiece(ctx, tx, piece.Bytes); err != nil {
				return err
			}
		}
	}
	return nil
}

// ApplyInterests applies already-validated entry decisions under their piece
// locks. Parking observations are independent of entry demand.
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
	q := storagesql.New(tx)
	entryIndex := int64(change.EntryIndex)
	existing, err := q.ReadInterest(ctx, storagesql.ReadInterestParams{AdmissionID: change.AdmissionID, EntryIndex: entryIndex})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if !change.Protect {
			return errors.New("new interest requires demand")
		}
		if err := q.AddInterest(ctx, storagesql.AddInterestParams{AdmissionID: change.AdmissionID, EntryIndex: entryIndex, PieceCid: key}); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if !bytes.Equal(existing.PieceCid, key) {
			return errors.New("interest piece identity is immutable")
		}
		if existing.Protect == change.Protect {
			return nil
		}
		if err := q.UpdateInterest(ctx, storagesql.UpdateInterestParams{AdmissionID: change.AdmissionID, EntryIndex: entryIndex, Protect: change.Protect}); err != nil {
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

func saveSource(ctx context.Context, tx pgx.Tx, cid []byte, provider, ref, retrieval string, observed, retained time.Time) (bool, error) {
	// Older evidence cannot replace a newer route or revive a lost copy.
	// Equal evidence may extend a live guarantee without changing its route.
	// A fresh observation after loss starts a new retention guarantee.
	n, err := storagesql.New(tx).SaveSource(ctx, storagesql.SaveSourceParams{
		PieceCid: cid, ProviderID: provider, Reference: ref, RetrievalUrl: retrieval,
		ObservedAt: timestamp(observed), RetainedUntil: timestamp(retained),
	})
	return n != 0, err
}

const witnessSourceLimit = 8

// WitnessSources returns candidate routes, not proof of witness readiness. The
// caller must authorize the PieceCID against the applicable client membership
// and verify witnesses from any route it uses.
func (w *Worker) WitnessSources(ctx context.Context, pieceCID string) ([]string, error) {
	piece, err := piececid.ParseText(pieceCID)
	if err != nil {
		return nil, err
	}
	return w.store.q.WitnessRoutes(ctx, storagesql.WitnessRoutesParams{
		PieceCid: piece.Bytes, PieceText: piece.String(),
		RouteProviders: w.routeProviders, RouteBases: w.routeBases, RouteLimit: witnessSourceLimit,
	})
}

// Progress reports current exact placement work by distinct provider. Physical
// sources alone and canceled placements never count as protection.
type Progress struct {
	EstablishedProviders []string `json:"establishedProviders"`
	PlannedProviders     []string `json:"plannedProviders"`
}

func (w *Worker) Progress(ctx context.Context, cid string) (Progress, error) {
	piece, err := piececid.ParseText(cid)
	if err != nil {
		return Progress{}, err
	}
	rows, err := w.store.q.ProviderCoverage(ctx, storagesql.ProviderCoverageParams{
		PieceCid: piece.Bytes, EligibleProviders: w.eligibleIDs(),
	})
	if err != nil {
		return Progress{}, err
	}
	p := Progress{EstablishedProviders: []string{}, PlannedProviders: []string{}}
	for _, row := range rows {
		if row.Established {
			p.EstablishedProviders = append(p.EstablishedProviders, row.ProviderID)
		} else {
			p.PlannedProviders = append(p.PlannedProviders, row.ProviderID)
		}
	}
	slices.Sort(p.EstablishedProviders)
	slices.Sort(p.PlannedProviders)
	return p, nil
}
