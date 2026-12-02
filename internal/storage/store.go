// Package storage owns protection planning, sources, placements, and independent backend effects.
package storage

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrStagedSourceUnavailable means acceptance must retry with fresh source evidence.
var ErrStagedSourceUnavailable = errors.New("staged source no longer qualifies")

const (
	PublicSource     = "public"
	RestrictedSource = "restricted"
)

// StagedSource is an attributed observation of an exact parked copy. An empty
// Reference identifies a direct upload by PieceCID at that provider and access binding.
type StagedSource struct {
	PieceCID, ProviderID, ProviderScope, Reference, RetrievalURL string
	AccessMode, AccessScope                                     string
	ObservedAt, RetainedUntil                                   time.Time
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

// LockProtection creates and locks work for one profile in canonical CID order.
// Call before mutating Client demand, locking sources, or claiming FWSS nonces.
func (s *Store) LockProtection(ctx context.Context, tx pgx.Tx, cids []string, profile string) error {
	keys, err := protectionKeys(cids)
	if err != nil || len(keys) == 0 {
		return err
	}
	if err := storagesql.New(tx).EnsureProtectionWork(ctx, storagesql.EnsureProtectionWorkParams{
		PieceCids: keys, RequiredProfile: profile,
	}); err != nil {
		return err
	}
	return lockProtection(ctx, tx, keys, profile)
}

// WakeProtection schedules the already locked work in the caller's transaction.
func (s *Store) WakeProtection(ctx context.Context, tx pgx.Tx, cids []string, profile string) error {
	keys, err := protectionKeys(cids)
	if err != nil || len(keys) == 0 {
		return err
	}
	return wakeProtectionKeys(ctx, tx, keys, profile)
}

func protectionKeys(cids []string) ([][]byte, error) {
	keys := make([][]byte, 0, len(cids))
	for _, cid := range cids {
		piece, err := piececid.ParseText(cid)
		if err != nil {
			return nil, err
		}
		keys = append(keys, piece.Bytes)
	}
	return keys, nil
}

// The binary form is used for preexisting placement/operation references.
func lockProtection(ctx context.Context, tx pgx.Tx, keys [][]byte, profile string) error {
	if len(keys) == 0 {
		return nil
	}
	return storagesql.New(tx).LockProtectionWork(ctx, storagesql.LockProtectionWorkParams{
		PieceCids: keys, RequiredProfile: profile,
	})
}

func wakeProtection(ctx context.Context, tx pgx.Tx, key []byte, profile string) error {
	return wakeProtectionKeys(ctx, tx, [][]byte{key}, profile)
}

func wakeProtectionKeys(ctx context.Context, tx pgx.Tx, keys [][]byte, profile string) error {
	return storagesql.New(tx).WakeProtectionWork(ctx, storagesql.WakeProtectionWorkParams{
		PieceCids: keys, RequiredProfile: profile,
	})
}

// RecordStagedSources durably publishes observations and any resulting source wakes.
func (s *Store) RecordStagedSources(ctx context.Context, tx pgx.Tx, sources []StagedSource) error {
	return recordStagedSources(ctx, tx, sources, nil)
}

// AcceptStagedSources merges observations under the exact source locks and
// checks the current guarantee before Client publishes demand in the same transaction.
func (s *Store) AcceptStagedSources(ctx context.Context, tx pgx.Tx, sources []StagedSource, minimumRetainedUntil time.Time) error {
	return recordStagedSources(ctx, tx, sources, &minimumRetainedUntil)
}

func recordStagedSources(ctx context.Context, tx pgx.Tx, sources []StagedSource, minimum *time.Time) error {
	type observedSource struct {
		cid []byte
		StagedSource
	}
	ordered := make([]observedSource, 0, len(sources))
	for _, source := range sources {
		piece, err := piececid.ParseText(source.PieceCID)
		if err != nil {
			return err
		}
		if source.ProviderID == "" || source.ProviderScope == "" || !validURL(source.RetrievalURL) ||
			source.ObservedAt.IsZero() || !source.RetainedUntil.After(source.ObservedAt) ||
			!(source.AccessMode == PublicSource && source.AccessScope == "" || source.AccessMode == RestrictedSource && source.AccessScope != "") {
			return errors.New("staged source requires provider binding, read access, retrieval URL, and retention evidence")
		}
		if minimum != nil && source.AccessMode != PublicSource {
			return ErrStagedSourceUnavailable
		}
		ordered = append(ordered, observedSource{piece.Bytes, source})
	}
	// Match the exact-source order used by batch rechecks. Preserve the
	// order of equal observations; timestamps, not visit order, resolve evidence.
	slices.SortStableFunc(ordered, func(a, b observedSource) int {
		if n := bytes.Compare(a.cid, b.cid); n != 0 {
			return n
		}
		left := [...]string{a.ProviderID, a.ProviderScope, a.Reference, a.AccessMode, a.AccessScope}
		right := [...]string{b.ProviderID, b.ProviderScope, b.Reference, b.AccessMode, b.AccessScope}
		for i, value := range left {
			if n := strings.Compare(value, right[i]); n != 0 {
				return n
			}
		}
		return 0
	})
	q := storagesql.New(tx)
	for _, source := range ordered {
		if err := saveSource(ctx, q, source.cid, source.StagedSource); err != nil {
			return err
		}
	}
	if minimum == nil {
		return nil
	}
	// An upsert can discard stale evidence; HEAD does not prove retention.
	for _, source := range ordered {
		usable, err := q.LockExactSource(ctx, storagesql.LockExactSourceParams{
			PieceCid: source.cid, ProviderID: source.ProviderID, ProviderScope: source.ProviderScope,
			Reference: source.Reference, AccessMode: source.AccessMode, AccessScope: source.AccessScope,
			RetrievalUrl: source.RetrievalURL, MinRetention: timestamp(*minimum),
		})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !usable {
			return ErrStagedSourceUnavailable
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func validURL(text string) bool {
	u, err := url.Parse(text)
	return err == nil && u.Hostname() != "" && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && !strings.Contains(text, "#")
}

func saveSource(ctx context.Context, q *storagesql.Queries, cid []byte, source StagedSource) error {
	return q.SaveSource(ctx, storagesql.SaveSourceParams{
		PieceCid: cid, ProviderID: source.ProviderID, ProviderScope: source.ProviderScope, Reference: source.Reference,
		AccessMode: source.AccessMode, AccessScope: source.AccessScope, RetrievalUrl: source.RetrievalURL,
		ObservedAt: timestamp(source.ObservedAt), RetainedUntil: timestamp(source.RetainedUntil),
	})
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
		ProviderIds: w.providerIDs, ProviderScopes: w.providerScopes, RouteBases: w.routeBases, RouteLimit: witnessSourceLimit,
	})
}

// Progress reports current placement work by distinct SP using a representative
// provider name. Physical sources alone and canceled placements never count.
type Progress struct {
	EstablishedProviders []string `json:"establishedProviders"`
	PlannedProviders     []string `json:"plannedProviders"`
}

func (w *Worker) Progress(ctx context.Context, cid string) (Progress, error) {
	return w.progress(ctx, cid, placementprofile.Standard)
}

func (w *Worker) progress(ctx context.Context, cid, profile string) (Progress, error) {
	piece, err := piececid.ParseText(cid)
	if err != nil {
		return Progress{}, err
	}
	rows, err := w.store.q.ProviderCoverage(ctx, storagesql.ProviderCoverageParams{
		PieceCid: piece.Bytes, RequiredProfile: profile,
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
	return p, nil
}
