package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/witness"
)

const proofDatasetPrefix = "proof/dataset/"

type proofPlan struct {
	Dataset       uint64
	Kind          proving.Kind
	SemanticKey   common.Hash
	ExpectedState []byte
}

type proofProgress struct {
	Active    string
	LastProof string
	Attempt   uint64
}

func (w *Worker) advanceProving(ctx context.Context, lease fulfillmentstore.Lease) error {
	if err := w.revalidateProof(ctx, lease); err != nil {
		return err
	}
	op, err := w.saved.EarliestUnresolvedProof(ctx, w.scope, w.chainCfg.ChainID.String(), w.chainCfg.Sender.Hex())
	if err == nil {
		return w.executeProof(ctx, lease, op)
	}
	if !errors.Is(err, fulfillmentstore.ErrNotFound) {
		return err
	}
	dataset, err := w.admission.NextProvingDataset(ctx, w.datasetCursor)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if dataset != 0 {
		w.datasetCursor = dataset
		_, err := w.reconcileDataset(ctx, lease, dataset)
		return err
	}
	return nil
}

// Every consumed proof nonce is revisitable independently of the dataset's
// last successful proof. This includes reverts and cancellation transactions.
func (w *Worker) revalidateProof(ctx context.Context, lease fulfillmentstore.Lease) error {
	op, err := w.saved.NextResolvedProof(ctx, w.scope, w.proofCursor)
	if errors.Is(err, fulfillmentstore.ErrNotFound) {
		w.proofCursor = ""
		return nil
	}
	if err != nil {
		return err
	}
	canonical, err := w.chain.Canonical(ctx, op.Receipt.BlockNumber, common.HexToHash(op.Receipt.BlockHash))
	if err == nil && !canonical {
		err = w.saved.ClearProofReceipt(ctx, lease, op.Key, op.Receipt.BlockHash)
	}
	if err == nil {
		w.proofCursor = op.Key
	}
	return err
}

func (w *Worker) reconcileDataset(ctx context.Context, lease fulfillmentstore.Lease, dataset uint64) (bool, error) {
	key := proofDatasetPrefix + strconv.FormatUint(dataset, 10)
	state, rev, err := loadRecord[proofProgress](ctx, w.saved, w.scope, key)
	if err != nil {
		return false, err
	}
	if state.Active != "" {
		op, err := w.saved.GetProof(ctx, w.scope, state.Active)
		if err != nil {
			return false, err
		}
		if op.Receipt == nil && !op.Canceled {
			return true, w.executeProof(ctx, lease, op)
		}
		if op.Receipt != nil {
			canonical, err := w.chain.Canonical(ctx, op.Receipt.BlockNumber, common.HexToHash(op.Receipt.BlockHash))
			if err != nil {
				return false, err
			}
			if !canonical {
				return true, w.saved.ClearProofReceipt(ctx, lease, op.Key, op.Receipt.BlockHash)
			}
			var plan proofPlan
			if err := json.Unmarshal(op.Expected, &plan); err != nil {
				return false, err
			}
			if intendedEffect(op) && plan.Kind == proving.Prove {
				state.LastProof = op.Key
			}
		}
		state.Active = ""
		return true, saveRecord(ctx, w.saved, lease, key, rev, state)
	}
	plan, err := w.proving.Plan(ctx, dataset, w.source(dataset))
	if err != nil || plan.Action == nil {
		return false, err
	}
	state.Attempt++
	state.Active = fmt.Sprintf("proof/action/%s/%d", plan.Action.Key.Hex(), state.Attempt)
	if _, err := w.saved.GetProof(ctx, w.scope, state.Active); errors.Is(err, fulfillmentstore.ErrNotFound) {
		payload, err := json.Marshal(proofPlan{
			Dataset: dataset, Kind: plan.Action.Kind, SemanticKey: plan.Action.Key, ExpectedState: plan.Action.ExpectedState,
		})
		if err != nil {
			return false, err
		}
		call := store.Call{ChainID: w.chainCfg.ChainID.String(), Sender: w.chainCfg.Sender.Hex(), Target: w.chainCfg.Verifier.Hex(),
			Value: plan.Action.Value.String(), Data: plan.Action.Calldata, GasLimit: plan.Action.Gas}
		if _, err := w.saved.PrepareProof(ctx, lease, state.Active, call, payload); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	return true, saveRecord(ctx, w.saved, lease, key, rev, state)
}

func (w *Worker) source(dataset uint64) proving.Source {
	return func(ctx context.Context, pieceID uint64, piece evm.Piece, leaves []uint64) ([]witness.Proof, error) {
		member, err := w.admission.Membership(ctx, dataset, pieceID)
		if err != nil {
			return nil, err
		}
		if member.PieceCID != piece.CID || member.Provider != w.provider {
			return nil, errors.New("challenge does not match retained client-facing membership and Upload SP")
		}
		var route store.ProviderRoute
		if err := json.Unmarshal([]byte(member.Provider), &route); err != nil {
			return nil, err
		}
		return witness.Fetch(ctx, route.PieceURL(piece.CID), piece.CID, leaves)
	}
}

func intendedEffect(proof fulfillmentstore.Proof) bool {
	return proof.Receipt != nil && proof.Receipt.Success && proof.Signed != nil && proof.Receipt.TxHash == proof.Signed.Hash
}

func (w *Worker) executeProof(ctx context.Context, lease fulfillmentstore.Lease, op fulfillmentstore.Proof) error {
	var plan proofPlan
	if err := json.Unmarshal(op.Expected, &plan); err != nil {
		return err
	}
	value, ok := new(big.Int).SetString(op.Call.Value, 10)
	if !ok || value.Sign() < 0 || op.Call.ChainID != w.chainCfg.ChainID.String() ||
		common.HexToAddress(op.Call.Sender) != w.chainCfg.Sender || common.HexToAddress(op.Call.Target) != w.chainCfg.Verifier {
		return errors.New("proof transaction does not match configured execution scope")
	}
	action := proving.Action{Kind: plan.Kind, Key: plan.SemanticKey, ExpectedState: plan.ExpectedState,
		Calldata: op.Call.Data, Value: value, Gas: op.Call.GasLimit}
	if handled, err := w.reconcileProofBroadcast(ctx, lease, op, plan, action); handled || err != nil {
		return err
	}
	valid, err := w.proving.Check(ctx, action)
	if err != nil {
		return err
	}
	if !valid {
		if !op.Broadcast {
			return w.saved.CancelProof(ctx, lease, op.Key)
		}
		return w.replaceProofWithCancellation(ctx, lease, op, plan.Dataset)
	}
	var raw []byte
	if op.Signed != nil {
		raw = op.Signed.Raw
	} else {
		raw, err = w.signAndCheckpointProof(ctx, lease, op, action)
		if err != nil {
			return err
		}
	}
	// Mark the broadcast attempt before sending so recovery checks for receipts.
	if !op.Broadcast {
		if err := w.saved.MarkProofBroadcast(ctx, lease, op.Key); err != nil {
			return err
		}
	}
	return w.chain.Broadcast(ctx, raw)
}

// Reconcile the original transaction first, even when a cancellation is pending.
// With neither a receipt nor a saved replacement, the caller rechecks the proof.
func (w *Worker) reconcileProofBroadcast(ctx context.Context, lease fulfillmentstore.Lease, op fulfillmentstore.Proof, plan proofPlan, action proving.Action) (bool, error) {
	if op.Signed == nil || !op.Broadcast {
		return false, nil
	}
	included, err := w.proving.Receipt(ctx, common.HexToHash(op.Signed.Hash), action)
	if err != nil {
		return false, err
	}
	if included != nil {
		return true, w.recordProofOutcome(ctx, lease, op.Key, op.Signed.Hash, string(plan.Kind), plan.Dataset, included)
	}
	if op.Cancellation == nil {
		return false, nil
	}
	included, err = w.proving.ReceiptCancellation(ctx, common.HexToHash(op.Cancellation.Hash), plan.Dataset)
	if err != nil {
		return false, err
	}
	if included != nil {
		return true, w.recordProofOutcome(ctx, lease, op.Key, op.Cancellation.Hash, "cancel", plan.Dataset, included)
	}
	return true, w.chain.Broadcast(ctx, op.Cancellation.Raw)
}

func (w *Worker) replaceProofWithCancellation(ctx context.Context, lease fulfillmentstore.Lease, op fulfillmentstore.Proof, dataset uint64) error {
	data, gas, err := w.proving.Cancellation(ctx, dataset)
	if err != nil {
		return err
	}
	tx, err := w.chain.SignReplacement(ctx, op.Signed.Raw, data, gas)
	if err != nil {
		return err
	}
	// Save the replacement before sending so recovery can check or resend it.
	if err := w.saved.SaveProofCancellation(ctx, lease, op.Key, store.SignedTx{Hash: tx.Hash.Hex(), Raw: tx.Raw}); err != nil {
		return err
	}
	return w.chain.Broadcast(ctx, tx.Raw)
}

func (w *Worker) signAndCheckpointProof(ctx context.Context, lease fulfillmentstore.Lease, op fulfillmentstore.Proof, action proving.Action) ([]byte, error) {
	var nonce uint64
	if op.SenderNonce != nil {
		nonce = *op.SenderNonce
	} else {
		next, err := w.chain.SenderNonce(ctx)
		if err != nil {
			return nil, err
		}
		nonce, err = w.saved.ReserveProofNonce(ctx, lease, op.Key, next)
		if err != nil {
			return nil, err
		}
	}
	tx, err := w.chain.Sign(ctx, nonce, action.Calldata, action.Value, action.Gas)
	if err != nil {
		return nil, err
	}
	signed := store.SignedTx{Hash: tx.Hash.Hex(), Raw: tx.Raw}
	if err := w.saved.SaveProofSigned(ctx, lease, op.Key, signed); err != nil {
		return nil, err
	}
	return signed.Raw, nil
}

func (w *Worker) recordProofOutcome(ctx context.Context, lease fulfillmentstore.Lease, key, hash, kind string, dataset uint64, included *evm.Inclusion) error {
	record := fulfillmentstore.ProofReceipt{TxHash: hash, BlockHash: included.BlockHash.Hex(), BlockNumber: included.BlockNumber,
		Success: included.Success, Raw: included.Raw}
	if err := w.saved.RecordProofReceipt(ctx, lease, key, record); err != nil {
		return err
	}
	w.logger.InfoContext(ctx, "proving transaction outcome", "kind", kind, "dataset_id", dataset, "tx_hash", hash, "success", included.Success)
	return nil
}
