package commitment

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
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
	block, err := c.canonicalBlock(ctx, inclusion.BlockNumber, inclusion.BlockHash)
	if err != nil {
		return err
	}
	if block == nil {
		return ErrDatasetNotReady
	}
	return c.checkDataset(ctx, view, inclusion.DataSetID, inclusion.ClientDataSetID)
}

func (c *Client) isFinal(head, blockNumber uint64) bool {
	return head >= blockNumber && head-blockNumber >= c.cfg.Depth
}

// confirmedBlock locates only the block named by the receipt of a transaction
// Curio has already confirmed. Its receipt can veto a claimed success but
// does not supply the dataset or the piece assignments.
func (c *Client) confirmedBlock(ctx context.Context, hash common.Hash) (*chainevidence.Block, error) {
	var receipt *struct {
		TxHash      common.Hash     `json:"transactionHash"`
		BlockHash   common.Hash     `json:"blockHash"`
		BlockNumber *hexutil.Uint64 `json:"blockNumber"`
		Index       *hexutil.Uint64 `json:"transactionIndex"`
		Status      *hexutil.Uint64 `json:"status"`
	}
	if err := c.chain.CallContext(ctx, &receipt, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read backend confirmation block reference: %w", err)
	}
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

func (c *Client) creationOutcome(ctx context.Context, inclusion *Inclusion) (*Inclusion, error) {
	head, err := c.head(ctx)
	if err != nil {
		return nil, err
	}
	block, err := c.confirmedBlock(ctx, inclusion.TxHash)
	if err != nil || block == nil || *block.Number > *head.Number {
		return nil, err
	}
	if err := c.checkDataset(ctx, block, inclusion.DataSetID, inclusion.ClientDataSetID); err != nil {
		return nil, err
	}
	current, err := c.canonicalBlock(ctx, uint64(*head.Number), head.Hash)
	if err != nil || current == nil {
		return nil, err
	}
	inclusion.BlockHash, inclusion.BlockNumber = block.Hash, uint64(*block.Number)
	inclusion.Finalized = c.isFinal(uint64(*head.Number), inclusion.BlockNumber)
	return inclusion, nil
}

// priorInclusionBlock checks the height of a previously accepted commitment.
// An RPC which hasn't reached that height cannot prove an orphan.
func (c *Client) priorInclusionBlock(ctx context.Context, number uint64) (*chainevidence.Block, error) {
	block, err := chainevidence.ReadBlock(ctx, c.chain, hexutil.Uint64(number))
	if err != nil {
		return nil, fmt.Errorf("recheck backend confirmation block: %w", err)
	}
	if block != nil && uint64(*block.Number) != number {
		return nil, errors.New("backend confirmation block has the wrong height")
	}
	return block, nil
}

func (c *Client) checkDataset(ctx context.Context, view *chainevidence.Block, datasetID, clientID uint64) error {
	id := uintBig(datasetID)
	listener, err := chainevidence.ReadContract(ctx, c.chain, view.Hash,
		chainevidence.ReadCall{To: c.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetListener(id)}, contractevents.PDP.UnpackGetDataSetListener)
	if err != nil {
		return err
	}
	if listener != c.cfg.FWSS {
		return errors.New("backend dataset has an unexpected verifier listener")
	}
	info, err := chainevidence.ReadContract(ctx, c.chain, view.Hash,
		chainevidence.ReadCall{To: c.cfg.FWSS, Data: contractevents.FWSS.PackGetDataSet(id)}, contractevents.FWSS.UnpackGetDataSet)
	if err != nil {
		return err
	}
	if info.PdpRailId.Sign() == 0 || info.Payer != c.cfg.Payer || info.Payee != c.cfg.Payee || info.ServiceProvider != c.cfg.Payee ||
		info.ClientDataSetId.Cmp(uintBig(clientID)) != 0 || info.DataSetId.Cmp(id) != 0 {
		return errors.New("backend dataset has an unexpected FWSS binding")
	}
	return nil
}
