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
	"github.com/filecoin-project/rhizome/internal/uint256"
)

const dataSetsPath = "/pdp/data-sets"

func (op Operation) valid() bool {
	return op.Nonce != 0 && len(op.Body) != 0 &&
		op.DataSetID != 0 && uint256.FromUint64(op.Nonce) != op.ClientDataSetID &&
		op.PieceCount > 0 && op.PieceCount <= maxCalldata/128
}

func (op Operation) submitPath() string {
	return dataSetsPath + "/" + strconv.FormatUint(op.DataSetID, 10) + "/pieces"
}

func (op Operation) statusPath(hash common.Hash) string {
	return op.submitPath() + "/added/" + hash.Hex()
}

// Submit issues one POST of the persisted body and returns the status key
// from its 201 Location. Only the caller decides when to issue the request.
func (c *Client) Submit(ctx context.Context, op Operation, creation *Inclusion) (common.Hash, error) {
	if !op.valid() {
		return common.Hash{}, errors.New("invalid frozen backend operation")
	}
	if !creation.isRegisteredCreation() ||
		creation.DataSetID != op.DataSetID || creation.ClientDataSetID != op.ClientDataSetID {
		return common.Hash{}, ErrDatasetNotReady
	}
	if err := c.checkCreation(ctx, creation); err != nil {
		return common.Hash{}, err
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

// Observe consults only the saved status key. Curio supplies the result;
// chain evidence verifies the registered creation and locates the reported
// confirmation's canonical block.
func (c *Client) Observe(ctx context.Context, op Operation, original common.Hash, creation, previous *Inclusion) (Observation, error) {
	if original == (common.Hash{}) {
		return Observation{}, nil
	}
	if !op.valid() {
		return Observation{}, errors.New("invalid frozen backend operation")
	}
	if !creation.isRegisteredCreation() ||
		creation.DataSetID != op.DataSetID || creation.ClientDataSetID != op.ClientDataSetID {
		return Observation{}, ErrDatasetNotReady
	}
	if err := c.checkCreationAnchor(ctx, creation); err != nil {
		return Observation{}, err
	}
	// Recheck a known anchor before GET: an unavailable status endpoint
	// (including a request timeout) must not hide a proven reorg.
	anchorKnown := true
	var anchorErr error
	if previous != nil && previous.BlockHash != (common.Hash{}) {
		block, err := c.priorInclusionBlock(ctx, previous.BlockNumber)
		if block != nil && block.Hash != previous.BlockHash {
			// A re-included AddPieces transaction can have different piece
			// IDs. Do not observe it again through the old provider status.
			return Observation{Orphaned: true, Failed: true}, nil
		}
		anchorKnown, anchorErr = block != nil, err
	}
	state, err := c.readStatus(ctx, op, original, previous)
	if err != nil {
		return Observation{}, err
	}
	if state.Failed || state.Orphaned {
		return state, nil
	}
	if !anchorKnown || state.Inclusion == nil {
		return Observation{}, anchorErr
	}
	inclusion := state.Inclusion
	if previous != nil && previous.BlockHash != (common.Hash{}) && inclusion.TxHash == previous.TxHash {
		inclusion.BlockHash, inclusion.BlockNumber = previous.BlockHash, previous.BlockNumber
		return state, nil
	}
	block, err := c.confirmedBlock(ctx, inclusion.TxHash)
	if err != nil || block == nil {
		return Observation{}, err
	}
	// A fork while fetching status or its receipt may have placed the Add
	// on a replacement dataset with the same numeric ID.
	if err := c.checkCreationAnchor(ctx, creation); err != nil {
		return Observation{}, err
	}
	if uint64(*block.Number) < creation.BlockNumber {
		return Observation{}, errors.New("backend confirmation predates its registered creation")
	}
	inclusion.BlockHash, inclusion.BlockNumber = block.Hash, uint64(*block.Number)
	return state, nil
}

func (c *Client) readStatus(ctx context.Context, op Operation, hash common.Hash, previous *Inclusion) (Observation, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+op.statusPath(hash), nil)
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
	if got, err := parseHash(wire.TxHash); err != nil || got != hash {
		return Observation{}, errors.New("Curio status refers to a different original transaction")
	}
	var confirmed common.Hash
	if wire.ConfirmedTxHash != "" {
		confirmed, err = parseHash(wire.ConfirmedTxHash)
		if err != nil {
			return Observation{}, err
		}
	}
	terminal := func(failed bool) Observation {
		if previous == nil {
			return Observation{Failed: true}
		}
		// The original hash is the wait row's key, not the hash that
		// this status invalidates. Do not retire a previous inclusion
		// based on an unbound status or one tied to another replacement.
		if confirmed == (common.Hash{}) || confirmed != previous.TxHash {
			return Observation{}
		}
		return Observation{Failed: failed, Orphaned: true}
	}
	switch wire.TxStatus {
	case "pending":
		return Observation{}, nil
	case "reorged":
		// The wait row can change independently of the applied flags.
		return terminal(false), nil
	case "failed":
		return terminal(true), nil
	case "confirmed":
		if wire.AddMessageOK != nil && !*wire.AddMessageOK {
			if wire.PiecesAdded || len(wire.ConfirmedPieceIDs) != 0 {
				return Observation{}, errors.New("Curio reverted status contradicts its reported result")
			}
			return terminal(true), nil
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
	// Skiff can publish inferred assignments as confirmed without having
	// observed an actual transaction. Only its explicit hash can anchor Add.
	if confirmed == (common.Hash{}) {
		return Observation{}, nil
	}
	ids := make([]uint64, op.PieceCount)
	for i, id := range wire.ConfirmedPieceIDs {
		if id == nil || i > 0 && (ids[i-1] == math.MaxUint64 || *id != ids[i-1]+1) {
			return Observation{}, errors.New("Curio confirmed status lacks ordered piece assignments")
		}
		ids[i] = *id
	}
	return Observation{Inclusion: &Inclusion{TxHash: confirmed, DataSetID: wire.DataSetID,
		ClientDataSetID: op.ClientDataSetID, PieceIDs: ids, Success: true}}, nil
}
