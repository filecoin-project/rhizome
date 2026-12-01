package fulfillment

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
	out := status{Proofs: []proofStatus{}}
	rows, err := w.saved.LatestAppliedProofs(ctx, w.scope)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		req, err := w.transactions.GetRequest(ctx, row.RequestID)
		if err != nil {
			return out, err
		}
		evidence := req.Outcome
		if evidence.Revision != row.Revision || evidence.Receipt == nil || !evidence.Receipt.Success || evidence.Canceled {
			continue
		}
		out.Proofs = append(out.Proofs, proofStatus{DatasetID: strconv.FormatUint(row.Dataset, 10), TxHash: evidence.Receipt.TxHash})
	}
	return out, nil
}
