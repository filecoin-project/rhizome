package fulfillment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
)

// Worker reconciles the disposable devnet's single Upload SP and managed
// datasets. Lease and effect identity live in PostgreSQL, not in the pod.
type Worker struct {
	saved      *fulfillmentstore.Store
	admission  *store.Store
	chain      *evm.Adapter
	backend    *backend.Client
	proving    *proving.Adapter
	chainCfg   evm.Config
	providerID store.ProviderID
	scope      string
	obs        *telemetry.Instruments
	logger     *slog.Logger

	pieceCursor   string
	datasetCursor uint64
	proofCursor   string
	backendCursor string
	scanPlacement bool
}

func New(saved *fulfillmentstore.Store, admission *store.Store, chain *evm.Adapter, backendClient *backend.Client, prover *proving.Adapter, cfg evm.Config, providerID store.ProviderID, obs *telemetry.Instruments, logger *slog.Logger) *Worker {
	scopeHash := sha256.New()
	for _, item := range []string{cfg.ChainID.String(), cfg.Verifier.Hex(), cfg.FWSS.Hex(), cfg.Sender.Hex(), string(providerID)} {
		_, _ = scopeHash.Write([]byte(item))
		_, _ = scopeHash.Write([]byte{0})
	}
	return &Worker{saved: saved, admission: admission, chain: chain, backend: backendClient, proving: prover, chainCfg: cfg,
		providerID: providerID, scope: "devnet-v1/" + hex.EncodeToString(scopeHash.Sum(nil)), obs: obs, logger: logger}
}

func (w *Worker) Run(claims, drained context.Context) {
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-claims.Done():
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(claims, time.Second)
		lease, err := w.saved.Acquire(ctx, w.scope, 12*time.Second)
		cancel()
		if errors.Is(err, fulfillmentstore.ErrLeaseHeld) {
			continue
		}
		if err != nil {
			if claims.Err() == nil {
				w.logger.Warn("fulfillment claim failed")
			}
			continue
		}
		// Proving has the tight on-chain deadline. Give it first access to the
		// lease without making slow Curio calls delay chain work in this pass.
		w.runStage(drained, "reconcile_proving", lease, w.advanceProving)
		if claims.Err() == nil {
			w.runStage(drained, "reconcile_backend", lease, w.advanceBackend)
		}
		ctx, cancel = context.WithTimeout(drained, time.Second)
		if err := w.saved.Release(ctx, lease); err != nil && !errors.Is(err, fulfillmentstore.ErrLostLease) && drained.Err() == nil {
			w.logger.Warn("fulfillment lease will expire")
		}
		cancel()
	}
}

func (w *Worker) runStage(parent context.Context, name string, lease fulfillmentstore.Lease, step func(context.Context, fulfillmentstore.Lease) error) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	ctx, done := w.obs.StartStep(ctx, name)
	err := step(ctx, lease)
	if errors.Is(err, fulfillmentstore.ErrSenderBusy) {
		err = nil
	}
	done(err)
	if err != nil && parent.Err() == nil {
		// Errors can contain internal JSON-RPC, provider, or signer request data.
		w.logger.DebugContext(ctx, "fulfillment stage pending", "stage", name, "error_type", errorType(err))
	}
}

func errorType(err error) string {
	switch {
	case errors.Is(err, fulfillmentstore.ErrLostLease):
		return "ownership"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, fulfillmentstore.ErrConflict), errors.Is(err, fulfillmentstore.ErrInvalid):
		return "state"
	default:
		return "dependency"
	}
}

func loadRecord[T any](ctx context.Context, db *fulfillmentstore.Store, scope, key string) (T, int64, error) {
	var result T
	row, err := db.Load(ctx, scope, key)
	if errors.Is(err, fulfillmentstore.ErrNotFound) {
		return result, 0, nil
	}
	if err != nil {
		return result, 0, err
	}
	return result, row.Revision, json.Unmarshal(row.Value, &result)
}

func saveRecord[T any](ctx context.Context, db *fulfillmentstore.Store, lease fulfillmentstore.Lease, key string, revision int64, value T) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = db.Save(ctx, lease, key, revision, body)
	return err
}
