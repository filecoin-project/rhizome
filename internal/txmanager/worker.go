package txmanager

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
)

const (
	workLease    = 15 * time.Second
	workDeadline = 8 * time.Second
	retryDelay   = time.Second
	recheckAfter = 5 * time.Second
)

type Worker struct {
	db     *store.Store
	chain  *evm.Adapter
	scope  evm.Config
	obs    *telemetry.Instruments
	logger *slog.Logger
}

func New(db *store.Store, chain *evm.Adapter, scope evm.Config, obs *telemetry.Instruments, logger *slog.Logger) *Worker {
	return &Worker{db: db, chain: chain, scope: scope, obs: obs, logger: logger}
}

// Run stops making new claims on claimCtx cancellation; already claimed work
// can continue under drainCtx until the shutdown deadline.
func (a *Worker) Run(claimCtx, drainCtx context.Context) {
	scan := time.NewTicker(150 * time.Millisecond)
	defer scan.Stop()
	measure := time.NewTicker(5 * time.Second)
	defer measure.Stop()
	for claimCtx.Err() == nil {
		select {
		case <-claimCtx.Done():
			return
		case <-measure.C:
			ctx, cancel := context.WithTimeout(claimCtx, time.Second)
			age, err := a.db.OldestDue(ctx)
			cancel()
			if err == nil {
				a.obs.OldestDue(age)
			}
		case <-scan.C:
			ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
			claim, err := a.db.ClaimDue(ctx, workLease)
			cancel()
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				if claimCtx.Err() == nil {
					a.logger.Warn("transaction claim failed")
					select {
					case <-claimCtx.Done():
					case <-time.After(retryDelay):
					}
				}
				continue
			}
			a.advanceClaim(drainCtx, claim)
		}
	}
}

func (a *Worker) advanceClaim(drainCtx context.Context, claim store.Claim) {
	ctx, cancel := context.WithTimeout(drainCtx, workDeadline)
	defer cancel()
	ctx, done := a.obs.Stage(ctx, "advance_transaction")
	telemetry.TagOperation(ctx, claim.Admission.ID)
	err := a.advance(ctx, claim)
	normal := errors.Is(err, store.ErrSenderBusy) || errors.Is(err, store.ErrLostClaim)
	if normal {
		done(nil)
	} else {
		done(err)
	}
	if err == nil || errors.Is(err, store.ErrLostClaim) {
		return
	}
	if !normal && drainCtx.Err() == nil {
		a.logger.WarnContext(ctx, "transaction remains due", "operation_id", claim.Admission.ID, "state", claim.Admission.State,
			"trace_id", trace.SpanContextFromContext(ctx).TraceID().String())
	}
	// A cancelled attempt may still have broadcast. Releasing the lease only
	// reschedules its saved identity; a lost fence leaves takeover to the owner.
	retry, cancelRetry := context.WithTimeout(drainCtx, 2*time.Second)
	defer cancelRetry()
	if err := a.db.Retry(retry, claim, retryDelay); err != nil && !errors.Is(err, store.ErrLostClaim) && drainCtx.Err() == nil {
		a.logger.Warn("transaction lease will expire", "operation_id", claim.Admission.ID)
	}
}

func (a *Worker) advance(ctx context.Context, claim store.Claim) error {
	op := claim.Admission
	value, ok := new(big.Int).SetString(op.Call.Value, 10)
	if !ok || value.Sign() < 0 || !common.IsHexAddress(op.Call.Sender) || common.HexToAddress(op.Call.Sender) != a.scope.Sender ||
		!common.IsHexAddress(op.Call.Target) || common.HexToAddress(op.Call.Target) != a.scope.Verifier || op.Call.ChainID != a.scope.ChainID.String() {
		return errors.New("durable transaction does not match configured execution scope")
	}
	if op.Receipt != nil {
		canonical, err := a.chain.Canonical(ctx, op.Receipt.BlockNumber, common.HexToHash(op.Receipt.BlockHash))
		if err != nil {
			return err
		}
		if !canonical {
			return a.db.ClearReceipt(ctx, claim, 0)
		}
		return a.db.Retry(ctx, claim, recheckAfter)
	}
	signed := op.Signed
	if signed == nil {
		signingCtx, done := a.obs.Stage(ctx, "sign_transaction")
		var assigned uint64
		if claim.SenderNonce != nil {
			assigned = *claim.SenderNonce
		} else {
			next, err := a.chain.SenderNonce(signingCtx)
			if err != nil {
				done(err)
				return err
			}
			assigned, err = a.db.ReserveNonce(signingCtx, claim, next)
			if err != nil {
				done(err)
				return err
			}
		}
		tx, err := a.chain.Sign(signingCtx, assigned, op.Call.Data, value, op.Call.GasLimit)
		if err != nil {
			done(err)
			return err
		}
		signed = &store.SignedTx{Raw: tx.Raw, Hash: tx.Hash.Hex()}
		err = a.db.SaveSigned(signingCtx, claim, *signed)
		done(err)
		if err != nil {
			return err
		}
	} else {
		receiptCtx, done := a.obs.Stage(ctx, "reconcile_receipt")
		receipt, err := a.chain.Receipt(receiptCtx, common.HexToHash(signed.Hash), op.Call.Data, value)
		if err != nil {
			done(err)
			return err
		}
		if receipt != nil {
			result := store.Receipt{BlockHash: receipt.BlockHash.Hex(), BlockNumber: receipt.BlockNumber, Success: receipt.Success, Raw: receipt.Raw}
			if receipt.Success {
				result.DatasetID = receipt.DataSetID.String()
				result.PieceIDs = make([]string, len(receipt.PieceIDs))
				for i, id := range receipt.PieceIDs {
					result.PieceIDs[i] = id.String()
				}
			}
			err := a.db.RecordReceipt(receiptCtx, claim, result, recheckAfter)
			done(err)
			if err == nil {
				a.logger.InfoContext(ctx, "transaction outcome", "operation_id", op.ID, "tx_hash", signed.Hash, "success", result.Success)
			}
			return err
		}
		done(nil)
	}
	broadcastCtx, done := a.obs.Stage(ctx, "broadcast_transaction")
	err := a.chain.Broadcast(broadcastCtx, signed.Raw)
	done(err)
	if err != nil {
		return err
	}
	return a.db.MarkSubmitted(ctx, claim, retryDelay)
}
