package proving

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/evm"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"

	"github.com/filecoin-project/rhizome/internal/txmanager"
)

// Worker plans and reconciles the small-piece prover's dataset actions. The
// transaction executor independently submits their exact requests.
type Worker struct {
	saved          *Store
	admission      *clientservice.Store
	witnessSources func(context.Context, string) ([]string, error)
	transactions   *txmanager.Store
	proving        *Adapter
	chainCfg       evm.Config
	fwss           string
	scope          string
	obs            *telemetry.Instruments
	logger         *slog.Logger

	datasetCursor uint64
}

func NewWorker(saved *Store, admission *clientservice.Store, witnessSources func(context.Context, string) ([]string, error),
	transactions *txmanager.Store, prover *Adapter, cfg evm.Config, obs *telemetry.Instruments, logger *slog.Logger) *Worker {
	scopeHash := sha256.New()
	// Retained scopes use the decimal chain ID and checksummed addresses.
	for _, item := range []string{strconv.FormatInt(cfg.ChainID, 10), cfg.Verifier.Hex(), cfg.FWSS.Hex(), cfg.Sender.Hex()} {
		_, _ = scopeHash.Write([]byte(item))
		_, _ = scopeHash.Write([]byte{0})
	}
	return &Worker{saved: saved, admission: admission, witnessSources: witnessSources, transactions: transactions, proving: prover, chainCfg: cfg,
		fwss:  strings.ToLower(cfg.FWSS.Hex()),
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
		if errors.Is(err, ErrNotFound) {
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

func (w *Worker) reconcile(parent context.Context, lease Lease) {
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	ctx, done := w.obs.StartStep(ctx, "reconcile_proving")
	err := w.advanceProving(ctx, lease)
	if errors.Is(err, ErrDatasetChanged) {
		done(nil)
	} else {
		done(err)
	}
	cancel()
	if err == nil || errors.Is(err, ErrLostLease) {
		return
	}
	retry, stop := context.WithTimeout(parent, time.Second)
	defer stop()
	if err := w.saved.Finish(retry, lease, planPoll); err != nil && !errors.Is(err, ErrLostLease) && parent.Err() == nil {
		w.logger.Warn("proving dataset lease will expire")
	}
	if parent.Err() == nil {
		// Avoid exposing chain inputs, provider routes or witness requests.
		w.logger.Debug("proving dataset remains due", "error_type", errorType(err))
	}
}

func errorType(err error) string {
	switch {
	case errors.Is(err, ErrLostLease):
		return "ownership"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrDatasetChanged):
		return "state"
	default:
		return "dependency"
	}
}
