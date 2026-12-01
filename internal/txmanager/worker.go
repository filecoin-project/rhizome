package txmanager

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"go.opentelemetry.io/otel/trace"
)

const (
	workLease    = 15 * time.Second
	workDeadline = 8 * time.Second
	retryDelay   = time.Second
	recheckAfter = 5 * time.Second
)

type transactionChain interface {
	Canonical(ctx context.Context, blockNumber uint64, blockHash common.Hash) (bool, error)
	SenderNonce(ctx context.Context) (uint64, error)
	Sign(ctx context.Context, nonce uint64, calldata []byte, value *big.Int, gas uint64) (evm.Signed, error)
	Broadcast(ctx context.Context, raw []byte) error
	Receipt(ctx context.Context, hash common.Hash, calldata []byte, value *big.Int) (*evm.Inclusion, error)
}

type Worker struct {
	db     *Store
	chain  transactionChain
	scope  evm.Config
	obs    *telemetry.Instruments
	logger *slog.Logger
}

func New(db *Store, chain transactionChain, scope evm.Config, obs *telemetry.Instruments, logger *slog.Logger) *Worker {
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
			err := a.ReconcileOne(claimCtx, drainCtx)
			if errors.Is(err, ErrNotFound) {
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
		}
	}
}

// ReconcileOne claims and advances at most one due transaction. It returns
// claim errors (including ErrNotFound); the worker handles execution retries.
func (a *Worker) ReconcileOne(claimCtx, drainCtx context.Context) error {
	ctx, cancel := context.WithTimeout(claimCtx, 2*time.Second)
	claim, err := a.db.claimDue(ctx, workLease, claimScope{chainID: a.scope.ChainID.String(),
		sender: strings.ToLower(a.scope.Sender.Hex()), target: strings.ToLower(a.scope.Verifier.Hex())})
	cancel()
	if err != nil {
		return err
	}
	a.advanceClaim(drainCtx, claim)
	return nil
}

func (a *Worker) advanceClaim(drainCtx context.Context, claim Claim) {
	ctx, cancel := context.WithTimeout(drainCtx, workDeadline)
	defer cancel()
	ctx, done := a.obs.StartStep(ctx, "advance_transaction")
	telemetry.TagOperation(ctx, claim.ID)
	err := a.advance(ctx, claim)
	normal := errors.Is(err, senderlane.ErrBusy) || errors.Is(err, ErrLostClaim) || errors.Is(err, errStaleObservation)
	if normal {
		done(nil)
	} else {
		done(err)
	}
	if err == nil || errors.Is(err, ErrLostClaim) {
		return
	}
	if !normal && drainCtx.Err() == nil {
		a.logger.WarnContext(ctx, "transaction remains due", "operation_id", claim.ID, "state", claim.State,
			"trace_id", trace.SpanContextFromContext(ctx).TraceID().String())
	}
	// A cancelled attempt may still have broadcast. Releasing the lease only
	// reschedules its saved identity; a lost fence leaves takeover to the owner.
	retry, cancelRetry := context.WithTimeout(drainCtx, 2*time.Second)
	defer cancelRetry()
	if err := a.db.Retry(retry, claim, retryDelay); err != nil && !errors.Is(err, ErrLostClaim) && drainCtx.Err() == nil {
		a.logger.Warn("transaction lease will expire", "operation_id", claim.ID)
	}
}

func (a *Worker) advance(ctx context.Context, claim Claim) error {
	call := &claim.Call
	value, ok := new(big.Int).SetString(call.Value, 10)
	if !ok || value.Sign() < 0 || !common.IsHexAddress(call.Sender) || common.HexToAddress(call.Sender) != a.scope.Sender ||
		!common.IsHexAddress(call.Target) || common.HexToAddress(call.Target) != a.scope.Verifier || call.ChainID != a.scope.ChainID.String() {
		return errors.New("durable transaction does not match configured execution scope")
	}

	if claim.Receipt != nil {
		canonical, err := a.chain.Canonical(ctx, claim.Receipt.BlockNumber, common.HexToHash(claim.Receipt.BlockHash))
		if err != nil {
			return err
		}
		if !canonical {
			return a.db.ClearReceipt(ctx, claim, 0)
		}
		return a.db.validateReceiptBranch(ctx, claim, recheckAfter)
	}

	var raw []byte
	if claim.Signed == nil {
		var err error
		raw, err = a.signAndSave(ctx, &claim, value)
		if err != nil {
			return err
		}
	} else {
		found, err := a.reconcileReceipt(ctx, &claim, value)
		if err != nil || found {
			return err
		}
		raw = claim.Signed.Raw
	}

	broadcastCtx, done := a.obs.StartStep(ctx, "broadcast_transaction")
	err := a.chain.Broadcast(broadcastCtx, raw)
	done(err)
	if err != nil {
		return err
	}
	return a.db.MarkSubmitted(ctx, claim, retryDelay)
}

func (a *Worker) signAndSave(ctx context.Context, claim *Claim, value *big.Int) (_ []byte, err error) {
	signingCtx, done := a.obs.StartStep(ctx, "sign_transaction")
	defer func() { done(err) }()
	var assigned uint64
	if claim.SenderNonce != nil {
		assigned = *claim.SenderNonce
	} else {
		next, err := a.chain.SenderNonce(signingCtx)
		if err != nil {
			return nil, err
		}
		assigned, err = a.db.ReserveNonce(signingCtx, *claim, next)
		if err != nil {
			return nil, err
		}
	}

	tx, err := a.chain.Sign(signingCtx, assigned, claim.Call.Data, value, claim.Call.GasLimit)
	if err != nil {
		return nil, err
	}
	if err := a.db.SaveSigned(signingCtx, *claim, SignedTx{Raw: tx.Raw, Hash: tx.Hash.Hex()}); err != nil {
		return nil, err
	}
	return tx.Raw, nil
}

func (a *Worker) reconcileReceipt(ctx context.Context, claim *Claim, value *big.Int) (bool, error) {
	receiptCtx, done := a.obs.StartStep(ctx, "reconcile_receipt")
	receipt, err := a.chain.Receipt(receiptCtx, common.HexToHash(claim.Signed.Hash), claim.Call.Data, value)
	if err != nil || receipt == nil {
		done(err)
		return false, err
	}

	result := Receipt{BlockHash: receipt.BlockHash.Hex(), BlockNumber: receipt.BlockNumber, Success: receipt.Success, Raw: receipt.Raw}
	if receipt.Success {
		result.DatasetID = receipt.DataSetID.String()
		result.PieceIDs = make([]string, len(receipt.PieceIDs))
		for i, id := range receipt.PieceIDs {
			result.PieceIDs[i] = id.String()
		}
	}

	err = a.db.RecordReceipt(receiptCtx, *claim, result, recheckAfter)
	done(err)
	if err == nil {
		a.logger.InfoContext(ctx, "transaction outcome", "operation_id", claim.ID, "tx_hash", claim.Signed.Hash, "success", result.Success)
	}
	return true, err
}
