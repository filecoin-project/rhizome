package signerrpc

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
)

const (
	maxCalldataBytes   = 64<<10 - 128 - 3 // Filecoin message cap minus envelope and CBOR length.
	minProofs          = 5 // Pinned FWSS CHALLENGES_PER_PROOF.
	maxProofs          = 64
	maxProofDepth      = 50 // PDP max PieceCIDv2 height.
	maxCancellationGas = 1_000_000_000
)

var (
	nextPeriodSelector  = methodSelector("nextProvingPeriod(uint256,uint256,bytes)")
	proveSelector       = methodSelector("provePossession(uint256,(bytes32,bytes32[])[])")
	cancelSelector      = methodSelector("getDataSetLeafCount(uint256)")
	listenerSelector    = methodSelector("getDataSetListener(uint256)")
	ownerSelector       = methodSelector("getDataSetStorageProvider(uint256)")
	fwssDataSetSelector = methodSelector("getDataSet(uint256)")
)

func methodSelector(signature string) [4]byte {
	return [4]byte(crypto.Keccak256([]byte(signature)))
}

func (h *handler) checkTransactionCall(ctx context.Context, tx *types.Transaction) *rpcError {
	data := tx.Data()
	if len(data) < 4 || len(data) > maxCalldataBytes {
		return &rpcError{-32602, "transaction calldata outside permitted bounds"}
	}
	selector := [4]byte(data[:4])
	if selector == addPiecesSelector && h.permitsAddPieces(tx) {
		return nil
	}
	if len(data) >= 36 {
		dataSetID, ok := wordUint64(data[4:36])
		if ok && dataSetID != 0 {
			switch selector {
			case nextPeriodSelector:
				// Three head words, then an empty bytes tail. No listener data is authorized.
				if len(data) == 4+4*32 && tx.Value().Sign() == 0 {
					epoch, ok := wordUint64(data[36:68])
					if ok && epoch != 0 && common.Hash(data[68:100]) == uintWord(96) && common.Hash(data[100:132]) == (common.Hash{}) {
						return h.checkDataset(ctx, dataSetID, nil)
					}
				}
			case proveSelector:
				if tx.Value().Cmp(h.maxProofFee) <= 0 && canonicalProofs(data[36:]) {
					return h.checkDataset(ctx, dataSetID, nil)
				}
			case cancelSelector:
				// A possibly escaped proof may need its nonce consumed after the dataset
				// ceases to exist. A revert is also sufficient, so don't require a live set.
				if len(data) == 36 && tx.Value().Sign() == 0 && tx.Gas() <= maxCancellationGas {
					return nil
				}
			}
		}
	}
	return &rpcError{-32602, "transaction does not match a permitted verifier call and value"}
}

// canonicalProofs validates the canonical tail for (bytes32,bytes32[])[]
// following the dataset ID. Walk in order without allocating on aliases or lengths.
func canonicalProofs(data []byte) bool {
	if len(data) < 64 || common.Hash(data[:32]) != uintWord(64) {
		return false
	}
	n, ok := wordUint64(data[32:64])
	if !ok || n < minProofs || n > maxProofs || n > uint64((len(data)-64)/32) {
		return false
	}
	array := data[64:]
	tail := int(n) * 32
	for i := 0; i < int(n)*32; i += 32 {
		if tail > len(array)-96 || common.Hash(array[i:i+32]) != uintWord(uint64(tail)) ||
			common.Hash(array[tail+32:tail+64]) != uintWord(64) {
			return false
		}
		depth, ok := wordUint64(array[tail+64:tail+96])
		if !ok || depth > maxProofDepth {
			return false
		}
		tail += 96 + int(depth)*32
	}
	return tail == len(array)
}

func wordUint64(word []byte) (uint64, bool) {
	return binary.BigEndian.Uint64(word[24:32]), [24]byte(word[:24]) == [24]byte{}
}

// Backend admission supplies the finalized creation; this independent latest
// canonical view checks the route again at signing time. Proving sends use
// the same verifier/listener scope but require the signer to own the dataset.
func (h *handler) checkDataset(ctx context.Context, id uint64, clientID *hexutil.Big) *rpcError {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var block struct {
		Hash common.Hash `json:"hash"`
	}
	if err := h.chain.CallContext(ctx, &block, "eth_getBlockByNumber", "latest", false); err != nil || block.Hash == (common.Hash{}) {
		return &rpcError{-32603, "could not read verifier scope at a canonical block"}
	}
	view := rpc.BlockNumberOrHashWithHash(block.Hash, true)
	listener, err := h.readDataset(ctx, view, h.scope.Verifier, listenerSelector, id)
	if err != nil {
		return &rpcError{-32603, "could not read the verifier dataset listener"}
	}
	if len(listener) != 32 || common.Hash(listener) != h.fwssWord {
		return &rpcError{-32602, "dataset listener is not the configured FWSS"}
	}
	if clientID == nil {
		owner, err := h.readDataset(ctx, view, h.scope.Verifier, ownerSelector, id)
		if err != nil {
			return &rpcError{-32603, "could not read the verifier dataset owner"}
		}
		if len(owner) != 64 || common.Hash(owner[:32]) != common.BytesToHash(h.scope.Sender[:]) {
			return &rpcError{-32602, "verifier dataset is not owned by the signer"}
		}
		return nil
	}
	info, err := h.readDataset(ctx, view, h.scope.FWSS, fwssDataSetSelector, id)
	if err != nil {
		return &rpcError{-32603, "could not read the backend FWSS dataset route"}
	}
	// getDataSet is a static 13-word struct. Validate rail, payer, payee and
	// both dataset identities, using exact ABI words to reject dirty padding.
	if len(info) != 13*32 || common.Hash(info[:32]) == (common.Hash{}) ||
		common.Hash(info[3*32:4*32]) != common.BytesToHash(h.scope.Sender[:]) ||
		common.Hash(info[4*32:5*32]) != common.BytesToHash(h.scope.CurioPayee[:]) ||
		common.Hash(info[7*32:8*32]) != hexWord(clientID) || common.Hash(info[12*32:]) != uintWord(id) {
		return &rpcError{-32602, "backend dataset is outside the configured payer and payee route"}
	}
	return nil
}

func (h *handler) readDataset(ctx context.Context, view rpc.BlockNumberOrHash, target common.Address, selector [4]byte, id uint64) (hexutil.Bytes, error) {
	var data [36]byte
	copy(data[:4], selector[:])
	binary.BigEndian.PutUint64(data[28:], id)
	call := struct {
		To   common.Address `json:"to"`
		Data hexutil.Bytes `json:"data"`
	}{target, data[:]}
	var result hexutil.Bytes
	err := h.chain.CallContext(ctx, &result, "eth_call", call, view)
	return result, err
}
