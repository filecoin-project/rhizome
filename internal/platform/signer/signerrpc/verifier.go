package signerrpc

import (
	"context"
	"encoding/binary"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
)

const (
	maxCalldataBytes   = 64<<10 - 128 - 3 // Filecoin message cap minus envelope and CBOR length.
	minProofs          = 5                // Pinned FWSS CHALLENGES_PER_PROOF.
	maxProofs          = 64
	maxProofDepth      = 50 // PDP max PieceCIDv2 height.
	maxCancellationGas = 1_000_000_000
)

var (
	addPiecesSelector  = [4]byte(contractevents.PDPABI.Methods["addPieces"].ID)
	nextPeriodSelector = [4]byte(contractevents.PDPABI.Methods["nextProvingPeriod"].ID)
	proveSelector      = [4]byte(contractevents.PDPABI.Methods["provePossession"].ID)
	cancelSelector     = [4]byte(contractevents.PDPABI.Methods["getDataSetLeafCount"].ID)
)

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
						return h.checkDataset(ctx, dataSetID, nil, nil)
					}
				}
			case proveSelector:
				if tx.Value().Cmp(h.maxProofFee) <= 0 && canonicalProofs(data[36:]) {
					return h.checkDataset(ctx, dataSetID, nil, nil)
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
		depth, ok := wordUint64(array[tail+64 : tail+96])
		if !ok || depth > maxProofDepth {
			return false
		}
		tail += 96 + int(depth)*32
	}
	return tail == len(array)
}

func uintWord(value uint64) (word common.Hash) {
	binary.BigEndian.PutUint64(word[24:], value)
	return word
}

func wordUint64(word []byte) (uint64, bool) {
	return binary.BigEndian.Uint64(word[24:32]), [24]byte(word[:24]) == [24]byte{}
}

// Backend admission supplies the finalized creation; this independent latest
// canonical view checks the route again at signing time. Proving sends use
// the same verifier/listener scope but require the signer to own the dataset.
func (h *handler) checkDataset(ctx context.Context, id uint64, clientID *hexutil.Big, payee *common.Address) *rpcError {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var block struct {
		Hash common.Hash `json:"hash"`
	}
	if err := h.chain.CallContext(ctx, &block, "eth_getBlockByNumber", "latest", false); err != nil || block.Hash == (common.Hash{}) {
		return &rpcError{-32603, "could not read verifier scope at a canonical block"}
	}
	pdp, fwss := contractevents.PDP, contractevents.FWSS
	dataset := new(big.Int).SetUint64(id)
	listener, err := chainevidence.ReadContract(ctx, h.chain, block.Hash,
		chainevidence.ReadCall{To: h.scope.Verifier, Data: pdp.PackGetDataSetListener(dataset)}, pdp.UnpackGetDataSetListener)
	if err != nil {
		return &rpcError{-32603, "could not read the verifier dataset listener"}
	}
	if listener != h.scope.FWSS {
		return &rpcError{-32602, "dataset listener is not the configured FWSS"}
	}
	if clientID == nil {
		providers, err := chainevidence.ReadContract(ctx, h.chain, block.Hash,
			chainevidence.ReadCall{To: h.scope.Verifier, Data: pdp.PackGetDataSetStorageProvider(dataset)}, pdp.UnpackGetDataSetStorageProvider)
		if err != nil {
			return &rpcError{-32603, "could not read the verifier dataset owner"}
		}
		// The ABI leaves both outputs unnamed; the first is the current storage provider.
		if providers.Arg0 != h.scope.Sender {
			return &rpcError{-32602, "verifier dataset is not owned by the signer"}
		}
		return nil
	}
	info, err := chainevidence.ReadContract(ctx, h.chain, block.Hash,
		chainevidence.ReadCall{To: h.scope.FWSS, Data: fwss.PackGetDataSet(dataset)}, fwss.UnpackGetDataSet)
	if err != nil {
		return &rpcError{-32603, "could not read the backend FWSS dataset route"}
	}
	if info.PdpRailId.Sign() == 0 || info.Payer != h.scope.Sender || info.Payee != *payee ||
		info.ClientDataSetId.Cmp((*big.Int)(clientID)) != 0 || info.DataSetId.Cmp(dataset) != 0 {
		return &rpcError{-32602, "backend dataset is outside the configured payer and payee route"}
	}
	return nil
}
