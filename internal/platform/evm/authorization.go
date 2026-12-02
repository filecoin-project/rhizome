package evm

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// Request is the FWSS wire authorization after HTTP authentication.
// A nil DataSetID selects combined creation and addition; zero is not an append ID.
type Request struct {
	Payer     common.Address
	DataSetID *uint64
	PieceCIDs []string
	ExtraData []byte
}

type Authorization struct {
	Payer           common.Address
	DataSetID       *uint64
	ClientDataSetID uint256.Int
	AddNonce        uint256.Int
	CreateNonce     *uint256.Int
	Pieces          []piececid.Piece
	Calldata        []byte
	Value           uint256.Int
	Binding         []byte
	View            View
}

type addPayload struct {
	nonce     uint256.Int
	keys      [][]string
	values    [][]string
	signature []byte
}

type createPayload struct {
	payer            common.Address
	clientID         uint256.Int
	keys             []string
	values           []string
	signature        []byte
	withStorageTerms bool
	storageTermsID   common.Hash
}

// Filecoin's 64 KiB invoke message cap leaves 128 bytes for envelope/signature
// and three bytes for the CBOR byte-string length at this size (as in Curio).
const maxCalldataSize = 64<<10 - 128 - 3

// ExtractAddNonce reads the FWSS AddPieces nonce from ExtraData without
// verifying the signature.
func (req Request) ExtractAddNonce() (uint256.Int, error) {
	if req.DataSetID != nil && *req.DataSetID == 0 {
		return uint256.Int{}, fmt.Errorf("%w: invalid append dataset ID", ErrInvalidRequest)
	}
	_, wire, err := payloadWires(req.DataSetID == nil, req.ExtraData)
	if err != nil {
		return uint256.Int{}, err
	}
	return uint256.Int(wire[:32]), nil
}

// VerifyAuthorizationAgainstChain checks an EOA-backed request against a pinned
// chain view and resolves the inputs needed for preflight. It neither simulates
// nor submits the call.
func (a *Adapter) VerifyAuthorizationAgainstChain(ctx context.Context, req Request) (Authorization, error) {
	if req.DataSetID != nil && *req.DataSetID == 0 {
		return Authorization{}, fmt.Errorf("%w: invalid append dataset ID", ErrInvalidRequest)
	}
	view, err := a.latestView(ctx)
	if err != nil {
		return Authorization{}, err
	}
	var clientID *uint256.Int
	if req.DataSetID != nil {
		setID := new(big.Int).SetUint64(*req.DataSetID)
		listener, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetListener(setID)}, contractevents.PDP.UnpackGetDataSetListener)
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
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.FWSS, Data: contractevents.FWSS.PackGetDataSet(setID)}, contractevents.FWSS.UnpackGetDataSet)
		if err != nil {
			return Authorization{}, err
		}
		if !matchesUint64(info.DataSetId, *req.DataSetID) || info.PdpRailId.Sign() == 0 || info.Payer != req.Payer || info.Payee != a.cfg.Payee {
			return Authorization{}, fmt.Errorf("%w: dataset does not belong to this payer and provider route", ErrInvalidRequest)
		}
		resolved, ok := uint256.FromBig(info.ClientDataSetId)
		if !ok {
			return Authorization{}, fmt.Errorf("invalid FWSS client dataset ID")
		}
		clientID = &resolved
	}

	auth, err := a.VerifySignedRequest(req, clientID)
	if err != nil {
		return Authorization{}, err
	}
	if req.DataSetID == nil {
		deposit, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
			chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackFILCLEANUPDEPOSIT()}, contractevents.PDP.UnpackFILCLEANUPDEPOSIT)
		if err != nil {
			return Authorization{}, err
		}
		value, ok := uint256.FromBig(deposit)
		if !ok {
			return Authorization{}, fmt.Errorf("invalid verifier cleanup deposit")
		}
		auth.Value = value
	}
	auth.View = view
	return auth, nil
}

// VerifySignedRequest checks the signed envelope and derives its binding and
// calldata without chain I/O. For append, supply the resolved client-chosen
// dataset ID. For combined creation, pass nil; the caller handles the deposit.
func (a *Adapter) VerifySignedRequest(req Request, clientDataSetID *uint256.Int) (Authorization, error) {
	if req.Payer == (common.Address{}) || len(req.PieceCIDs) == 0 || len(req.PieceCIDs) > maxCalldataSize/128 {
		return Authorization{}, fmt.Errorf("%w: payer and a bounded nonempty piece list are required", ErrInvalidRequest)
	}
	combined := req.DataSetID == nil
	if !combined && (*req.DataSetID == 0 || clientDataSetID == nil) {
		return Authorization{}, fmt.Errorf("%w: invalid append dataset binding", ErrInvalidRequest)
	}
	created, add, err := decodePayloads(combined, req.ExtraData)
	if err != nil {
		return Authorization{}, err
	}
	if len(add.keys) != 0 && len(add.keys) != len(req.PieceCIDs) {
		return Authorization{}, fmt.Errorf("%w: metadata must align with the ordered pieces", ErrInvalidRequest)
	}
	var setID big.Int
	var clientID *big.Int
	var listener common.Address
	auth := Authorization{Payer: req.Payer, AddNonce: add.nonce}
	var createHash common.Hash
	if combined {
		if clientDataSetID != nil || created.payer != req.Payer || created.clientID == add.nonce {
			return Authorization{}, fmt.Errorf("%w: invalid combined payer or colliding FWSS nonce claims", ErrInvalidRequest)
		}
		clientID, listener = created.clientID.Big(), a.cfg.FWSS
		metadata := hashMetadata(created.keys, created.values)
		if created.withStorageTerms {
			createHash = fwsshash.CreateDataSetWithStorageTerms(clientID, a.cfg.Payee, metadata, created.storageTermsID)
		} else {
			createHash = fwsshash.CreateDataSet(clientID, a.cfg.Payee, metadata)
		}
		if !a.verify(req.Payer, createHash, created.signature) {
			return Authorization{}, fmt.Errorf("%w: create signature does not authorize this payer, payee and creation payload", ErrInvalidRequest)
		}
		auth.ClientDataSetID = created.clientID
		auth.CreateNonce = new(created.clientID)
	} else {
		id := *req.DataSetID
		setID.SetUint64(id)
		auth.DataSetID = &id
		auth.ClientDataSetID = *clientDataSetID
		clientID = auth.ClientDataSetID.Big()
	}

	auth.Pieces = make([]piececid.Piece, len(req.PieceCIDs))
	cids := make([]contractevents.CidsCid, len(req.PieceCIDs))
	for i, text := range req.PieceCIDs {
		piece, err := piececid.ParseText(text)
		if err != nil {
			return Authorization{}, fmt.Errorf("piece %d: %w: %w", i, ErrInvalidRequest, err)
		}
		auth.Pieces[i], cids[i] = piece, contractevents.CidsCid{Data: piece.Bytes}
	}
	addHash := hashAdd(clientID, cids, add)
	if !a.verify(req.Payer, addHash, add.signature) {
		return Authorization{}, fmt.Errorf("%w: add signature does not authorize this payer and ordered content", ErrInvalidRequest)
	}
	auth.Calldata = contractevents.PDP.PackAddPieces(&setID, listener, cids, req.ExtraData)
	if len(auth.Calldata) > maxCalldataSize {
		return Authorization{}, fmt.Errorf("%w: addPieces exceeds the Filecoin message limit", ErrInvalidRequest)
	}
	// The typed hashes commit to ordered contents, metadata shape, and the
	// creation variant and its terms. Retain the binding prefix for legacy replay.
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
		format := contractevents.DetectFWSSCreateFormat(created)
		codec := contractevents.FWSSCreate
		switch format {
		case contractevents.FWSSCreateFormatCreate:
		case contractevents.FWSSCreateFormatCreateWithTerms:
			codec = contractevents.FWSSCreateWithTerms
		default:
			return create, add, fmt.Errorf("%w: invalid create extraData", ErrInvalidRequest)
		}
		fields, err := codec.Unpack(created)
		if err != nil {
			return create, add, fmt.Errorf("%w: invalid create extraData: %v", ErrInvalidRequest, err)
		}
		clientID, ok := uint256.FromBig(fields[1].(*big.Int))
		if !ok {
			return create, add, fmt.Errorf("%w: invalid create extraData client dataset ID", ErrInvalidRequest)
		}
		create = createPayload{
			payer: fields[0].(common.Address), clientID: clientID,
			keys: fields[2].([]string), values: fields[3].([]string), signature: fields[4].([]byte),
		}
		if format == contractevents.FWSSCreateFormatCreateWithTerms {
			create.withStorageTerms = true
			create.storageTermsID = fields[5].([32]byte)
		}
		if len(create.keys) != len(create.values) {
			return create, add, fmt.Errorf("%w: mismatched create metadata keys and values", ErrInvalidRequest)
		}
	}
	fields, err := contractevents.FWSSAdd.Unpack(addition)
	if err != nil {
		return create, add, fmt.Errorf("%w: invalid add extraData: %v", ErrInvalidRequest, err)
	}
	nonce, ok := uint256.FromBig(fields[0].(*big.Int))
	if !ok {
		return create, add, fmt.Errorf("%w: invalid add extraData nonce", ErrInvalidRequest)
	}
	add = addPayload{nonce, fields[1].([][]string), fields[2].([][]string), fields[3].([]byte)}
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
		if !contractevents.PDPCreateAndAdd.IsCanonical(wire) {
			return nil, nil, fmt.Errorf("%w: invalid combined extraData", ErrInvalidRequest)
		}
		parts, err := contractevents.PDPCreateAndAdd.Unpack(wire)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid combined extraData: %v", ErrInvalidRequest, err)
		}
		created, wire = parts[0].([]byte), parts[1].([]byte)
	}
	if !contractevents.FWSSAdd.IsCanonical(wire) {
		return nil, nil, fmt.Errorf("%w: invalid add extraData", ErrInvalidRequest)
	}
	return created, wire, nil
}

func matchesUint64(n *big.Int, id uint64) bool { return n.IsUint64() && n.Uint64() == id }
