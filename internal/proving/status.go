package proving

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

type status struct {
	Proofs []proofStatus `json:"proofs"`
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
	rows, err := w.saved.latestApplicableProofs(ctx, w.chainCfg.ChainID, w.scope)
	if err != nil {
		return status{}, err
	}
	out := status{Proofs: make([]proofStatus, len(rows))}
	for i, row := range rows {
		out.Proofs[i] = proofStatus{DatasetID: strconv.FormatUint(row.VerifierDatasetID, 10), TxHash: row.TxHash}
	}
	return out, nil
}
