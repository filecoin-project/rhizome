package proving

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5/pgtype"
)

const planPoll = 2 * time.Second

var errProofMembershipUnavailable = errors.New("proof dataset membership is not currently applicable")

func (w *Worker) advanceProving(ctx context.Context, lease Lease) error {
	chainID := w.chainCfg.ChainID
	planAllowed, err := w.saved.ReconcileOutcome(ctx, lease, w.transactions)
	if err != nil || !planAllowed {
		return err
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
	plan, err := w.proving.Plan(ctx, incarnation, w.source(incarnation))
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
		Target: strings.ToLower(w.chainCfg.Verifier.Hex()), Value: exact.Value, Data: exact.Data, GasLimit: exact.GasLimit}
	return w.saved.EnqueueAction(ctx, lease, w.admission, w.transactions, basis, incarnation, w.fwss, w.scope,
		action.Key().Hex(), expected, action.Kind() == Prove, call)
}

func (w *Worker) ProofScope() string { return w.scope }

func (w *Worker) restoreProof(ctx context.Context, id pgtype.UUID, call txmanager.Call) (*Action, clientservice.DatasetIncarnation, error) {
	op, err := w.saved.GetAction(ctx, w.scope, id)
	if err != nil {
		return nil, clientservice.DatasetIncarnation{}, err
	}
	var key common.Hash
	if err := key.UnmarshalText([]byte(op.Key)); err != nil {
		return nil, clientservice.DatasetIncarnation{}, err
	}
	action, err := RestoreAction(key, op.Expected, Call{Data: call.Data, Value: call.Value, GasLimit: call.GasLimit})
	if err == nil && action.Dataset() != op.Incarnation.VerifierDatasetID {
		return nil, clientservice.DatasetIncarnation{}, errors.New("proof action does not match the retained verifier dataset")
	}
	return action, op.Incarnation, err
}

func sameCreation(a, b clientservice.DatasetIncarnation) bool {
	return a.DatasetID == b.DatasetID && a.VerifierDatasetID == b.VerifierDatasetID &&
		a.CreationBlock == b.CreationBlock && a.CreationHash == b.CreationHash && a.CreationTx == b.CreationTx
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
	if errors.Is(err, clientservice.ErrNotFound) || (err == nil && !sameCreation(current, original)) {
		// The RPC can be back on the original creation before Client catches
		// up. A missing or stale projection cannot stop a sendable action.
		return false, errProofMembershipUnavailable
	}
	return err == nil, err
}

func (w *Worker) ProofReceipt(ctx context.Context, id pgtype.UUID, call txmanager.Call, hash common.Hash, cancellation bool) (*evm.Inclusion, error) {
	action, original, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, err
	}
	if cancellation {
		return w.proving.ReceiptCancellation(ctx, hash, action.Dataset())
	}
	return w.proving.Receipt(ctx, hash, action, original)
}

func (w *Worker) ProofCancellation(ctx context.Context, id pgtype.UUID, call txmanager.Call) ([]byte, uint64, error) {
	action, _, err := w.restoreProof(ctx, id, call)
	if err != nil {
		return nil, 0, err
	}
	return w.proving.Cancellation(ctx, action.Dataset())
}
