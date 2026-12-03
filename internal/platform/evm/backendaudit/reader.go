// Package backendaudit checks already-reported backend assignments against FWSS.
// It does not discover append outcomes or attest to provider custody.
package backendaudit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/storage"
)

type Reader struct {
	chain                 *rpc.Client
	fwss, payer, verifier common.Address
	depth                 uint64
}

func Open(ctx context.Context, endpoint string, chainID int64, fwss, payer, verifier common.Address, depth uint64) (*Reader, error) {
	if endpoint == "" || chainID <= 0 || fwss == (common.Address{}) || payer == (common.Address{}) || verifier == (common.Address{}) {
		return nil, errors.New("backend audit requires chain RPC, chain ID, FWSS, payer, and verifier")
	}
	if depth == 0 {
		depth = 2
	}
	chain, err := ethclient.DialContext(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("dial backend audit chain: %w", err)
	}
	id, err := chain.ChainID(ctx)
	if err != nil {
		chain.Close()
		return nil, fmt.Errorf("read backend audit chain ID: %w", err)
	}
	if !id.IsInt64() || id.Int64() != chainID {
		chain.Close()
		return nil, fmt.Errorf("backend audit chain ID %s does not match configured chain ID %d", id, chainID)
	}
	return &Reader{chain: chain.Client(), fwss: fwss, payer: payer, verifier: verifier, depth: depth}, nil
}

func (r *Reader) Close() { r.chain.Close() }

// Read compares only the frozen batch's assignment with its nonce outcome in
// a canonical view at the configured depth and strictly later than NotBefore.
func (r *Reader) Read(ctx context.Context, req storage.BatchAudit) (storage.AuditResult, error) {
	var creationHash common.Hash
	if err := creationHash.UnmarshalText([]byte(req.CreationHash)); err != nil || creationHash == (common.Hash{}) ||
		req.DatasetID == 0 || req.Nonce == 0 || req.NotBefore.IsZero() || req.Count <= 0 || uint64(req.Count-1) > math.MaxUint64-req.FirstID {
		return storage.AuditUnknown, errors.New("invalid backend batch audit")
	}
	head, err := r.block(ctx, "latest")
	if err != nil || head == nil {
		return storage.AuditUnknown, err
	}
	headHeight := uint64(*head.Number)
	if headHeight < r.depth || headHeight-r.depth < req.CreationBlock {
		return storage.AuditUnknown, nil
	}

	height := headHeight - r.depth
	var view *auditBlock
	for {
		block, skipped, err := r.blockAt(ctx, height)
		if err != nil {
			return storage.AuditUnknown, err
		}
		if !skipped {
			view = block
			break
		}
		if height == req.CreationBlock {
			return storage.AuditUnknown, nil
		}
		height--
	}
	if view == nil {
		return storage.AuditUnknown, nil
	}
	if view.Timestamp == nil || *view.Timestamp == 0 || *view.Timestamp > math.MaxInt64 {
		return storage.AuditUnknown, errors.New("invalid backend audit block timestamp")
	}
	if !time.Unix(int64(*view.Timestamp), 0).After(req.NotBefore) {
		return storage.AuditUnknown, nil
	}

	result, err := r.readAt(ctx, view, creationHash, req)
	if err != nil || result == storage.AuditUnknown {
		return storage.AuditUnknown, err
	}
	// Verify the sampled head after the historical lookup and pinned calls.
	// A changed head can invalidate the anchor check or the depth of the view.
	canonical, _, err := r.blockAt(ctx, headHeight)
	if err != nil || canonical == nil || canonical.Hash != head.Hash {
		return storage.AuditUnknown, err
	}
	return result, nil
}

type auditBlock struct {
	Hash      common.Hash     `json:"hash"`
	Number    *hexutil.Uint64 `json:"number"`
	Timestamp *hexutil.Uint64 `json:"timestamp"`
}

func (r *Reader) block(ctx context.Context, selector string) (*auditBlock, error) {
	var block *auditBlock
	if err := r.chain.CallContext(ctx, &block, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, fmt.Errorf("read backend audit block %s: %w", selector, err)
	}
	if block != nil && (block.Number == nil || block.Hash == (common.Hash{})) {
		return nil, errors.New("invalid backend audit block identity")
	}
	return block, nil
}

func (r *Reader) blockAt(ctx context.Context, height uint64) (*auditBlock, bool, error) {
	block, err := r.block(ctx, hexutil.EncodeUint64(height))
	if err != nil {
		// Lotus explicitly distinguishes a skipped epoch from an unavailable
		// height. Only the typed null-round response proves there is no block.
		const lotusNullRound = 12
		var rpcErr rpc.Error
		var dataErr rpc.DataError
		if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == lotusNullRound && errors.As(err, &dataErr) {
			if epoch, ok := dataErr.ErrorData().(float64); ok && epoch == float64(height) {
				return nil, true, nil
			}
		}
		return nil, false, err
	}
	if block != nil && uint64(*block.Number) != height {
		return nil, false, errors.New("backend audit block has the wrong height")
	}
	return block, false, nil
}

func (r *Reader) readAt(ctx context.Context, view *auditBlock, creationHash common.Hash, req storage.BatchAudit) (storage.AuditResult, error) {
	creation, skipped := view, false
	if uint64(*view.Number) != req.CreationBlock {
		var err error
		creation, skipped, err = r.blockAt(ctx, req.CreationBlock)
		if err != nil {
			return storage.AuditUnknown, err
		}
	}
	if skipped || (creation != nil && creation.Hash != creationHash) {
		return storage.AuditDatasetLost, nil
	}
	if creation == nil {
		return storage.AuditUnknown, nil
	}

	listener, err := chainevidence.ReadContract(ctx, r.chain, view.Hash,
		chainevidence.ReadCall{To: r.verifier, Data: contractevents.PDP.PackGetDataSetListener(new(big.Int).SetUint64(req.DatasetID))}, unpackListener)
	if err != nil {
		var rpcErr rpc.Error
		var dataErr rpc.DataError
		if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == 3 && errors.As(err, &dataErr) {
			data, ok := dataErr.ErrorData().(string)
			id := contractevents.PDPVerifierDataSetNotLiveErrorID()
			if ok && strings.EqualFold(data, hexutil.Encode(id[:4])) {
				return storage.AuditDatasetLost, nil
			}
		}
		return storage.AuditUnknown, err
	}
	if listener != r.fwss {
		return storage.AuditUnknown, errors.New("backend audit dataset has an unexpected verifier listener")
	}
	return chainevidence.ReadContract(ctx, r.chain, view.Hash,
		chainevidence.ReadCall{To: r.fwss, Data: contractevents.FWSS.PackClientNonces(r.payer, new(big.Int).SetUint64(req.Nonce))},
		func(raw []byte) (storage.AuditResult, error) {
			if len(raw) != 32 {
				return storage.AuditUnknown, errors.New("invalid FWSS nonce word length")
			}
			// Upper 128 bits: next piece ID; lower 128 bits: dataset ID.
			// The exclusive end can be 2^64 even when every assigned ID fits.
			next, carry := bits.Add64(req.FirstID, uint64(req.Count), 0)
			if binary.BigEndian.Uint64(raw[:8]) != carry || binary.BigEndian.Uint64(raw[8:16]) != next ||
				binary.BigEndian.Uint64(raw[16:24]) != 0 || binary.BigEndian.Uint64(raw[24:]) != req.DatasetID {
				return storage.AuditMismatch, nil
			}
			return storage.AuditMatch, nil
		})
}

func unpackListener(raw []byte) (common.Address, error) {
	if len(raw) != 32 || [12]byte(raw[:12]) != [12]byte{} {
		return common.Address{}, errors.New("invalid verifier listener word")
	}
	return contractevents.PDP.UnpackGetDataSetListener(raw)
}
