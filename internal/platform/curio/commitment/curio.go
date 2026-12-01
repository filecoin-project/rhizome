package commitment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
)

const dataSetsPath = "/pdp/data-sets"

func (op Operation) valid() bool {
	if op.Nonce == 0 || len(op.Body) == 0 || len(op.Calldata) < 4 || op.Value == nil || op.Value.Sign() < 0 {
		return false
	}
	switch op.Kind {
	case Create:
		return op.DataSetID == 0 && op.Nonce == op.ClientDataSetID && len(op.PieceCIDs) == 0
	case Add:
		return op.DataSetID != 0 && op.ClientDataSetID != 0 && op.Nonce != op.ClientDataSetID && len(op.PieceCIDs) != 0 && op.CreationBlockHash != (common.Hash{})
	default:
		return false
	}
}

func (op Operation) submitPath() string {
	if op.Kind == Create {
		return dataSetsPath
	}
	return dataSetsPath + "/" + strconv.FormatUint(op.DataSetID, 10) + "/pieces"
}

func (op Operation) statusPath(hash common.Hash) string {
	if op.Kind == Create {
		return dataSetsPath + "/created/" + hash.Hex()
	}
	return op.submitPath() + "/added/" + hash.Hex()
}

// Submit posts the already-persisted JSON unchanged. The caller may retry it
// on a bounded schedule after an ambiguous result and re-observation with no
// known success or pending hash. FWSS caps this at one successful effect, not
// one Curio transaction: an overlapping attempt can still revert and cost gas.
// A consumed nonce must be observed, not retried to try to repair Curio status.
func (c *Client) Submit(ctx context.Context, op Operation) (common.Hash, error) {
	if !op.valid() {
		return common.Hash{}, errors.New("invalid frozen backend operation")
	}
	view, err := c.unusedNonce(ctx, op.Nonce)
	if err != nil {
		return common.Hash{}, err
	}
	if op.Kind == Add {
		if err := c.checkCreation(ctx, view, op.CreationBlockNumber, op.CreationBlockHash); err != nil {
			return common.Hash{}, err
		}
		if err := c.checkDataset(ctx, view, op.DataSetID, op.ClientDataSetID); err != nil {
			return common.Hash{}, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+op.submitPath(), bytes.NewReader(op.Body))
	if err != nil {
		return common.Hash{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return common.Hash{}, fmt.Errorf("submit Curio %s: %w", op.Kind, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return common.Hash{}, fmt.Errorf("submit Curio %s: HTTP %d", op.Kind, resp.StatusCode)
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

type status struct {
	confirmedHash  common.Hash
	final, applied bool
	retryable      bool
	datasetID      uint64
	pieceIDs       []uint64
}

func (s status) tracks(inclusion *Inclusion) bool {
	return s.final && s.confirmedHash == inclusion.TxHash && s.applied == inclusion.Success &&
		(!s.applied || s.datasetID == inclusion.DataSetID && slices.Equal(s.pieceIDs, inclusion.PieceIDs))
}

// ProviderRetryable is positive only when Curio reports that its correlated
// original attempt failed or was orphaned. A 404 (including a lost tracking
// row), pending status, or stale confirmation is not a drop signal. Call
// Observe first to check chain effects; Submit checks the nonce again.
func (c *Client) ProviderRetryable(ctx context.Context, op Operation, original common.Hash) (bool, error) {
	if !op.valid() || original == (common.Hash{}) {
		return false, errors.New("invalid backend status identity")
	}
	provider, err := c.readStatus(ctx, op, original)
	return provider.retryable, err
}

func (c *Client) readStatus(ctx context.Context, op Operation, hash common.Hash) (status, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+op.statusPath(hash), nil)
	if err != nil {
		return status{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return status{}, fmt.Errorf("read Curio %s status: %w", op.Kind, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return status{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return status{}, fmt.Errorf("read Curio %s status: HTTP %d", op.Kind, resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 64<<10))
	var original, confirmed, txStatus string
	var ok *bool
	var applied bool
	var dataset *uint64
	var ids []uint64
	if op.Kind == Create {
		var wire pdphttp.CreateStatus
		if err := decoder.Decode(&wire); err != nil {
			return status{}, fmt.Errorf("decode Curio create status: %w", err)
		}
		original, confirmed, txStatus, ok, applied, dataset = wire.CreateMessageHash, wire.ConfirmedTxHash, wire.TxStatus, wire.OK, wire.DataSetCreated, wire.DataSetID
	} else {
		var wire struct {
			pdphttp.AddStatus
			DataSetID *uint64 `json:"dataSetId"`
		}
		if err := decoder.Decode(&wire); err != nil {
			return status{}, fmt.Errorf("decode Curio add status: %w", err)
		}
		original, confirmed, txStatus, ok, applied, dataset, ids = wire.TxHash, wire.ConfirmedTxHash, wire.TxStatus, wire.AddMessageOK, wire.PiecesAdded, wire.DataSetID, wire.ConfirmedPieceIDs
		if dataset == nil || *dataset != op.DataSetID {
			return status{}, errors.New("Curio status refers to a different dataset")
		}
	}
	if got, err := parseHash(original); err != nil || got != hash {
		return status{}, errors.New("Curio status refers to a different original transaction")
	}
	out := status{confirmedHash: hash, retryable: txStatus == "failed" || txStatus == "reorged"}
	if confirmed != "" {
		out.confirmedHash, err = parseHash(confirmed)
		if err != nil {
			return status{}, err
		}
	}
	if txStatus == "confirmed" && ok != nil && *ok == applied && (!applied || dataset != nil) {
		out.final, out.applied, out.pieceIDs = true, applied, ids
		if dataset != nil {
			out.datasetID = *dataset
		}
	}
	return out, nil
}
