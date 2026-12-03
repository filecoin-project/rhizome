package signerrpc

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
	"github.com/filecoin-project/rhizome/internal/protocol/fwsshash"
)

const (
	maxPieces          = 64
	maxMetadataEntries = 10 // Pinned FWSS MAX_KEYS_PER_DATASET.
	maxPieceEntries    = 3  // Pinned FWSS MAX_KEYS_PER_PIECE.
	maxMetadataBytes   = 32 << 10
)

func createHash(req signerwire.CreateDataSet) common.Hash {
	return fwsshash.CreateDataSet(req.ClientDataSetID.ToInt(), req.Payee, hashMetadata(req.Metadata))
}

func addHash(req signerwire.AddPieces) common.Hash {
	return fwsshash.AddPieces(req.ClientDataSetID.ToInt(), req.Nonce.ToInt(),
		len(req.PieceData), func(i int) []byte { return req.PieceData[i] },
		len(req.PieceMetadata), func(i int) (uint64, common.Hash) {
			entry := req.PieceMetadata[i]
			return uint64(entry.PieceIndex), hashMetadata(entry.Metadata)
		},
	)
}

func hashMetadata(entries []signerwire.MetadataEntry) common.Hash {
	return fwsshash.Metadata(len(entries), func(i int) (string, string) { return entries[i].Key, entries[i].Value })
}

func (h *handler) signAuthorization(ctx context.Context, method string, params json.RawMessage, payee *common.Address) (string, *rpcError) {
	if payee == nil {
		return "", &rpcError{-32602, "backend signing scope requires a payee"}
	}
	var structure common.Hash
	switch method {
	case signerwire.SignCreateDataSetMethod:
		var req signerwire.CreateDataSet
		budget := maxMetadataBytes
		if !decodeAuthorization(params, &req) || req.Payer != h.scope.Sender || req.Payee != *payee ||
			!validUint256(req.ClientDataSetID) || !validMetadata(req.Metadata, maxMetadataEntries, &budget) {
			return "", &rpcError{-32602, "create authorization outside configured scope or limits"}
		}
		structure = createHash(req)
	case signerwire.SignAddPiecesMethod:
		var req signerwire.AddPieces
		if !decodeAuthorization(params, &req) || req.Payer != h.scope.Sender ||
			req.DataSetID == nil || !req.DataSetID.ToInt().IsUint64() || req.DataSetID.ToInt().Sign() == 0 || !validAdd(req) {
			return "", &rpcError{-32602, "add authorization outside configured scope or limits"}
		}
		if err := h.checkDataset(ctx, req.DataSetID.ToInt().Uint64(), req.ClientDataSetID, payee); err != nil {
			return "", err
		}
		structure = addHash(req)
	case signerwire.SignDevnetPullAddMethod:
		var req signerwire.AddPieces
		// Native Curio validates a one-piece create-and-add without submitting
		// it. Use a separate range from the harness provisioning IDs and
		// locally selected backend add nonces.
		if !decodeAuthorization(params, &req) || req.Payer != h.scope.Sender ||
			req.DataSetID != nil || !validAdd(req) || len(req.PieceData) != 1 || len(req.PieceMetadata) != 0 ||
			req.ClientDataSetID.ToInt().BitLen() != 129 || req.Nonce.ToInt().BitLen() != 130 {
			return "", &rpcError{-32602, "invalid disposable pull authorization"}
		}
		structure = addHash(req)
	default:
		return "", &rpcError{-32601, "method not found"}
	}
	digest := fwsshash.Digest(h.domain, structure)
	signature, err := crypto.Sign(digest[:], h.key)
	if err != nil {
		return "", &rpcError{-32603, "could not sign FWSS authorization"}
	}
	signature[crypto.RecoveryIDOffset] += 27
	return hexutil.Encode(signature), nil
}

func (h *handler) permitsPayee(payee common.Address) bool {
	_, ok := h.payees[payee]
	return ok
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

func validUint256(n *hexutil.Big) bool {
	return n != nil && n.ToInt().Sign() >= 0 && n.ToInt().BitLen() <= 256
}

func validAdd(req signerwire.AddPieces) bool {
	n := len(req.PieceData)
	if !validUint256(req.ClientDataSetID) || !validUint256(req.Nonce) || req.Nonce.ToInt().Sign() == 0 ||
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
		*budget -= 4*32 + ((len(entry.Key) + 31) &^ 31) + ((len(entry.Value) + 31) &^ 31)
		if *budget < 0 {
			return false
		}
	}
	return true
}
