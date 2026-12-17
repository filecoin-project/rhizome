package chainevidence

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

// View identifies one immutable EVM state snapshot.
type View struct {
	BlockHash   common.Hash
	BlockNumber uint64
}

// ErrViewNotCanonical means the chain no longer reports the pinned block at its height.
var ErrViewNotCanonical = errors.New("pinned view is no longer canonical")

// IsAncestor reports whether ancestor is on the branch rooted at view,
// including view itself. A false result without error requires a canonical
// view and positive evidence, not an unavailable lookup or a changed view.
func IsAncestor(ctx context.Context, client *rpc.Client, view, ancestor View) (bool, error) {
	if ancestor.BlockHash == (common.Hash{}) {
		return false, errors.New("missing ancestor hash")
	}
	head, err := pinnedBlock(ctx, client, view)
	if err != nil {
		return false, err
	}
	if view.BlockNumber <= ancestor.BlockNumber {
		return view == ancestor, nil
	}
	if head.ParentHash == ancestor.BlockHash {
		return true, nil
	}
	if view.BlockNumber-ancestor.BlockNumber == 1 && head.ParentHash != (common.Hash{}) {
		return false, nil
	}

	// Finality lets old creations use an indexed height lookup, rather than
	// walking the whole chain. It is not a gate for unfinalized creations.
	finalized, err := ReadBlock(ctx, client, "finalized")
	if err == nil && finalized != nil &&
		ancestor.BlockNumber <= uint64(*finalized.Number) && uint64(*finalized.Number) < view.BlockNumber {
		block, err := ReadBlock(ctx, client, hexutil.Uint64(ancestor.BlockNumber))
		if err != nil {
			return false, err
		}
		if block != nil {
			if uint64(*block.Number) != ancestor.BlockNumber {
				return false, errors.New("finalized ancestor lookup returned the wrong height")
			}
			_, err = pinnedBlock(ctx, client, view)
			return block.Hash == ancestor.BlockHash && err == nil, err
		}
	}

	// Height reads on their own can mix branches. Follow only the parent
	// hashes of the pinned view; a jump below the target is a skipped epoch.
	parentHash := head.ParentHash
	number := view.BlockNumber
	for number > ancestor.BlockNumber && parentHash != ancestor.BlockHash {
		var parent *struct {
			Hash, ParentHash common.Hash
			Number           *hexutil.Uint64
		}
		if parentHash == (common.Hash{}) {
			return false, errors.New("missing parent hash in pinned chain history")
		}
		if err := client.CallContext(ctx, &parent, "eth_getBlockByHash", parentHash, false); err != nil {
			return false, err
		}
		if parent == nil || parent.Hash != parentHash || parent.Number == nil || uint64(*parent.Number) >= number {
			return false, errors.New("invalid or unavailable parent in pinned chain history")
		}
		number, parentHash = uint64(*parent.Number), parent.ParentHash
	}
	_, err = pinnedBlock(ctx, client, view)
	return number > ancestor.BlockNumber && parentHash == ancestor.BlockHash && err == nil, err
}

func pinnedBlock(ctx context.Context, client *rpc.Client, view View) (*Block, error) {
	block, err := CanonicalBlock(ctx, client, view.BlockNumber, view.BlockHash)
	if err != nil {
		return nil, fmt.Errorf("verify pinned view: %w", err)
	}
	if block == nil {
		return nil, ErrViewNotCanonical
	}
	return block, nil
}
