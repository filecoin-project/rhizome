package evm

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/contractevents"
)

// Request is the legacy Synapse wire authorization after HTTP authentication.
// A nil DataSetID selects combined creation and addition; zero is not an append ID.
type Request struct {
	Payer     common.Address
	DataSetID *big.Int
	PieceCIDs []string
	ExtraData []byte
}

type Authorization struct {
	Payer           common.Address
	DataSetID       *big.Int
	ClientDataSetID *big.Int
	AddNonce        *big.Int
	CreateNonce     *big.Int
	Pieces          []Piece
	Calldata        []byte
	Value           *big.Int
	Binding         []byte
	View            View
}

type addPayload struct {
	nonce     *big.Int
	keys      [][]string
	values    [][]string
	signature []byte
}

type createPayload struct {
	payer     common.Address
	clientID  *big.Int
	keys      []string
	values    []string
	signature []byte
}

// Filecoin's 64 KiB invoke message cap leaves 128 bytes for envelope/signature
// and three bytes for the CBOR byte-string length at this size (as in Curio).
const maxCalldataSize = 64<<10 - 128 - 3

// RequestAddNonce only locates a candidate replay. It does not authorize it.
func RequestAddNonce(req Request) (*big.Int, error) {
	_, wire, err := payloadWires(req.DataSetID == nil, req.ExtraData)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(wire[:32]), nil
}

// Authorize verifies an EOA-backed request and resolves state needed only for
// a new admission. In particular, an append's signed client dataset ID is
// interpreted in the configured FWSS listener, not supplied by the wire caller.
func (a *Adapter) Authorize(ctx context.Context, req Request) (Authorization, error) {
	if req.DataSetID != nil && !validID(req.DataSetID) {
		return Authorization{}, fmt.Errorf("%w: invalid append dataset ID", ErrInvalidRequest)
	}
	view, err := a.latestView(ctx)
	if err != nil {
		return Authorization{}, err
	}
	var clientID *big.Int
	if req.DataSetID != nil {
		listener, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetListener(req.DataSetID)}, contractevents.PDP.UnpackGetDataSetListener)
		if err != nil {
			if dataSetNotLive(err) {
				return Authorization{}, fmt.Errorf("%w: append dataset is not live", ErrInvalidRequest)
			}
			return Authorization{}, err
		}
		if listener != a.cfg.FWSS {
			return Authorization{}, fmt.Errorf("%w: dataset listener is not the configured FWSS", ErrInvalidRequest)
		}
		info, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.FWSS, Data: contractevents.FWSS.PackGetDataSet(req.DataSetID)}, contractevents.FWSS.UnpackGetDataSet)
		if err != nil {
			return Authorization{}, err
		}
		if info.PdpRailId.Sign() == 0 || info.Payer != req.Payer || info.Payee != a.cfg.Payee || info.DataSetId.Cmp(req.DataSetID) != 0 {
			return Authorization{}, fmt.Errorf("%w: dataset does not belong to this payer and provider route", ErrInvalidRequest)
		}
		clientID = info.ClientDataSetId
	}

	auth, err := a.AuthorizeReplay(req, clientID)
	if err != nil {
		return Authorization{}, err
	}
	if req.DataSetID == nil {
		deposit, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackFILCLEANUPDEPOSIT()}, contractevents.PDP.UnpackFILCLEANUPDEPOSIT)
		if err != nil {
			return Authorization{}, err
		}
		auth.Value = deposit
	}
	auth.View = view
	return auth, nil
}

// AuthorizeReplay verifies the complete signed envelope with no live chain
// calls. For append, use the retained, previously verified client dataset ID.
// For combined creation, supply nil and reuse the retained transaction value.
func (a *Adapter) AuthorizeReplay(req Request, retainedClientDataSetID *big.Int) (Authorization, error) {
	if req.Payer == (common.Address{}) || len(req.PieceCIDs) == 0 || len(req.PieceCIDs) > maxCalldataSize/128 {
		return Authorization{}, fmt.Errorf("%w: payer and a bounded nonempty piece list are required", ErrInvalidRequest)
	}
	combined := req.DataSetID == nil
	created, add, err := decodePayloads(combined, req.ExtraData)
	if err != nil {
		return Authorization{}, err
	}
	if len(add.keys) != 0 && len(add.keys) != len(req.PieceCIDs) {
		return Authorization{}, fmt.Errorf("%w: metadata must align with the ordered pieces", ErrInvalidRequest)
	}
	setID, clientID, listener := req.DataSetID, retainedClientDataSetID, common.Address{}
	auth := Authorization{Payer: req.Payer, AddNonce: add.nonce}
	var createHash common.Hash
	if combined {
		if clientID != nil || created.payer != req.Payer || created.clientID.Cmp(add.nonce) == 0 {
			return Authorization{}, fmt.Errorf("%w: invalid combined payer or colliding FWSS nonce claims", ErrInvalidRequest)
		}
		setID, clientID, listener = new(big.Int), created.clientID, a.cfg.FWSS
		createHash = hashCreate(clientID, a.cfg.Payee, created)
		if !a.verify(req.Payer, createHash, created.signature) {
			return Authorization{}, fmt.Errorf("%w: create signature does not authorize this payer and payee", ErrInvalidRequest)
		}
		auth.CreateNonce = clientID
	} else {
		if !validID(setID) || !validUint256(clientID) {
			return Authorization{}, fmt.Errorf("%w: invalid append dataset binding", ErrInvalidRequest)
		}
		auth.DataSetID = new(big.Int).Set(setID)
		auth.Value = new(big.Int)
	}

	auth.Pieces = make([]Piece, len(req.PieceCIDs))
	cids := make([]contractevents.CidsCid, len(req.PieceCIDs))
	for i, text := range req.PieceCIDs {
		piece, err := DecodePieceCID(text)
		if err != nil {
			return Authorization{}, fmt.Errorf("piece %d: %w", i, err)
		}
		auth.Pieces[i], cids[i] = piece, contractevents.CidsCid{Data: piece.Bytes}
	}
	addHash := hashAdd(clientID, cids, add)
	if !a.verify(req.Payer, addHash, add.signature) {
		return Authorization{}, fmt.Errorf("%w: add signature does not authorize this payer and ordered content", ErrInvalidRequest)
	}
	auth.Calldata = contractevents.PDP.PackAddPieces(setID, listener, cids, req.ExtraData)
	if len(auth.Calldata) > maxCalldataSize {
		return Authorization{}, fmt.Errorf("%w: addPieces exceeds the Filecoin message limit", ErrInvalidRequest)
	}
	auth.ClientDataSetID = new(big.Int).Set(clientID)
	// The two typed hashes commit to ordered contents and the exact metadata
	// shape. Add the unsigned routing/authentication facts and an explicit version.
	var setWord [32]byte
	setID.FillBytes(setWord[:])
	auth.Binding = crypto.Keccak256([]byte("rhizome:legacy-fwss-commit:v1"), a.domain[:], a.cfg.Verifier[:], a.cfg.Sender[:], a.cfg.Payee[:], req.Payer[:], setWord[:], createHash[:], addHash[:])
	return auth, nil
}

func decodePayloads(combined bool, wire []byte) (createPayload, addPayload, error) {
	var create createPayload
	var add addPayload
	created, addition, err := payloadWires(combined, wire)
	if err != nil {
		return create, add, err
	}
	if combined {
		var zero [12]byte
		if !canonicalTails(created, 2, 1, 1, 0) || !bytes.Equal(created[:12], zero[:]) {
			return create, add, fmt.Errorf("%w: unsupported legacy create extraData", ErrInvalidRequest)
		}
		fields, err := createArgs.Unpack(created)
		if err != nil {
			return create, add, fmt.Errorf("%w: invalid create extraData: %v", ErrInvalidRequest, err)
		}
		create = createPayload{fields[0].(common.Address), fields[1].(*big.Int), fields[2].([]string), fields[3].([]string), fields[4].([]byte)}
		if len(create.keys) != len(create.values) {
			return create, add, fmt.Errorf("%w: mismatched create metadata keys and values", ErrInvalidRequest)
		}
	}
	fields, err := addArgs.Unpack(addition)
	if err != nil {
		return create, add, fmt.Errorf("%w: invalid add extraData: %v", ErrInvalidRequest, err)
	}
	add = addPayload{fields[0].(*big.Int), fields[1].([][]string), fields[2].([][]string), fields[3].([]byte)}
	if len(add.keys) != len(add.values) {
		return create, add, fmt.Errorf("%w: mismatched add metadata arrays", ErrInvalidRequest)
	}
	for i := range add.keys {
		if len(add.keys[i]) != len(add.values[i]) {
			return create, add, fmt.Errorf("%w: mismatched metadata keys and values at piece %d", ErrInvalidRequest, i)
		}
	}
	return create, add, nil
}

func payloadWires(combined bool, wire []byte) (created, added []byte, err error) {
	if len(wire) > maxCalldataSize {
		return nil, nil, fmt.Errorf("%w: extraData exceeds the Filecoin message limit", ErrInvalidRequest)
	}
	if combined {
		if !canonicalTails(wire, 0, 0, 0) {
			return nil, nil, fmt.Errorf("%w: invalid combined extraData", ErrInvalidRequest)
		}
		parts, err := combinedArgs.Unpack(wire)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid combined extraData: %v", ErrInvalidRequest, err)
		}
		created, wire = parts[0].([]byte), parts[1].([]byte)
	}
	if !canonicalTails(wire, 1, 2, 2, 0) {
		return nil, nil, fmt.Errorf("%w: invalid add extraData", ErrInvalidRequest)
	}
	return created, wire, nil
}

// Check canonical consecutive, non-aliasing dynamic tails before allocating any
// decoded ABI values. Depth 0 is bytes/string, 1 string[], and 2 string[][].
func canonicalTails(data []byte, staticWords int, depths ...int) bool {
	end := 32 * (staticWords + len(depths))
	if len(data) < end {
		return false
	}
	for i, depth := range depths {
		if abiSize(data[32*(staticWords+i):]) != end {
			return false
		}
		n := tailSize(data[end:], depth)
		if n < 0 {
			return false
		}
		end += n
	}
	return end == len(data)
}

func tailSize(data []byte, depth int) int {
	n := abiSize(data)
	if n < 0 || n > len(data)-32 {
		return -1
	}
	data = data[32:]
	if depth == 0 {
		padded := (n + 31) &^ 31
		if padded > len(data) {
			return -1
		}
		for _, b := range data[n:padded] {
			if b != 0 {
				return -1
			}
		}
		return 32 + padded
	}
	if n > len(data)/32 {
		return -1
	}
	end := 32 * n
	for i := range n {
		if abiSize(data[i*32:]) != end {
			return -1
		}
		size := tailSize(data[end:], depth-1)
		if size < 0 {
			return -1
		}
		end += size
	}
	return 32 + end
}

func abiSize(data []byte) int {
	if len(data) < 32 {
		return -1
	}
	for _, b := range data[:30] {
		if b != 0 {
			return -1
		}
	}
	return int(binary.BigEndian.Uint16(data[30:32]))
}

func validUint256(n *big.Int) bool { return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 }
func validID(n *big.Int) bool      { return n != nil && n.Sign() > 0 && n.BitLen() <= 128 }
