package txmanager

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/trace"
)

const (
	workLease    = 15 * time.Second
	workDeadline = 8 * time.Second
	retryDelay   = time.Second
	recheckAfter = 5 * time.Second
)

type transactionChain interface {
	RecheckReceiptBlock(ctx context.Context, blockNumber uint64, blockHash common.Hash) (canonical, finalized bool, err error)
	SenderNonce(ctx context.Context) (uint64, error)
	Sign(ctx context.Context, nonce uint64, calldata []byte, value uint256.Int, gas uint64) (evm.Signed, error)
	SignReplacement(ctx context.Context, original evm.Signed, calldata []byte, gas uint64) (evm.Signed, error)
	Broadcast(ctx context.Context, attempt evm.Signed) error
	Receipt(ctx context.Context, hash common.Hash, calldata []byte, value uint256.Int) (*evm.Inclusion, error)
	CheckAppend(context.Context, evm.AppendBinding) (bool, error)
	CheckAppendInclusion(context.Context, evm.AppendBinding, *evm.Inclusion) (bool, error)
	AppendCancellation(context.Context, uint64) (uint64, error)
}

// ProofPolicy interprets retained Proving actions. All calls run outside
// database transactions; the executor owns the signed attempts and nonce.
type ProofPolicy interface {
	CheckProof(context.Context, pgtype.UUID, Call) (valid bool, err error)
	ProofReceipt(context.Context, pgtype.UUID, Call, common.Hash, bool) (*evm.Inclusion, error)
	ProofCancellation(context.Context, pgtype.UUID, Call) (data []byte, gas uint64, err error)
}

type Worker struct {
	db     *Store
	chain  transactionChain
	scope  claimScope
	obs    *telemetry.Instruments
	logger *slog.Logger
	proof  ProofPolicy
}

func New(db *Store, chain transactionChain, scope evm.Config, obs *telemetry.Instruments, logger *slog.Logger, proof ProofPolicy) *Worker {
	route := claimScope{chainID: pgtype.Int8{Int64: scope.ChainID, Valid: true},
		sender: strings.ToLower(scope.Sender.Hex()), target: strings.ToLower(scope.Verifier.Hex()),
		fwss: strings.ToLower(scope.FWSS.Hex()), canProve: proof != nil}
	return &Worker{db: db, chain: chain, scope: route, obs: obs, logger: logger, proof: proof}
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
	claim, err := a.db.claimDue(ctx, workLease, a.scope)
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
		a.logger.WarnContext(ctx, "transaction remains due", "operation_id", claim.ID,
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
	assert.That(ctx, call.ChainID == a.scope.chainID.Int64 && call.Sender == a.scope.sender &&
		call.Target == a.scope.target && claim.fwss == a.scope.fwss,
		"claimed transaction matches the configured execution scope", "operation_id", claim.ID)
	assert.That(ctx, !claim.proof || a.proof != nil, "claimed proof transaction has a configured proof policy",
		"operation_id", claim.ID)

	if claim.Receipt != nil {
		canonical, finalized, err := a.chain.RecheckReceiptBlock(ctx, claim.Receipt.BlockNumber, common.HexToHash(claim.Receipt.BlockHash))
		if err != nil {
			return err
		}
		if !canonical {
			return a.db.ClearReceipt(ctx, claim, 0)
		}
		return a.db.validateReceiptBranch(ctx, claim, finalized, recheckAfter)
	}

	if claim.issued {
		found, err := a.reconcileReceipts(ctx, claim)
		if err != nil || found {
			return err
		}
	}

	if claim.replacement != nil {
		if err := a.db.issue(ctx, claim, true); err != nil {
			return err
		}
		return a.broadcast(ctx, claim, *claim.replacement)
	}

	if claim.proof {
		valid, err := a.proof.CheckProof(ctx, claim.requestID, claim.Call)
		if err != nil {
			return err
		}
		if !valid {
			if claim.issued {
				return a.cancelObsoleteProof(ctx, claim)
			}
			return a.db.stopBeforeIssue(ctx, claim)
		}
	} else if claim.appendBinding != nil {
		valid, err := a.chain.CheckAppend(ctx, *claim.appendBinding)
		if err != nil {
			return err
		}
		if !valid {
			return a.resolveObsoleteAppend(ctx, claim)
		}
	}
	if claim.Signed == nil {
		signed, err := a.sign(ctx, claim)
		if err != nil {
			return err
		}
		if claim.proof {
			// Signing may take time inside the original inclusion window.
			valid, err := a.proof.CheckProof(ctx, claim.requestID, claim.Call)
			if err != nil {
				return err
			}
			if !valid {
				return a.db.stopBeforeIssue(ctx, claim)
			}
		} else if claim.appendBinding != nil {
			valid, err := a.chain.CheckAppend(ctx, *claim.appendBinding)
			if err != nil {
				return err
			}
			if !valid {
				return a.db.stopBeforeIssue(ctx, claim)
			}
		}
		// Record the original hash and exact bytes with the possibly-issued
		// fence, then cross the external boundary.
		if err := a.db.issueFirst(ctx, claim, signed); err != nil {
			return err
		}
		return a.broadcast(ctx, claim, signed)
	}
	if err := a.db.issue(ctx, claim, false); err != nil {
		return err
	}
	return a.broadcast(ctx, claim, *claim.Signed)
}

func (s SignedTx) evmAttempt() evm.Signed {
	return evm.Signed{Hash: common.HexToHash(s.Hash), Raw: s.Raw}
}

func (a *Worker) broadcast(ctx context.Context, claim Claim, attempt SignedTx) error {
	broadcastCtx, done := a.obs.StartStep(ctx, "broadcast_transaction")
	err := a.chain.Broadcast(broadcastCtx, attempt.evmAttempt())
	done(err)
	if err != nil {
		return err
	}
	return a.db.Retry(ctx, claim, retryDelay)
}

func (a *Worker) cancelObsoleteProof(ctx context.Context, claim Claim) error {
	data, gas, err := a.proof.ProofCancellation(ctx, claim.requestID, claim.Call)
	if err != nil {
		return err
	}
	signed, err := a.chain.SignReplacement(ctx, claim.Signed.evmAttempt(), data, gas)
	if err != nil {
		return err
	}
	attempt := SignedTx{Raw: signed.Raw, Hash: signed.Hash.Hex()}
	if err := a.db.issueCancellation(ctx, claim, attempt); err != nil {
		return err
	}
	return a.broadcast(ctx, claim, attempt)
}

func (a *Worker) resolveObsoleteAppend(ctx context.Context, claim Claim) error {
	if !claim.issued {
		return a.db.stopBeforeIssue(ctx, claim)
	}
	dataset := claim.appendBinding.DatasetID
	gas, err := a.chain.AppendCancellation(ctx, dataset)
	if err != nil {
		return err
	}
	signed, err := a.chain.SignReplacement(ctx, claim.Signed.evmAttempt(), evm.AppendCancellationData(dataset), gas)
	if err != nil {
		return err
	}
	attempt := SignedTx{Raw: signed.Raw, Hash: signed.Hash.Hex()}
	if err := a.db.issueCancellation(ctx, claim, attempt); err != nil {
		return err
	}
	return a.broadcast(ctx, claim, attempt)
}

func (a *Worker) sign(ctx context.Context, claim Claim) (_ SignedTx, err error) {
	signingCtx, done := a.obs.StartStep(ctx, "sign_transaction")
	defer func() { done(err) }()
	var assigned uint64
	if claim.SenderNonce != nil {
		assigned = *claim.SenderNonce
	} else {
		next, err := a.chain.SenderNonce(signingCtx)
		if err != nil {
			return SignedTx{}, err
		}
		assigned, err = a.db.ReserveNonce(signingCtx, claim, next)
		if err != nil {
			return SignedTx{}, err
		}
	}

	tx, err := a.chain.Sign(signingCtx, assigned, claim.Call.Data, claim.Call.Value, claim.Call.GasLimit)
	if err != nil {
		return SignedTx{}, err
	}
	return SignedTx{Raw: tx.Raw, Hash: tx.Hash.Hex()}, nil
}

func (a *Worker) reconcileReceipts(ctx context.Context, claim Claim) (found bool, err error) {
	receiptCtx, done := a.obs.StartStep(ctx, "reconcile_receipt")
	defer func() { done(err) }()
	signed := claim.Signed
	hash := common.HexToHash(signed.Hash)
	isProof := claim.proof
	var included *evm.Inclusion
	var originalErr error
	if isProof {
		included, originalErr = a.proof.ProofReceipt(receiptCtx, claim.requestID, claim.Call, hash, false)
	} else {
		included, originalErr = a.chain.Receipt(receiptCtx, hash, claim.Call.Data, claim.Call.Value)
	}
	if originalErr != nil || included == nil {
		if claim.replacement == nil {
			return false, originalErr
		}
		// A canonical cancellation also rules out original inclusion at
		// this nonce, even if interpreting the original receipt failed.
		signed = claim.replacement
		if isProof {
			included, err = a.proof.ProofReceipt(receiptCtx, claim.requestID, claim.Call, common.HexToHash(signed.Hash), true)
		} else {
			included, err = a.chain.Receipt(receiptCtx, common.HexToHash(signed.Hash),
				evm.AppendCancellationData(claim.appendBinding.DatasetID), uint256.Int{})
		}
		if err != nil || included == nil {
			return false, errors.Join(originalErr, err)
		}
	}
	result := Receipt{TxHash: signed.Hash, BlockHash: included.BlockHash.Hex(), BlockNumber: included.BlockNumber,
		Success: included.Success}
	if result.Success && !isProof && signed != claim.replacement {
		if claim.appendBinding != nil {
			result.Success, err = a.chain.CheckAppendInclusion(receiptCtx, *claim.appendBinding, included)
			if err != nil {
				return false, err
			}
		}
		if result.Success {
			result.DatasetID, result.PieceIDs = included.DataSetID, included.PieceIDs
		}
	}
	err = a.db.RecordReceipt(receiptCtx, claim, result, recheckAfter)
	if err == nil {
		a.logger.InfoContext(ctx, "transaction outcome", "operation_id", claim.ID, "tx_hash", signed.Hash, "success", result.Success,
			"cancellation", signed == claim.replacement)
	}
	return true, err
}
