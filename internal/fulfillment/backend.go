package fulfillment

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/store"
)

const (
	backendCreateKey = "backend/create"
	placementPrefix  = "backend/piece/"
	providerRetryGap = 8 // epochs; avoid repeated provider sends while a response is uncertain
)

func datasetPlacementPrefix(id uint64) string {
	return placementPrefix + strconv.FormatUint(id, 10) + "/"
}

type backendSlot struct {
	Operation  backend.Operation
	Hash       common.Hash
	LastIssue  *uint64
	LastRevert *backend.Inclusion
	Orphaned   bool
	Inclusion  *backend.Inclusion
}

func (w *Worker) advanceBackend(ctx context.Context, lease fulfillmentstore.Lease) error {
	cid, err := w.admission.NextSourcePiece(ctx, w.providerID, w.pieceCursor)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if cid == "" {
		create, _, err := loadRecord[backendSlot](ctx, w.saved, w.scope, backendCreateKey)
		if err != nil || create.Operation.Kind == "" {
			return err
		}
	}
	height, err := w.backend.Head(ctx)
	if err != nil {
		return err
	}
	created, err := w.reconcileBackend(ctx, lease, backendCreateKey, height, nil, w.backend.PrepareCreate)
	if err != nil || created == nil {
		return err
	}
	prefix := datasetPlacementPrefix(created.DataSetID)
	if w.scanPlacement || cid == "" {
		w.scanPlacement = false
		row, err := w.saved.NextRecord(ctx, w.scope, prefix, w.backendCursor)
		switch {
		case errors.Is(err, fulfillmentstore.ErrNotFound):
			w.backendCursor = ""
		case err != nil:
			return err
		default:
			w.backendCursor = row.Key
			_, err := w.reconcileBackend(ctx, lease, row.Key, height, created, nil)
			return err
		}
	}
	if cid == "" {
		return nil
	}
	w.pieceCursor, w.scanPlacement = cid, true
	_, err = w.reconcileBackend(ctx, lease, prefix+cid, height, created, func(ctx context.Context, nonce uint64) (backend.Operation, error) {
		return w.backend.PrepareAdd(ctx, created, nonce, []string{cid})
	})
	return err
}

func (w *Worker) reconcileBackend(ctx context.Context, lease fulfillmentstore.Lease, key string, height uint64, creation *backend.Inclusion, prepare func(context.Context, uint64) (backend.Operation, error)) (*backend.Inclusion, error) {
	slot, rev, err := loadRecord[backendSlot](ctx, w.saved, w.scope, key)
	if err != nil {
		return nil, err
	}
	checkpoint := func() error {
		if err := saveRecord(ctx, w.saved, lease, key, rev, slot); err != nil {
			return err
		}
		rev++
		return nil
	}
	if rev == 0 {
		if prepare == nil {
			return nil, errors.New("missing persisted Curio operation")
		}
		nonce, err := newBackendNonce()
		if err != nil {
			return nil, err
		}
		slot.Operation, err = prepare(ctx, nonce)
		if err != nil {
			return nil, err
		}
		if err := checkpoint(); err != nil {
			return nil, err
		}
	}
	if creation != nil && slot.Operation.CreationBlockHash != creation.BlockHash {
		if slot.Operation.DataSetID != creation.DataSetID || slot.Operation.ClientDataSetID != creation.ClientDataSetID {
			return nil, errors.New("replacement creation does not bind the retained append")
		}
		// Block reference is mutable evidence, not the signed authorization.
		slot.Operation.CreationBlockHash, slot.Operation.CreationBlockNumber = creation.BlockHash, creation.BlockNumber
		if err := checkpoint(); err != nil {
			return nil, err
		}
	}
	if slot.Inclusion != nil {
		canonical, err := w.backend.Canonical(ctx, slot.Inclusion)
		if err != nil {
			return nil, err
		}
		if canonical {
			if !slot.Inclusion.Success {
				slot.LastRevert, slot.Inclusion, slot.Hash, slot.Orphaned = slot.Inclusion, nil, common.Hash{}, false
				if err := checkpoint(); err != nil {
					return nil, err
				}
			} else if slot.Inclusion.ProviderTracked {
				if slot.Operation.Kind != backend.Create {
					return slot.Inclusion, nil
				}
				ready, err := w.backend.CreationReady(ctx, slot.Inclusion)
				if err != nil || !ready {
					return nil, err
				}
				return slot.Inclusion, nil
			}
		} else {
			// Keep the provider's original response alias for a replacement
			// or re-inclusion until it has been reconciled.
			slot.Inclusion, slot.LastIssue, slot.Orphaned = nil, &height, true
			if err := checkpoint(); err != nil {
				return nil, err
			}
		}
	}
	inclusion, err := w.backend.Observe(ctx, slot.Operation, slot.Hash)
	if err != nil {
		return nil, err
	}
	if inclusion != nil {
		first := slot.Inclusion == nil || slot.Inclusion.BlockHash != inclusion.BlockHash || slot.Inclusion.ProviderTracked != inclusion.ProviderTracked || slot.Inclusion.Finalized != inclusion.Finalized
		if first {
			slot.Inclusion, slot.Orphaned = inclusion, false
			if err := checkpoint(); err != nil {
				return nil, err
			}
			w.logger.InfoContext(ctx, "backend outcome", "kind", slot.Operation.Kind, "dataset_id", inclusion.DataSetID,
				"tx_hash", inclusion.TxHash, "success", inclusion.Success, "provider_tracked", inclusion.ProviderTracked, "confirmed_depth", inclusion.Finalized)
		}
		if readyBackend(slot.Operation.Kind, inclusion) {
			return inclusion, nil
		}
		return nil, nil
	}
	if slot.Inclusion != nil ||
		(slot.LastIssue != nil && height >= *slot.LastIssue && height-*slot.LastIssue < providerRetryGap) {
		return nil, nil
	}
	if slot.Hash != (common.Hash{}) && !slot.Orphaned {
		retry, err := w.backend.ProviderRetryable(ctx, slot.Operation, slot.Hash)
		if err != nil || !retry {
			return nil, err
		}
	}
	// Commit exact request, signed FWSS nonce and issue time before contacting
	// Curio. Timeout does not license a fresh authorization. A bounded replay
	// can only use these same bytes, and only after checking the chain outcome.
	slot.LastIssue = &height
	if err := checkpoint(); err != nil {
		return nil, err
	}
	hash, err := w.backend.Submit(ctx, slot.Operation)
	if err != nil {
		return nil, fmt.Errorf("submit retained Curio request: %w", err)
	}
	slot.Hash, slot.Orphaned = hash, false
	return nil, checkpoint()
}

func readyBackend(kind backend.Kind, inclusion *backend.Inclusion) bool {
	return inclusion.Success && inclusion.ProviderTracked && (kind != backend.Create || inclusion.Finalized)
}

func newBackendNonce() (uint64, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(raw[:]) | 1<<63, nil
}
