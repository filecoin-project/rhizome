package fulfillment

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
)

type placementEvidence struct {
	DatasetID  string
	Placements []placementStatus
}

type placementStatus struct {
	CID     string `json:"cid"`
	PieceID string `json:"pieceId"`
	TxHash  string `json:"txHash"`
}

func (w *Worker) readPlacementEvidence(ctx context.Context) (placementEvidence, error) {
	out := placementEvidence{Placements: []placementStatus{}}
	create, _, err := loadRecord[backendSlot](ctx, w.saved, w.scope, backendCreateKey)
	if err != nil || create.Inclusion == nil {
		return out, err
	}
	creation := create.Inclusion
	current, err := w.backend.CreationReady(ctx, creation)
	if err != nil || !current {
		return out, err
	}

	out.DatasetID = strconv.FormatUint(creation.DataSetID, 10)
	rows, err := w.saved.List(ctx, w.scope, datasetPlacementPrefix(creation.DataSetID), 128)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		var placement backendSlot
		if err := json.Unmarshal(row.Value, &placement); err != nil {
			return out, err
		}
		included := placement.Inclusion
		if included == nil || !included.Success || !included.ProviderTracked || included.DataSetID != creation.DataSetID {
			continue
		}
		canonical, err := w.backend.Canonical(ctx, included)
		if err != nil {
			return out, err
		}
		if !canonical {
			continue
		}
		pieces := placement.Operation.PieceCIDs
		if len(included.PieceIDs) != len(pieces) {
			return out, errors.New("placement evidence does not cover its committed pieces")
		}
		if len(pieces) == 0 {
			continue
		}
		txHash := included.TxHash.Hex()
		for i, cid := range pieces {
			out.Placements = append(out.Placements, placementStatus{
				CID:     cid,
				PieceID: strconv.FormatUint(included.PieceIDs[i], 10),
				TxHash:  txHash,
			})
		}
	}
	return out, nil
}
