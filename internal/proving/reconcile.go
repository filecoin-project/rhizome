package proving

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"

	"github.com/filecoin-project/rhizome/internal/clientservice"

	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5/pgtype"
)

const planPoll = 2 * time.Second

func (w *Worker) discoverDataset(ctx context.Context) error {
	dataset, err := w.admission.NextProvingDataset(ctx, w.chainCfg.ChainID.String(), strings.ToLower(w.chainCfg.FWSS.Hex()), w.datasetCursor)
	if errors.Is(err, clientservice.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := w.saved.RegisterDataset(ctx, w.scope, w.chainCfg.ChainID.String(), strings.ToLower(w.chainCfg.FWSS.Hex()), dataset); err != nil {
		return err
	}
	w.datasetCursor = dataset
	return nil
}

func (w *Worker) managesDataset(ctx context.Context, dataset uint64) (bool, error) {
	current, err := w.admission.NextProvingDataset(ctx, w.chainCfg.ChainID.String(), strings.ToLower(w.chainCfg.FWSS.Hex()), dataset-1)
	if errors.Is(err, clientservice.ErrNotFound) {
		return false, nil
	}
	return current == dataset, err
}

func (w *Worker) advanceProving(ctx context.Context, lease Lease) error {
	chainID := w.chainCfg.ChainID.String()
	planAllowed, err := w.saved.ReconcileOutcome(ctx, lease, w.transactions, chainID)
	if err != nil || !planAllowed {
		return err
	}
	basis, err := w.transactions.CurrentBasis(ctx, chainID)
	if err != nil {
		return err
	}
	managed, err := w.managesDataset(ctx, lease.Dataset)
	if err != nil {
		return err
	}
	if !managed {
		return w.saved.Finish(ctx, lease, planPoll)
	}
	plan, err := w.proving.Plan(ctx, lease.Dataset, w.source(lease.Dataset))
	if err != nil {
		return err
	}
	if plan.Action == nil {
		return w.saved.Finish(ctx, lease, planPoll)
	}
	action := plan.Action
	expected, err := action.PersistedState()
	if err != nil {
		return err
	}
	exact := action.Call()
	call := txmanager.Call{ChainID: chainID, Sender: strings.ToLower(w.chainCfg.Sender.Hex()),
		Target: strings.ToLower(w.chainCfg.Verifier.Hex()), Value: exact.Value.String(), Data: exact.Data, GasLimit: exact.GasLimit}
	return w.saved.EnqueueAction(ctx, lease, w.transactions, basis, action.Key().Hex(), expected, action.Kind() == Prove, call)
}

func (w *Worker) ProofScope() string { return w.scope }

func (w *Worker) restoreProof(ctx context.Context, id pgtype.UUID, call txmanager.Call) (*Action, error) {
	op, err := w.saved.GetAction(ctx, w.scope, id)
	if err != nil {
		return nil, err
	}
	var key common.Hash
	if err := key.UnmarshalText([]byte(op.Key)); err != nil {
		return nil, err
	}
	value, ok := new(big.Int).SetString(call.Value, 10)
	if !ok {
		return nil, errors.New("invalid retained proving value")
	}
	action, err := RestoreAction(key, op.Expected, Call{Data: call.Data, Value: value, GasLimit: call.GasLimit})
	if err == nil && action.Dataset() != op.Dataset {
		return nil, errors.New("proof action does not match registered dataset")
	}
	return action, err
}

func (w *Worker) CheckProof(ctx context.Context, id pgtype.UUID, call txmanager.Call) (bool, error) {
	action, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return false, err
	}
	managed, err := w.managesDataset(ctx, action.Dataset())
	if err != nil || !managed {
		return false, err
	}
	return w.proving.Check(ctx, action)
}

func (w *Worker) ProofReceipt(ctx context.Context, id pgtype.UUID, call txmanager.Call, hash common.Hash, cancellation bool) (*evm.Inclusion, error) {
	action, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, err
	}
	if cancellation {
		return w.proving.ReceiptCancellation(ctx, hash, action.Dataset())
	}
	return w.proving.Receipt(ctx, hash, action)
}

func (w *Worker) ProofCancellation(ctx context.Context, id pgtype.UUID, call txmanager.Call) ([]byte, uint64, error) {
	action, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, 0, err
	}
	return w.proving.Cancellation(ctx, action.Dataset())
}
