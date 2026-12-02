package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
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
	prebatchBudget   = 10 * time.Minute
)

// Operations executes exact provider effects and observes their attributed
// outcomes. Pull and Refresh may replay the same stable identity and exact
// request. Prepare signs but does not issue the backend operation. Submit
// sends the persisted request unchanged at most once; for an addition, its
// separate anchor is current finalized creation for the same dataset. Observe
// uses only the saved provider status handle and verifies the exact creation
// before returning an inclusion. Unknown evidence never proves loss.
type Operations interface {
	Pull(context.Context, PullRequest) (PullResult, error)
	Refresh(context.Context, RefreshRequest) (RefreshResult, error)
	Prepare(context.Context, Intent) ([]byte, error)
	Submit(ctx context.Context, request []byte, creation *Inclusion) (string, error)
	Observe(ctx context.Context, request []byte, originalHash string, creation, previous *Inclusion) (Observation, error)
}

type Provider struct {
	ID           string
	Operations   Operations
	RetrievalURL string // Trusted base, without a PieceCID appended.
	Scope        string // Exact operator-bound service and payee identity, stable across retries.
}

type Config struct {
	Binding    Binding
	Providers  []Provider
	Assessment *provider.Policy
	Logger     *slog.Logger
}

type PullRequest struct {
	ID, SourceProviderID, SourceURL, DestinationProviderID, PieceCID string
	SourceScope, SourceAccessMode, SourceAccessScope                  string
	DestinationScope, DestinationAccessMode, DestinationAccessScope  string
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
	Success, Finalized                      bool
}

type Observation struct {
	Inclusion *Inclusion
	// Orphaned is positive evidence that the previous inclusion is noncanonical.
	Orphaned bool
	// Failed is a positively unsuccessful provider attempt, not proof that the
	// authorization never escaped. It does not permit another POST of that intent.
	Failed bool
}

var errLostClaim = errors.New("storage I/O lease lost")

type Worker struct {
	store          *Store
	binding        Binding
	providers      map[string]Provider
	providerIDs    []string
	providerScopes []string
	routeBases     []string
	eligible       []string
	eligibleScopes []string
	logger         *slog.Logger
}

func NewWorker(s *Store, cfg Config) (*Worker, error) {
	binding, err := normalizedBinding(cfg.Binding)
	if err != nil {
		return nil, err
	}
	if cfg.Assessment == nil {
		return nil, errors.New("storage provider assessment is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{store: s, binding: binding, logger: logger,
		providers: make(map[string]Provider, len(cfg.Providers)),
		providerIDs: make([]string, 0, len(cfg.Providers))}
	for _, p := range cfg.Providers {
		if p.ID == "" || p.Scope == "" || p.Operations == nil || w.providers[p.ID].Operations != nil {
			return nil, fmt.Errorf("invalid or duplicate storage provider %q", p.ID)
		}
		if p.RetrievalURL != "" {
			if !validURL(p.RetrievalURL) {
				return nil, fmt.Errorf("invalid retrieval route for storage provider %q", p.ID)
			}
			p.RetrievalURL = strings.TrimRight(p.RetrievalURL, "/")
		}
		w.providers[p.ID] = p
		w.providerIDs = append(w.providerIDs, p.ID)
	}
	slices.Sort(w.providerIDs)
	w.providerScopes = make([]string, 0, len(w.providerIDs))
	w.routeBases = make([]string, 0, len(w.providerIDs))
	for _, id := range w.providerIDs {
		p := w.providers[id]
		w.providerScopes = append(w.providerScopes, p.Scope)
		w.routeBases = append(w.routeBases, p.RetrievalURL)
		if cfg.Assessment.EligibleReplica(provider.ID(id)) {
			w.eligible = append(w.eligible, id)
			w.eligibleScopes = append(w.eligibleScopes, p.Scope)
		}
	}
	return w, nil
}

// The provider list and configured eligibility are immutable after startup.
func (w *Worker) eligibleIDs() []string { return w.eligible }

func (w *Worker) isEligible(providerID string) bool {
	_, ok := slices.BinarySearch(w.eligible, providerID)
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
	for claimCtx.Err() == nil {
		ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
		woke, wakeErr := w.wakeOneSource(ctx)
		cancel()
		if claimCtx.Err() != nil {
			return
		}
		ctx, cancel = context.WithTimeout(claimCtx, 2*time.Second)
		planned, planErr := w.planOne(ctx)
		cancel()
		if claimCtx.Err() != nil {
			return
		}
		ctx, cancel = context.WithTimeout(claimCtx, 2*time.Second)
		frozen, freezeErr := w.freezeOne(ctx)
		cancel()
		if err := errors.Join(wakeErr, planErr, freezeErr); err != nil {
			if claimCtx.Err() == nil {
				w.logger.Warn("storage planning remains due", "error_class", fmt.Sprintf("%T", err))
			}
		} else if woke || planned || frozen {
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
	return storagesql.New(tx).FinishIO(ctx, storagesql.FinishIOParams{ID: c.id, DelayMs: delayMS})
}

func newID(ctx context.Context, tx pgx.Tx) (string, error) {
	return storagesql.New(tx).NewID(ctx)
}
