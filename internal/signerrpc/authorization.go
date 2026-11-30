package signerrpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/filecoin-project/rhizome/internal/signerwire"
)

const (
	maxPieces          = 64
	maxMetadataEntries = 10 // Pinned FWSS MAX_KEYS_PER_DATASET.
	maxPieceEntries    = 3  // Pinned FWSS MAX_KEYS_PER_PIECE.
	maxMetadataBytes   = 32 << 10
	metadataType       = "MetadataEntry(string key,string value)"
	cidType            = "Cid(bytes data)"
	pieceMetadataType  = "PieceMetadata(uint256 pieceIndex,MetadataEntry[] metadata)"
)

var (
	domainTypeHash        = hashText("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	nameHash              = hashText("FilecoinWarmStorageService")
	versionHash           = hashText("1")
	createTypeHash        = hashText("CreateDataSet(uint256 clientDataSetId,address payee,MetadataEntry[] metadata)" + metadataType)
	addTypeHash           = hashText("AddPieces(uint256 clientDataSetId,uint256 nonce,Cid[] pieceData,PieceMetadata[] pieceMetadata)" + cidType + metadataType + pieceMetadataType)
	metadataTypeHash      = hashText(metadataType)
	pieceMetadataTypeHash = hashText(pieceMetadataType + metadataType)
	cidTypeHash           = hashText(cidType)
	emptyHash             = crypto.Keccak256Hash(nil)
)

func hashText(s string) common.Hash { return crypto.Keccak256Hash([]byte(s)) }

func uintWord(n uint64) (word common.Hash) {
	binary.BigEndian.PutUint64(word[24:], n)
	return word
}

func hexWord(n *hexutil.Big) (word common.Hash) {
	n.ToInt().FillBytes(word[:])
	return word
}

func hashDomain(fwss common.Address) common.Hash {
	chain, address := uintWord(DevnetChainID), common.BytesToHash(fwss[:])
	return crypto.Keccak256Hash(domainTypeHash[:], nameHash[:], versionHash[:], chain[:], address[:])
}

func createHash(req signerwire.CreateDataSet) common.Hash {
	id, payee := hexWord(req.ClientDataSetID), common.BytesToHash(req.Payee[:])
	metadata := hashMetadata(req.Metadata)
	return crypto.Keccak256Hash(createTypeHash[:], id[:], payee[:], metadata[:])
}

func addHash(req signerwire.AddPieces) common.Hash {
	id, nonce := hexWord(req.ClientDataSetID), hexWord(req.Nonce)
	var encoded [32 * maxPieces]byte
	for i, piece := range req.PieceData {
		data := crypto.Keccak256Hash(piece)
		digest := crypto.Keccak256Hash(cidTypeHash[:], data[:])
		copy(encoded[32*i:], digest[:])
	}
	pieces := crypto.Keccak256Hash(encoded[:32*len(req.PieceData)])
	metadata := emptyHash
	if len(req.PieceMetadata) > 0 {
		for i, entry := range req.PieceMetadata {
			index, entries := uintWord(uint64(entry.PieceIndex)), hashMetadata(entry.Metadata)
			digest := crypto.Keccak256Hash(pieceMetadataTypeHash[:], index[:], entries[:])
			copy(encoded[32*i:], digest[:])
		}
		metadata = crypto.Keccak256Hash(encoded[:32*len(req.PieceMetadata)])
	}
	return crypto.Keccak256Hash(addTypeHash[:], id[:], nonce[:], pieces[:], metadata[:])
}

func hashMetadata(entries []signerwire.MetadataEntry) common.Hash {
	if len(entries) == 0 {
		return emptyHash
	}
	var encoded [32 * maxMetadataEntries]byte
	for i, entry := range entries {
		key, value := hashText(entry.Key), hashText(entry.Value)
		digest := crypto.Keccak256Hash(metadataTypeHash[:], key[:], value[:])
		copy(encoded[32*i:], digest[:])
	}
	return crypto.Keccak256Hash(encoded[:32*len(entries)])
}

func (h *handler) signAuthorization(ctx context.Context, method string, params json.RawMessage) (string, *rpcError) {
	var structure common.Hash
	switch method {
	case signerwire.SignCreateDataSetMethod:
		var req signerwire.CreateDataSet
		budget := maxMetadataBytes
		if !decodeAuthorization(params, &req) || req.Payer != h.scope.Sender || req.Payee != h.scope.CurioPayee ||
			!validAuthorizationID(req.ClientDataSetID) || !validMetadata(req.Metadata, maxMetadataEntries, &budget) {
			return "", &rpcError{-32602, "create authorization outside configured scope or limits"}
		}
		structure = createHash(req)
	case signerwire.SignAddPiecesMethod:
		var req signerwire.AddPieces
		if !decodeAuthorization(params, &req) || req.Payer != h.scope.Sender ||
			!validAuthorizationID(req.DataSetID) || !req.DataSetID.ToInt().IsUint64() || !validAdd(req) {
			return "", &rpcError{-32602, "add authorization outside configured scope or limits"}
		}
		if err := h.checkDataset(ctx, req.DataSetID.ToInt().Uint64(), req.ClientDataSetID); err != nil {
			return "", err
		}
		structure = addHash(req)
	default:
		return "", &rpcError{-32601, "method not found"}
	}
	digest := crypto.Keccak256Hash([]byte{0x19, 0x01}, h.domain[:], structure[:])
	signature, err := crypto.Sign(digest[:], h.key)
	if err != nil {
		return "", &rpcError{-32603, "could not sign FWSS authorization"}
	}
	signature[crypto.RecoveryIDOffset] += 27
	return hexutil.Encode(signature), nil
}

func decodeAuthorization(params json.RawMessage, dst any) bool {
	var args []json.RawMessage
	if err := json.Unmarshal(params, &args); err != nil || len(args) != 1 || args[0][0] != '{' {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(args[0]))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil
}

func validAuthorizationID(n *hexutil.Big) bool {
	return n != nil && n.ToInt().Sign() > 0 && n.ToInt().BitLen() <= 256
}

func validAdd(req signerwire.AddPieces) bool {
	n := len(req.PieceData)
	if !validAuthorizationID(req.ClientDataSetID) || !validAuthorizationID(req.Nonce) ||
		req.ClientDataSetID.ToInt().Cmp(req.Nonce.ToInt()) == 0 || n == 0 || n > maxPieces ||
		(len(req.PieceMetadata) != 0 && len(req.PieceMetadata) != n) {
		return false
	}
	for _, data := range req.PieceData {
		// Only the bounded, nonempty PDP PieceCIDv2 multihash envelope is accepted.
		if len(data) < 39 || len(data) > 47 || !bytes.HasPrefix(data, []byte{0x01, 0x55, 0x91, 0x20}) || int(data[4]) != len(data)-5 {
			return false
		}
	}
	budget := maxMetadataBytes
	for i, entry := range req.PieceMetadata {
		if uint64(entry.PieceIndex) != uint64(i) || !validMetadata(entry.Metadata, maxPieceEntries, &budget) {
			return false
		}
	}
	return true
}

func validMetadata(entries []signerwire.MetadataEntry, maxEntries int, budget *int) bool {
	if len(entries) > maxEntries {
		return false
	}
	for _, entry := range entries {
		if len(entry.Key) == 0 || len(entry.Key) > 32 || len(entry.Value) > 96 {
			return false
		}
		// Each key/value also needs an ABI offset, length and word padding.
		*budget -= 4*32 + ((len(entry.Key)+31)&^31) + ((len(entry.Value)+31)&^31)
		if *budget < 0 {
			return false
		}
	}
	return true
}
