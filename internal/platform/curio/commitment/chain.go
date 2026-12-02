package commitment

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func (c *Client) head(ctx context.Context) (*chainevidence.Block, error) {
	view, err := chainevidence.ReadBlock(ctx, c.chain, "latest")
	if err != nil {
		return nil, fmt.Errorf("read backend chain head: %w", err)
	}
	if view == nil {
		return nil, errors.New("backend chain has no canonical head")
	}
	return view, nil
}

func (c *Client) canonicalBlock(ctx context.Context, number uint64, hash common.Hash) (*chainevidence.Block, error) {
	b, err := chainevidence.CanonicalBlock(ctx, c.chain, number, hash)
	if err != nil {
		return nil, fmt.Errorf("read backend canonical block: %w", err)
	}
	return b, nil
}

// checkCreation verifies ongoing readiness and dataset identity at one head
// before signing or sending AddPieces. It cannot discover an operation outcome.
func (c *Client) checkCreation(ctx context.Context, inclusion *Inclusion) error {
	view, err := c.head(ctx)
	if err != nil {
		return err
	}
	if !c.isFinal(uint64(*view.Number), inclusion.BlockNumber) {
		return ErrDatasetNotReady
	}
	if err := c.checkCreationAnchor(ctx, inclusion); err != nil {
		return err
	}
	return c.checkDataset(ctx, view, inclusion.DataSetID, inclusion.ClientDataSetID)
}

// The registered block already binds the verified creation transaction and
// dataset. Comparing its canonical hash needs no creation receipt or log scan.
func (c *Client) checkCreationAnchor(ctx context.Context, inclusion *Inclusion) error {
	block, err := c.priorInclusionBlock(ctx, inclusion.BlockNumber)
	if err != nil {
		return err
	}
	if block == nil {
		return ErrDatasetNotReady
	}
	if block.Hash != inclusion.BlockHash {
		return ErrDatasetCreationLost
	}
	return nil
}

func (c *Client) isFinal(head, blockNumber uint64) bool {
	return head >= blockNumber && head-blockNumber >= c.cfg.Depth
}

type confirmationReceipt struct {
	TxHash      common.Hash     `json:"transactionHash"`
	BlockHash   common.Hash     `json:"blockHash"`
	BlockNumber *hexutil.Uint64 `json:"blockNumber"`
	Index       *hexutil.Uint64 `json:"transactionIndex"`
	Status      *hexutil.Uint64 `json:"status"`
}

// confirmedBlock locates only the block named by the receipt of a transaction
// Curio has already confirmed. Its receipt can veto a claimed success but
// does not supply the dataset or the piece assignments.
func (c *Client) confirmedBlock(ctx context.Context, hash common.Hash) (*chainevidence.Block, error) {
	var receipt *confirmationReceipt
	if err := c.chain.CallContext(ctx, &receipt, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read backend confirmation block reference: %w", err)
	}
	return c.canonicalReceiptBlock(ctx, hash, receipt)
}

func (c *Client) canonicalReceiptBlock(ctx context.Context, hash common.Hash, receipt *confirmationReceipt) (*chainevidence.Block, error) {
	if receipt == nil {
		return nil, nil
	}
	if receipt.TxHash != hash || receipt.BlockHash == (common.Hash{}) || receipt.BlockNumber == nil ||
		receipt.Index == nil || receipt.Status == nil || *receipt.Status > 1 {
		return nil, errors.New("invalid backend confirmation receipt")
	}
	if *receipt.Status != 1 {
		return nil, nil
	}
	block, err := c.canonicalBlock(ctx, uint64(*receipt.BlockNumber), receipt.BlockHash)
	if err != nil || block == nil {
		return nil, err
	}
	if !block.HasTransaction(uint64(*receipt.Index), hash) {
		return nil, errors.New("canonical backend block does not contain the confirmed transaction")
	}
	return block, nil
}

// priorInclusionBlock checks the height of a previously verified anchor.
// An RPC which hasn't reached that height cannot prove an orphan.
func (c *Client) priorInclusionBlock(ctx context.Context, number uint64) (*chainevidence.Block, error) {
	block, err := chainevidence.ReadBlock(ctx, c.chain, hexutil.Uint64(number))
	if err != nil {
		return nil, fmt.Errorf("recheck backend inclusion block: %w", err)
	}
	if block != nil && uint64(*block.Number) != number {
		return nil, errors.New("backend inclusion block has the wrong height")
	}
	return block, nil
}

func (c *Client) checkDataset(ctx context.Context, view *chainevidence.Block, datasetID uint64, clientID uint256.Int) error {
	info, err := c.readDatasetBinding(ctx, view.Hash, datasetID)
	if err != nil {
		return err
	}
	if info.PdpRailId.Sign() == 0 {
		return ErrDatasetCreationLost
	}
	boundID, ok := uint256.FromBig(info.ClientDataSetId)
	if info.Payer != c.cfg.Payer || info.Payee != c.cfg.Payee || info.ServiceProvider != c.cfg.Payee ||
		!ok || boundID != clientID || info.DataSetId.Cmp(uintBig(datasetID)) != 0 {
		return errors.New("backend dataset has an unexpected FWSS binding")
	}
	return nil
}

func (c *Client) readDatasetBinding(ctx context.Context, block common.Hash, datasetID uint64) (contractevents.DataSetInfoView, error) {
	id := uintBig(datasetID)
	listener, err := chainevidence.ReadContract(ctx, c.chain, block,
		chainevidence.ReadCall{To: c.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetListener(id)}, contractevents.PDP.UnpackGetDataSetListener)
	if err != nil {
		var rpcErr rpc.Error
		var dataErr rpc.DataError
		if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == 3 && errors.As(err, &dataErr) {
			data, ok := dataErr.ErrorData().(string)
			id := contractevents.PDPVerifierDataSetNotLiveErrorID()
			if ok && strings.EqualFold(data, hexutil.Encode(id[:4])) {
				return contractevents.DataSetInfoView{}, ErrDatasetCreationLost
			}
		}
		return contractevents.DataSetInfoView{}, err
	}
	if listener != c.cfg.FWSS {
		return contractevents.DataSetInfoView{}, errors.New("backend dataset has an unexpected verifier listener")
	}
	return chainevidence.ReadContract(ctx, c.chain, block,
		chainevidence.ReadCall{To: c.cfg.FWSS, Data: contractevents.FWSS.PackGetDataSet(id)}, contractevents.FWSS.UnpackGetDataSet)
}
