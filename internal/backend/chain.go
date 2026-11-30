package backend

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/contractevents"
)

var (
	createArgs = chainevidence.MustArguments("address", "uint256", "string[]", "string[]", "bytes")
	addArgs    = chainevidence.MustArguments("uint256", "string[][]", "string[][]", "bytes")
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

func (c *Client) Head(ctx context.Context) (uint64, error) {
	view, err := c.head(ctx)
	if err != nil {
		return 0, err
	}
	return uint64(*view.Number), nil
}

func (c *Client) canonicalBlock(ctx context.Context, number uint64, hash common.Hash) (*chainevidence.Block, error) {
	b, err := chainevidence.CanonicalBlock(ctx, c.chain, number, hash)
	if err != nil {
		return nil, fmt.Errorf("read backend canonical block: %w", err)
	}
	return b, nil
}

func (c *Client) Canonical(ctx context.Context, inclusion *Inclusion) (bool, error) {
	if inclusion == nil || inclusion.BlockHash == (common.Hash{}) {
		return false, nil
	}
	out, err := c.canonicalBlock(ctx, inclusion.BlockNumber, inclusion.BlockHash)
	return out != nil, err
}

// CreationReady checks that a provider-tracked creation is still canonical
// and deep enough at the current head, regardless of its recorded finality.
func (c *Client) CreationReady(ctx context.Context, inclusion *Inclusion) (bool, error) {
	if !inclusion.trackedCreation() || inclusion.BlockHash == (common.Hash{}) {
		return false, nil
	}
	view, err := c.head(ctx)
	if err != nil {
		return false, err
	}
	if err := c.checkCreation(ctx, view, inclusion.BlockNumber, inclusion.BlockHash); err != nil {
		if errors.Is(err, ErrDatasetNotReady) {
			return false, nil
		}
		return false, err
	}
	head, err := c.canonicalBlock(ctx, uint64(*view.Number), view.Hash)
	return head != nil, err
}

func (c *Client) isFinal(head, blockNumber uint64) bool {
	return head >= blockNumber && head-blockNumber >= c.cfg.Depth
}

func (c *Client) checkCreation(ctx context.Context, view *chainevidence.Block, number uint64, hash common.Hash) error {
	if hash == (common.Hash{}) || !c.isFinal(uint64(*view.Number), number) {
		return ErrDatasetNotReady
	}
	out, err := c.canonicalBlock(ctx, number, hash)
	if err == nil && out == nil {
		return ErrDatasetNotReady
	}
	return err
}

func (c *Client) nonce(ctx context.Context, view *chainevidence.Block, nonce uint64) (*big.Int, error) {
	return chainevidence.ReadContract(ctx, c.chain, view.Hash,
		chainevidence.ReadCall{To: c.cfg.FWSS, Data: contractevents.FWSS.PackClientNonces(c.cfg.Payer, uintBig(nonce))}, contractevents.FWSS.UnpackClientNonces)
}

func (c *Client) unusedNonce(ctx context.Context, nonce uint64) (*chainevidence.Block, error) {
	view, err := c.head(ctx)
	if err != nil {
		return nil, err
	}
	value, err := c.nonce(ctx, view, nonce)
	if err != nil {
		return nil, err
	}
	if value.Sign() != 0 {
		return nil, ErrNonceConsumed
	}
	return view, nil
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
