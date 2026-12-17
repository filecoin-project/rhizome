package proving

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5/pgtype"
)

const planPoll = 2 * time.Second

var errProofMembershipUnavailable = errors.New("proof dataset membership is not currently applicable")

func (w *Worker) advanceProving(ctx context.Context, lease Lease) error {
	chainID := w.chainCfg.ChainID
	pending, err := w.saved.hasOutstandingAction(ctx, lease)
	if err != nil {
		return err
	}
	if pending {
		return w.saved.Finish(ctx, lease, waitForWake)
	}
	basis, err := w.transactions.CurrentBasis(ctx, chainID)
	if err != nil {
		return err
	}
	incarnation, err := w.admission.CurrentDataset(ctx, chainID, lease.datasetID)
	if errors.Is(err, clientservice.ErrNotFound) {
		return w.saved.Finish(ctx, lease, waitForWake)
	}
	if err != nil {
		return err
	}
	action, err := w.proving.Plan(ctx, incarnation, w.source(incarnation))
	if err != nil {
		return err
	}
	if action == nil {
		return w.saved.Finish(ctx, lease, planPoll)
	}
	expected, err := action.PersistedState()
	if err != nil {
		return err
	}
	exact := action.Call()
	call := txmanager.Call{ChainID: chainID, Sender: strings.ToLower(w.chainCfg.Sender.Hex()),
		Target: strings.ToLower(w.chainCfg.Verifier.Hex()), Value: exact.Value, Data: exact.Data, GasLimit: exact.GasLimit}
	return w.saved.EnqueueAction(ctx, lease, w.admission, w.transactions, basis, incarnation, w.fwss,
		expected, action.Kind() == Prove, call)
}

func (w *Worker) restoreProof(ctx context.Context, id pgtype.UUID, call txmanager.Call) (*Action, clientservice.DatasetIncarnation, error) {
	op, err := w.saved.GetAction(ctx, id)
	if err != nil {
		return nil, clientservice.DatasetIncarnation{}, err
	}
	action, err := RestoreAction(op.Expected, Call{Data: call.Data, Value: call.Value, GasLimit: call.GasLimit})
	if err != nil {
		return action, op.Incarnation, err
	}
	assert.That(ctx, action.Dataset() == op.Incarnation.VerifierDatasetID, "restored proof action targets the retained verifier dataset",
		"action_dataset_id", action.Dataset(), "retained_dataset_id", op.Incarnation.VerifierDatasetID)
	return action, op.Incarnation, nil
}

func (w *Worker) CheckProof(ctx context.Context, id pgtype.UUID, call txmanager.Call) (bool, error) {
	action, original, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return false, err
	}
	valid, err := w.proving.Check(ctx, action, original)
	if err != nil || !valid {
		return false, err
	}
	current, err := w.admission.CurrentDataset(ctx, call.ChainID, original.DatasetID)
	if errors.Is(err, clientservice.ErrNotFound) || (err == nil && current != original) {
		// The RPC can be back on the original creation before Txmanager
		// confirms it. Missing or stale evidence cannot stop a sendable action.
		return false, errProofMembershipUnavailable
	}
	return err == nil, err
}

func (w *Worker) ProofReceipt(ctx context.Context, id pgtype.UUID, call txmanager.Call, attempt evm.Signed, nonce uint64, cancellation bool) (*evm.Inclusion, error) {
	if cancellation {
		op, err := w.saved.GetAction(ctx, id)
		if err != nil {
			return nil, err
		}
		return w.proving.ReceiptCancellation(ctx, attempt, w.chainCfg.ChainID, nonce, op.Incarnation.VerifierDatasetID)
	}
	action, original, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, err
	}
	return w.proving.Receipt(ctx, attempt, w.chainCfg.ChainID, nonce, action, original)
}

func (w *Worker) ProofCancellation(ctx context.Context, id pgtype.UUID, call txmanager.Call) ([]byte, uint64, error) {
	action, _, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, 0, err
	}
	return w.proving.Cancellation(ctx, action.Dataset())
}
