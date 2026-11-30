package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
)

type status struct {
	BackendDatasetID string            `json:"backendDatasetId,omitempty"`
	Placements       []placementStatus `json:"placements"`
	Proofs           []proofStatus     `json:"proofs"`
}

type proofStatus struct {
	DatasetID string `json:"datasetId"`
	TxHash    string `json:"txHash"`
}

// Status is the admin-only disposable devnet view. It never exports signed
// authorization, provider request data, or unconfirmed work as a placement.
func (w *Worker) Status(rw http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
	defer cancel()
	out, err := w.readStatus(ctx)
	if err != nil {
		http.Error(rw, "fulfillment evidence unavailable", http.StatusServiceUnavailable)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(rw).Encode(out)
}

func (w *Worker) readStatus(ctx context.Context) (status, error) {
	out := status{Proofs: []proofStatus{}}
	placement, err := w.readPlacementEvidence(ctx)
	if err != nil {
		return out, err
	}
	out.BackendDatasetID, out.Placements = placement.DatasetID, placement.Placements
	rows, err := w.saved.List(ctx, w.scope, proofDatasetPrefix, 128)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		var progress proofProgress
		if err := json.Unmarshal(row.Value, &progress); err != nil {
			return out, err
		}
		if progress.LastProof == "" {
			continue
		}
		op, err := w.saved.GetProof(ctx, w.scope, progress.LastProof)
		if errors.Is(err, fulfillmentstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		if !intendedEffect(op) {
			continue
		}
		canonical, err := w.chain.Canonical(ctx, op.Receipt.BlockNumber, common.HexToHash(op.Receipt.BlockHash))
		if err != nil {
			return out, err
		}
		if !canonical {
			continue
		}
		action, err := w.restoreProof(op)
		if err != nil {
			return out, err
		}
		out.Proofs = append(out.Proofs, proofStatus{DatasetID: strconv.FormatUint(action.Dataset(), 10), TxHash: op.Receipt.TxHash})
	}
	return out, nil
}
