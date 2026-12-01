package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	protectionTarget = 3
	batchLimit       = 32
	workLease        = 45 * time.Second
	workDeadline     = 35 * time.Second
	idlePoll         = 250 * time.Millisecond
	retryDelay       = 15 * time.Second
	checkInclusion   = 30 * time.Second
	planRetry        = time.Minute
	readyMargin      = 30 * time.Second
	secondCopyWindow = 5 * time.Second
	thirdCopyWindow  = 20 * time.Second
	refreshMargin    = 10 * time.Minute
	refreshFor       = 2 * time.Hour
)

// Operations executes exact provider effects and observes their attributed
// outcomes. Pull and Refresh may replay the same stable identity and exact
// request. Prepare signs but does not issue the backend operation. Submit
// sends the persisted request unchanged; for an addition, its separate anchor
// is current finalized creation evidence for the same dataset. Observe must
// correlate canonical receipt and nonce evidence; a nil inclusion alone never
// proves a reorg.
type Operations interface {
	Pull(context.Context, PullRequest) (PullResult, error)
	Refresh(context.Context, RefreshRequest) (RefreshResult, error)
	Prepare(context.Context, Intent) ([]byte, error)
	Submit(ctx context.Context, request []byte, creation *Inclusion) (string, error)
	Observe(ctx context.Context, request []byte, originalHash string, previous *Inclusion) (Observation, error)
}

type Provider struct {
	ID           string
	Operations   Operations
	Ineligible   bool   // Retain the adapter for existing work; exclude new destinations.
	RetrievalURL string // Trusted base, without a PieceCID appended.
	Scope        string // Exact operator-bound service and payee identity, stable across retries.
}

type Config struct {
	Binding   Binding
	Providers []Provider
	// ClaimFWSS claims the nonce in the shared owner API, in the same local
	// transaction as the frozen unsigned intent. It must not perform I/O.
	ClaimFWSS func(ctx context.Context, tx pgx.Tx, id string, nonce uint64, pieces []string, digest []byte) error
	Logger    *slog.Logger
}

type PullRequest struct {
	ID, SourceProviderID, SourceURL, DestinationProviderID, PieceCID string
	DestinationScope                                                 string
	ByteLimit                                                        uint64
}

type PullResult struct {
	PieceCID, StagingReference, RetrievalURL string
	RetainedUntil                            time.Time
	DefinitiveFailure                        bool
}

type RefreshRequest struct {
	ID, ProviderID, PieceCID, StagingReference string
	RetainUntil                                time.Time
}

type RefreshResult struct {
	RetainedUntil     time.Time
	DefinitiveFailure bool
}

// Intent freezes the unsigned authorization. Creation is nil for standalone
// dataset creation; for an addition it identifies the exact finalized dataset.
type Intent struct {
	ID, ProviderID, ProviderScope string
	Binding                       Binding
	Nonce                         uint64
	Creation                      *Inclusion
	PieceCIDs                     []string
}

type Inclusion struct {
	TxHash, BlockHash                       string
	BlockNumber, DataSetID, ClientDataSetID uint64
	PieceIDs                                []uint64
	Success, Finalized, ProviderTracked     bool
}

type Observation struct {
	Inclusion *Inclusion
	// Retryable is positive provider evidence that the frozen request may be retried.
	Retryable bool
	// Orphaned is positive evidence that the previous inclusion is noncanonical.
	Orphaned bool
	// DefinitiveFailure means the authorization cannot succeed in the future.
	// An EVM revert without successful nonce consumption is not enough.
	DefinitiveFailure bool
}

var errLostClaim = errors.New("storage I/O lease lost")

type Worker struct {
	store          *Store
	binding        Binding
	providers      map[string]Provider
	eligible       []string
	eligibleScopes []string
	claimFWSS      func(context.Context, pgx.Tx, string, uint64, []string, []byte) error
	logger         *slog.Logger
}

func NewWorker(s *Store, cfg Config) (*Worker, error) {
	binding, err := normalizedBinding(cfg.Binding)
	if err != nil {
		return nil, err
	}
	if cfg.ClaimFWSS == nil {
		return nil, errors.New("storage needs the shared FWSS nonce claim API")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{store: s, binding: binding, claimFWSS: cfg.ClaimFWSS, logger: logger,
		providers: make(map[string]Provider, len(cfg.Providers)),
		eligible:  make([]string, 0, len(cfg.Providers))}
	for _, p := range cfg.Providers {
		if p.ID == "" || p.Operations == nil || w.providers[p.ID].Operations != nil {
			return nil, fmt.Errorf("invalid or duplicate storage provider %q", p.ID)
		}
		if p.RetrievalURL != "" && !validURL(p.RetrievalURL) {
			return nil, fmt.Errorf("invalid retrieval route for storage provider %q", p.ID)
		}
		w.providers[p.ID] = p
		if !p.Ineligible {
			w.eligible = append(w.eligible, p.ID)
		}
	}
	slices.Sort(w.eligible)
	w.eligibleScopes = make([]string, len(w.eligible))
	for i, id := range w.eligible {
		w.eligibleScopes[i] = w.providers[id].Scope
	}
	return w, nil
}

// Run stops starting work at claimCtx cancellation. SQL planning and freezing
// run independently of the single leased I/O slot. An already claimed pass
// drains under drainCtx; unfinished work recovers by lease expiry.
func (w *Worker) Run(claimCtx, drainCtx context.Context) error {
	if err := w.store.VerifyBinding(claimCtx, w.binding); err != nil {
		return err
	}
	ioDone := make(chan struct{})
	go func() {
		defer close(ioDone)
		w.runIO(claimCtx, drainCtx)
	}()
	w.runPlanning(claimCtx)
	<-ioDone
	return nil
}

func (w *Worker) runPlanning(claimCtx context.Context) {
	idle := time.NewTicker(idlePoll)
	defer idle.Stop()
	for claimCtx.Err() == nil {
		ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
		planned, planErr := w.planOne(ctx)
		cancel()
		if claimCtx.Err() != nil {
			return
		}
		ctx, cancel = context.WithTimeout(claimCtx, 2*time.Second)
		frozen, freezeErr := w.freezeOne(ctx)
		cancel()
		if err := errors.Join(planErr, freezeErr); err != nil {
			if claimCtx.Err() == nil {
				w.logger.Warn("storage planning remains due", "error_class", fmt.Sprintf("%T", err))
			}
		} else if planned || frozen {
			continue
		}
		select {
		case <-claimCtx.Done():
			return
		case <-idle.C:
		}
	}
}

func (w *Worker) runIO(claimCtx, drainCtx context.Context) {
	idle := time.NewTicker(idlePoll)
	defer idle.Stop()
	for claimCtx.Err() == nil {
		ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
		claim, err := w.store.claimIO(ctx)
		cancel()
		if err == nil {
			w.advanceClaim(drainCtx, claim)
			continue
		}
		if claimCtx.Err() == nil && !errors.Is(err, pgx.ErrNoRows) {
			w.logger.Warn("storage claim failed", "error_class", fmt.Sprintf("%T", err))
		}
		select {
		case <-claimCtx.Done():
			return
		case <-idle.C:
		}
	}
}

func (w *Worker) advanceClaim(drainCtx context.Context, claim ioClaim) {
	ctx, cancel := context.WithTimeout(drainCtx, workDeadline)
	var err error
	switch claim.kind {
	case "pull":
		err = w.advancePull(ctx, claim)
	case "refresh":
		err = w.advanceRefresh(ctx, claim)
	case "backend":
		err = w.advanceBackend(ctx, claim)
	}
	cancel()
	if err == nil || errors.Is(err, errLostClaim) || drainCtx.Err() != nil {
		return
	}
	w.logger.Warn("storage operation remains due", "operation_id", claim.id, "kind", claim.kind, "error_class", fmt.Sprintf("%T", err))
	ctx, cancel = context.WithTimeout(drainCtx, 2*time.Second)
	defer cancel()
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		return finishIO(ctx, tx, claim, retryDelay)
	}); err != nil && !errors.Is(err, errLostClaim) {
		w.logger.Warn("storage operation will recover after lease expiry", "operation_id", claim.id, "error_class", fmt.Sprintf("%T", err))
	}
}

func (w *Worker) provider(id string) (Provider, error) {
	if p := w.providers[id]; p.Operations != nil {
		return p, nil
	}
	return Provider{}, fmt.Errorf("storage provider %q has no configured operations", id)
}

type ioClaim struct {
	id, kind   string
	generation int64
}

func (s *Store) claimIO(ctx context.Context) (ioClaim, error) {
	var c ioClaim
	err := s.pool.QueryRow(ctx, `WITH next AS (
		SELECT id FROM storage_io WHERE format = 1 AND claim_at <= statement_timestamp()
		ORDER BY claim_at, id LIMIT 1 FOR UPDATE SKIP LOCKED
	)
	UPDATE storage_io AS w SET generation = generation + 1,
		lease_until = clock_timestamp() + $1::bigint * interval '1 millisecond',
		due_at = CASE WHEN due_at > statement_timestamp() THEN due_at END
	FROM next WHERE w.id = next.id RETURNING w.id::text, w.kind, w.generation`, workLease.Milliseconds()).Scan(&c.id, &c.kind, &c.generation)
	return c, err
}

func queueIO(ctx context.Context, tx pgx.Tx, id, kind string) error {
	_, err := tx.Exec(ctx, `INSERT INTO storage_io (id, kind) VALUES ($1::text::uuid, $2)`, id, kind)
	return err
}

func fenceIO(ctx context.Context, tx pgx.Tx, c ioClaim) error {
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT generation FROM storage_io WHERE id = $1::text::uuid FOR UPDATE`, c.id).Scan(&generation); err != nil {
		return err
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT coalesce(lease_until > clock_timestamp(), false) FROM storage_io WHERE id = $1::text::uuid`, c.id).Scan(&live); err != nil {
		return err
	}
	if generation != c.generation || !live {
		return errLostClaim
	}
	return nil
}

// A negative delay retires the scheduled pass; an independent pending wake,
// if any, is preserved. The fence is rechecked just before the local commit.
func finishIO(ctx context.Context, tx pgx.Tx, c ioClaim, delay time.Duration) error {
	if err := fenceIO(ctx, tx, c); err != nil {
		return err
	}
	delayMS := int64(-1)
	if delay >= 0 {
		delayMS = delay.Milliseconds()
	}
	_, err := tx.Exec(ctx, `UPDATE storage_io SET lease_until = NULL,
		due_at = LEAST(due_at, CASE WHEN $2::bigint >= 0 THEN clock_timestamp() + $2 * interval '1 millisecond' END)
		WHERE id = $1::text::uuid`, c.id, delayMS)
	return err
}

func newID(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	return id, err
}
