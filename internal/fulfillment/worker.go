package fulfillment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
)

// Worker plans and reconciles the small-piece prover's dataset actions. The
// transaction executor independently submits their exact requests.
type Worker struct {
	saved        *fulfillmentstore.Store
	admission    *store.Store
	transactions *txmanager.Store
	proving      *proving.Adapter
	chainCfg     evm.Config
	scope        string
	obs          *telemetry.Instruments
	logger       *slog.Logger

	datasetCursor uint64
}

func New(saved *fulfillmentstore.Store, admission *store.Store, transactions *txmanager.Store, prover *proving.Adapter, cfg evm.Config, obs *telemetry.Instruments, logger *slog.Logger) *Worker {
	scopeHash := sha256.New()
	for _, item := range []string{cfg.ChainID.String(), cfg.Verifier.Hex(), cfg.FWSS.Hex(), cfg.Sender.Hex()} {
		_, _ = scopeHash.Write([]byte(item))
		_, _ = scopeHash.Write([]byte{0})
	}
	return &Worker{saved: saved, admission: admission, transactions: transactions, proving: prover, chainCfg: cfg,
		scope: "devnet-proof/" + hex.EncodeToString(scopeHash.Sum(nil)), obs: obs, logger: logger}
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
		if err := w.discoverDataset(ctx); err != nil && claims.Err() == nil {
			w.logger.Debug("proving dataset discovery pending", "error_type", errorType(err))
		}
		cancel()
		ctx, cancel = context.WithTimeout(claims, time.Second)
		lease, err := w.saved.Claim(ctx, w.scope, 12*time.Second)
		cancel()
		if errors.Is(err, fulfillmentstore.ErrNotFound) {
			continue
		}
		if err != nil {
			if claims.Err() == nil {
				w.logger.Warn("proving dataset claim failed")
			}
			continue
		}
		w.reconcile(drained, lease)
	}
}

func (w *Worker) reconcile(parent context.Context, lease fulfillmentstore.Lease) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	ctx, done := w.obs.StartStep(ctx, "reconcile_proving")
	err := w.advanceProving(ctx, lease)
	if errors.Is(err, fulfillmentstore.ErrDatasetChanged) {
		done(nil)
	} else {
		done(err)
	}
	cancel()
	if err == nil || errors.Is(err, fulfillmentstore.ErrLostLease) {
		return
	}
	retry, stop := context.WithTimeout(parent, time.Second)
	defer stop()
	if err := w.saved.Finish(retry, lease, planPoll); err != nil && !errors.Is(err, fulfillmentstore.ErrLostLease) && parent.Err() == nil {
		w.logger.Warn("proving dataset lease will expire")
	}
	if parent.Err() == nil {
		// Avoid exposing chain inputs, provider routes or witness requests.
		w.logger.Debug("proving dataset remains due", "error_type", errorType(err))
	}
}

func errorType(err error) string {
	switch {
	case errors.Is(err, fulfillmentstore.ErrLostLease):
		return "ownership"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, fulfillmentstore.ErrDatasetChanged):
		return "state"
	default:
		return "dependency"
	}
}
