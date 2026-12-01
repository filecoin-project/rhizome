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
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore/proofwake"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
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
	Canonical(ctx context.Context, blockNumber uint64, blockHash common.Hash) (bool, error)
	SenderNonce(ctx context.Context) (uint64, error)
	Sign(ctx context.Context, nonce uint64, calldata []byte, value *big.Int, gas uint64) (evm.Signed, error)
	SignReplacement(ctx context.Context, original []byte, calldata []byte, gas uint64) (evm.Signed, error)
	Broadcast(ctx context.Context, raw []byte) error
	Receipt(ctx context.Context, hash common.Hash, calldata []byte, value *big.Int) (*evm.Inclusion, error)
}

// ProofPolicy interprets retained Proving actions. All calls run outside
// database transactions; the executor owns the signed attempts and nonce.
type ProofPolicy interface {
	ProofScope() string
	CheckProof(context.Context, pgtype.UUID, Call) (valid bool, err error)
	ProofReceipt(context.Context, pgtype.UUID, Call, common.Hash, bool) (*evm.Inclusion, error)
	ProofCancellation(context.Context, pgtype.UUID, Call) (data []byte, gas uint64, err error)
}

type Worker struct {
	db     *Store
	chain  transactionChain
	scope  evm.Config
	obs    *telemetry.Instruments
	logger *slog.Logger
	proof  ProofPolicy
}

func New(db *Store, chain transactionChain, scope evm.Config, obs *telemetry.Instruments, logger *slog.Logger, proof ProofPolicy) *Worker {
	return &Worker{db: db, chain: chain, scope: scope, obs: obs, logger: logger, proof: proof}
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
	var proofScope string
	if a.proof != nil {
		proofScope = a.proof.ProofScope()
	}
	claim, err := a.db.claimDue(ctx, workLease, claimScope{chainID: a.scope.ChainID.String(),
		sender: strings.ToLower(a.scope.Sender.Hex()), target: strings.ToLower(a.scope.Verifier.Hex()), proofScope: proofScope})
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

	if claim.issued {
		found, err := a.reconcileReceipts(ctx, claim, value)
		if err != nil || found {
			return err
		}
	}

	if claim.replacement != nil {
		if err := a.db.issue(ctx, claim, true); err != nil {
			return err
		}
		return a.broadcast(ctx, claim, claim.replacement.Raw)
	}

	isProof := claim.caller == proofwake.Module
	if isProof {
		valid, err := a.proof.CheckProof(ctx, claim.operationID, claim.Call)
		if err != nil {
			return err
		}
		if !valid {
			if claim.issued {
				return a.cancelObsoleteProof(ctx, claim)
			}
			return a.db.stopBeforeIssue(ctx, claim)
		}
	}
	if claim.Signed == nil {
		signed, err := a.sign(ctx, claim, value)
		if err != nil {
			return err
		}
		if isProof {
			// Signing may take time inside the original inclusion window.
			valid, err := a.proof.CheckProof(ctx, claim.operationID, claim.Call)
			if err != nil {
				return err
			}
			if !valid {
				return a.db.stopBeforeIssue(ctx, claim)
			}
		}
		// First proof bytes become durable only at the final fence. An
		// unissued obsolete action may release its nonce and hash identity.
		if err := a.db.issueFirst(ctx, claim, signed); err != nil {
			return err
		}
		return a.broadcast(ctx, claim, signed.Raw)
	}
	if err := a.db.issue(ctx, claim, false); err != nil {
		return err
	}
	return a.broadcast(ctx, claim, claim.Signed.Raw)
}

func (a *Worker) broadcast(ctx context.Context, claim Claim, raw []byte) error {
	broadcastCtx, done := a.obs.StartStep(ctx, "broadcast_transaction")
	err := a.chain.Broadcast(broadcastCtx, raw)
	done(err)
	if err != nil {
		return err
	}
	return a.db.MarkSubmitted(ctx, claim, retryDelay)
}

func (a *Worker) cancelObsoleteProof(ctx context.Context, claim Claim) error {
	data, gas, err := a.proof.ProofCancellation(ctx, claim.operationID, claim.Call)
	if err != nil {
		return err
	}
	signed, err := a.chain.SignReplacement(ctx, claim.Signed.Raw, data, gas)
	if err != nil {
		return err
	}
	if err := a.db.issueCancellation(ctx, claim, SignedTx{Raw: signed.Raw, Hash: signed.Hash.Hex()}); err != nil {
		return err
	}
	return a.broadcast(ctx, claim, signed.Raw)
}

func (a *Worker) sign(ctx context.Context, claim Claim, value *big.Int) (_ SignedTx, err error) {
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

	tx, err := a.chain.Sign(signingCtx, assigned, claim.Call.Data, value, claim.Call.GasLimit)
	if err != nil {
		return SignedTx{}, err
	}
	return SignedTx{Raw: tx.Raw, Hash: tx.Hash.Hex()}, nil
}

func (a *Worker) reconcileReceipts(ctx context.Context, claim Claim, value *big.Int) (found bool, err error) {
	receiptCtx, done := a.obs.StartStep(ctx, "reconcile_receipt")
	defer func() { done(err) }()
	signed := claim.Signed
	hash := common.HexToHash(signed.Hash)
	isProof := claim.caller == proofwake.Module
	var included *evm.Inclusion
	var originalErr error
	if isProof {
		included, originalErr = a.proof.ProofReceipt(receiptCtx, claim.operationID, claim.Call, hash, false)
	} else {
		included, originalErr = a.chain.Receipt(receiptCtx, hash, claim.Call.Data, value)
	}
	if originalErr != nil || included == nil {
		if claim.replacement == nil {
			return false, originalErr
		}
		// A canonical cancellation also rules out original inclusion at
		// this nonce, even if interpreting the original receipt failed.
		signed = claim.replacement
		included, err = a.proof.ProofReceipt(receiptCtx, claim.operationID, claim.Call, common.HexToHash(signed.Hash), true)
		if err != nil || included == nil {
			return false, errors.Join(originalErr, err)
		}
	}
	result := Receipt{TxHash: signed.Hash, BlockHash: included.BlockHash.Hex(), BlockNumber: included.BlockNumber,
		Success: included.Success, Raw: included.Raw}
	if result.Success && !isProof {
		result.DatasetID = included.DataSetID.String()
		result.PieceIDs = make([]string, len(included.PieceIDs))
		for i, id := range included.PieceIDs {
			result.PieceIDs[i] = id.String()
		}
	}
	err = a.db.RecordReceipt(receiptCtx, claim, result, recheckAfter)
	if err == nil {
		a.logger.InfoContext(ctx, "transaction outcome", "operation_id", claim.ID, "tx_hash", signed.Hash, "success", result.Success,
			"cancellation", signed == claim.replacement)
	}
	return true, err
}
