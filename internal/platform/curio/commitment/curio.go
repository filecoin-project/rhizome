package commitment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
)

const dataSetsPath = "/pdp/data-sets"

func (op Operation) valid() bool {
	return op.DataSetID != 0 && len(op.Body) != 0 && op.PieceCount > 0 && op.PieceCount <= maxCalldata/128
}

func (op Operation) submitPath() string {
	return dataSetsPath + "/" + strconv.FormatUint(op.DataSetID, 10) + "/pieces"
}

func (op Operation) statusPath(hash common.Hash) string {
	return op.submitPath() + "/added/" + hash.Hex()
}

// Submit issues one POST of the persisted body and returns the status key
// from its 201 Location. Only the caller decides when to issue the request.
func (c *Client) Submit(ctx context.Context, op Operation) (common.Hash, error) {
	if !op.valid() {
		return common.Hash{}, errors.New("invalid frozen backend operation")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+op.submitPath(), bytes.NewReader(op.Body))
	if err != nil {
		return common.Hash{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return common.Hash{}, fmt.Errorf("submit Curio add: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return common.Hash{}, fmt.Errorf("submit Curio add: HTTP %d", resp.StatusCode)
	}
	location := resp.Header.Values("Location")
	if len(location) == 1 {
		u, err := url.Parse(location[0])
		if err == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" {
			path := u.EscapedPath()
			if len(path) >= 66 {
				hash, err := parseHash(path[len(path)-66:])
				if err == nil && path == op.statusPath(hash) {
					return hash, nil
				}
			}
		}
	}
	return common.Hash{}, errors.New("Curio submit result lacks the expected status Location")
}

func parseHash(text string) (common.Hash, error) {
	var hash common.Hash
	if err := hash.UnmarshalText([]byte(text)); err != nil || hash == (common.Hash{}) {
		return common.Hash{}, errors.New("invalid Curio transaction hash")
	}
	return hash, nil
}

// Observe reads only the saved Curio status resource. Negative results are
// signals about the attempt, not a verdict about any previous confirmation.
func (c *Client) Observe(ctx context.Context, op Operation, original common.Hash) (Observation, error) {
	if original == (common.Hash{}) {
		return Observation{}, nil
	}
	if !op.valid() {
		return Observation{}, errors.New("invalid frozen backend operation")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+op.statusPath(original), nil)
	if err != nil {
		return Observation{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Observation{}, fmt.Errorf("read Curio add status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Observation{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Observation{}, fmt.Errorf("read Curio add status: HTTP %d", resp.StatusCode)
	}
	var wire struct {
		TxHash            string    `json:"txHash"`
		ConfirmedTxHash   string    `json:"confirmedTxHash"`
		TxStatus          string    `json:"txStatus"`
		DataSetID         uint64    `json:"dataSetId"`
		AddMessageOK      *bool     `json:"addMessageOk"`
		PiecesAdded       bool      `json:"piecesAdded"`
		PieceCount        int       `json:"pieceCount"`
		ConfirmedPieceIDs []*uint64 `json:"confirmedPieceIds"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 64<<10))
	if err := decoder.Decode(&wire); err != nil {
		return Observation{}, fmt.Errorf("decode Curio add status: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return Observation{}, errors.New("invalid trailing data in Curio status response")
	}
	if wire.DataSetID != op.DataSetID || wire.PieceCount != op.PieceCount {
		return Observation{}, errors.New("Curio status does not match the backend dataset and piece count")
	}
	if got, err := parseHash(wire.TxHash); err != nil || got != original {
		return Observation{}, errors.New("Curio status refers to a different original transaction")
	}
	// A terminal status belongs to the validated original attempt even when
	// Curio has no confirmed hash. Only the nonce audit can retire coverage.
	switch wire.TxStatus {
	case "pending":
		return Observation{}, nil
	case "reorged", "failed":
		return Observation{Failed: true}, nil
	case "confirmed":
		if wire.AddMessageOK != nil && !*wire.AddMessageOK {
			if wire.PiecesAdded || len(wire.ConfirmedPieceIDs) != 0 {
				return Observation{}, errors.New("Curio reverted status contradicts its reported result")
			}
			return Observation{Failed: true}, nil
		}
		if wire.AddMessageOK == nil || !wire.PiecesAdded {
			return Observation{}, nil // Curio has not finished applying the outcome.
		}
	default:
		return Observation{}, fmt.Errorf("unrecognized Curio transaction status %q", wire.TxStatus)
	}
	if len(wire.ConfirmedPieceIDs) != op.PieceCount {
		return Observation{}, errors.New("Curio confirmed status lacks the expected piece assignments")
	}
	// Skiff can publish inferred assignments without observing a transaction.
	if wire.ConfirmedTxHash == "" {
		return Observation{}, nil
	}
	confirmed, err := parseHash(wire.ConfirmedTxHash)
	if err != nil {
		return Observation{}, err
	}
	ids := wire.ConfirmedPieceIDs
	if ids[0] == nil || uint64(len(ids)-1) > math.MaxUint64-*ids[0] {
		return Observation{}, errors.New("Curio confirmed status lacks ordered piece assignments")
	}
	first := *ids[0]
	for i, id := range ids {
		if id == nil || *id != first+uint64(i) {
			return Observation{}, errors.New("Curio confirmed status lacks ordered piece assignments")
		}
	}
	return Observation{TxHash: confirmed, FirstID: first}, nil
}
