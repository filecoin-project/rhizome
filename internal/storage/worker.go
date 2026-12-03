package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
)

const (
	protectionTarget = 3
	batchLimit       = 32 // Keep in sync with the storage_batches assignment constraint and overlap scan.
	workLease        = 45 * time.Second
	workDeadline     = 35 * time.Second
	idlePoll         = 250 * time.Millisecond
	retryDelay       = 15 * time.Second
	watchStatus      = 30 * time.Second
	planRetry        = time.Minute
	readyMargin      = 30 * time.Second
	refreshMargin    = 10 * time.Minute
	refreshFor       = 2 * time.Hour
	pullPlanBudget   = 10 * time.Minute
)

// Operations executes exact provider effects and observes their attributed
// outcomes. Pull and Refresh may replay the same stable identity and exact
// request. Prepare verifies the destination and signs without issuing; on
// success it returns a nonempty exact request. Submit sends that persisted
// request unchanged at most once and on success returns a valid status hash.
// Observe uses the saved provider status handle, not the chain. Unknown does
// not prove loss.
type Operations interface {
	Pull(context.Context, PullRequest) (PullResult, error)
	Refresh(context.Context, RefreshRequest) (RefreshResult, error)
	Prepare(context.Context, Intent) ([]byte, error)
	Submit(ctx context.Context, request []byte) (string, error)
	Observe(ctx context.Context, request []byte, originalHash string) (Observation, error)
}

type Provider struct {
	ID           string
	Payee        string // Verified configured backend payee; not a URL-derived identity.
	Operations   Operations
	RetrievalURL string // Trusted base, without a PieceCID appended.
}

type Config struct {
	Binding    Binding
	Providers  []Provider
	Assessment *provider.Policy
	AuditBatch func(context.Context, BatchAudit) (AuditResult, error)
	Logger     *slog.Logger
}

type PullRequest struct {
	ID, SourceURL, PieceCID string
	ByteLimit               uint64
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

// Intent identifies the unsigned authorization for a frozen backend addition.
type Intent struct {
	ID, ProviderID string
	Nonce          uint64
	Creation       *Inclusion
	PieceCIDs      []string
}

type Inclusion struct {
	TxHash, BlockHash      string
	BlockNumber, DataSetID uint64
	ClientDataSetID        uint256.Int
	Success, Finalized     bool
}

type Observation struct {
	TxHash  string // A correlated confirmation; empty if not confirmed.
	FirstID uint64 // Consecutive IDs in the frozen entry order.
	Failed  bool   // A negative provider status, not proof of no chain effect.
}

// BatchAudit identifies the exact reported assignment to check on the backend chain.
type BatchAudit struct {
	DatasetID, Nonce, FirstID uint64
	Count                     int
	NotBefore                 time.Time
	CreationBlock             uint64
	CreationHash              string
}

type AuditResult uint8

const (
	AuditUnknown AuditResult = iota
	AuditMatch
	AuditMismatch
	AuditDatasetLost
)

var errLostClaim = errors.New("storage I/O lease lost")

type Worker struct {
	store      *Store
	binding    Binding
	providers  map[string]Provider
	bindings   providerSQLBindings
	auditBatch func(context.Context, BatchAudit) (AuditResult, error)
	logger     *slog.Logger
}

// providerSQLBindings is built once from the normalized provider records.
// Each pair of columns is projected in lockstep for SQL's multi-array unnest.
type providerSQLBindings struct {
	routes struct {
		providers, bases []string
	}
	eligible struct {
		providers, payees []string
	}
}

func NewWorker(s *Store, cfg Config) (*Worker, error) {
	binding, err := normalizedBinding(cfg.Binding)
	if err != nil {
		return nil, err
	}
	if cfg.Assessment == nil {
		return nil, errors.New("storage provider assessment is required")
	}
	if cfg.AuditBatch == nil {
		return nil, errors.New("backend batch audit reader is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{store: s, binding: binding, logger: logger, auditBatch: cfg.AuditBatch,
		providers: make(map[string]Provider, len(cfg.Providers))}
	for _, p := range cfg.Providers {
		if p.ID == "" || p.Operations == nil || w.providers[p.ID].Operations != nil {
			return nil, fmt.Errorf("invalid or duplicate storage provider %q", p.ID)
		}
		if p.RetrievalURL != "" {
			if !validURL(p.RetrievalURL) {
				return nil, fmt.Errorf("invalid retrieval route for storage provider %q", p.ID)
			}
			p.RetrievalURL = strings.TrimRight(p.RetrievalURL, "/")
		}
		p.Payee = strings.ToLower(p.Payee)
		w.providers[p.ID] = p
	}
	w.bindings = projectProviderSQLBindings(w.providers, cfg.Assessment)
	return w, nil
}

func projectProviderSQLBindings(providers map[string]Provider, assessment *provider.Policy) providerSQLBindings {
	var bindings providerSQLBindings
	bindings.routes.providers = make([]string, 0, len(providers))
	bindings.routes.bases = make([]string, 0, len(providers))
	for _, id := range slices.Sorted(maps.Keys(providers)) {
		p := providers[id]
		bindings.routes.providers = append(bindings.routes.providers, p.ID)
		bindings.routes.bases = append(bindings.routes.bases, p.RetrievalURL)
		if assessment.EligibleReplica(provider.ID(p.ID)) {
			bindings.eligible.providers = append(bindings.eligible.providers, p.ID)
			bindings.eligible.payees = append(bindings.eligible.payees, p.Payee)
		}
	}
	return bindings
}

func (w *Worker) isEligible(providerID string) bool {
	_, ok := slices.BinarySearch(w.bindings.eligible.providers, providerID)
	return ok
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
	var nextFreeze time.Time
	for claimCtx.Err() == nil {
		ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
		planned, planErr := w.planOne(ctx)
		cancel()
		if claimCtx.Err() != nil {
			return
		}
		var frozen bool
		var freezeErr error
		if !time.Now().Before(nextFreeze) {
			ctx, cancel = context.WithTimeout(claimCtx, 2*time.Second)
			frozen, freezeErr = w.freezeOne(ctx)
			cancel()
			// Drain available batches, but don't rescan all staged sources for
			// every due planning key when no destination is ready.
			if !frozen || freezeErr != nil {
				nextFreeze = time.Now().Add(idlePoll)
			}
		}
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
	default:
		assert.That(ctx, false, "claimed storage I/O kind has a worker handler", "operation_id", claim.id)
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
	row, err := s.q.ClaimIO(ctx, workLease.Milliseconds())
	return ioClaim{id: row.ID, kind: row.Kind, generation: row.Generation}, err
}

func queueIO(ctx context.Context, tx pgx.Tx, id, kind string) error {
	return storagesql.New(tx).QueueIO(ctx, storagesql.QueueIOParams{ID: id, Kind: kind})
}

func fenceIO(ctx context.Context, tx pgx.Tx, c ioClaim) error {
	q := storagesql.New(tx)
	generation, err := q.LockIOGeneration(ctx, c.id)
	if err != nil {
		return err
	}
	// Read the clock only after any wait for the row lock.
	live, err := q.IOLive(ctx, c.id)
	if err != nil {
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
	count, err := storagesql.New(tx).FinishIO(ctx, storagesql.FinishIOParams{ID: c.id, DelayMs: delayMS})
	if err != nil {
		return err
	}
	assert.That(ctx, count == 1, "finishing fenced storage I/O updates exactly one row",
		"io_id", c.id, "rows", count)
	return nil
}

func newID(ctx context.Context, tx pgx.Tx) (string, error) {
	return storagesql.New(tx).NewID(ctx)
}
