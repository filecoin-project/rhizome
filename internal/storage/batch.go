package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (w *Worker) freezeOne(ctx context.Context) (bool, error) {
	var work bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		eligible := w.bindings.eligible
		destination, err := q.DueBatchDestination(ctx, storagesql.DueBatchDestinationParams{
			EligibleProviders: eligible.providers, EligiblePayees: eligible.payees, ReadyMarginMs: readyMargin.Milliseconds(),
			ProtectionTarget: protectionTarget,
			BatchLimit:       batchLimit, MaxPending: maxPendingBatches,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Curio allows each commitment root at most once in an AddPieces request.
		candidates, err := q.BatchCandidates(ctx, storagesql.BatchCandidatesParams{
			ProviderID: destination.ProviderID, Payee: destination.Payee, RequiredProfile: destination.RequiredProfile,
			ProtectionTarget: protectionTarget,
			ReadyMarginMs:    readyMargin.Milliseconds(), BatchLimit: batchLimit,
		})
		if err != nil || len(candidates) == 0 {
			return err
		}
		keys := make([][]byte, len(candidates))
		ids := make([]string, len(candidates))
		for i, candidate := range candidates {
			keys[i], ids[i] = candidate.PieceCid, candidate.ID
		}
		if err := lockProtection(ctx, tx, keys, destination.RequiredProfile); err != nil {
			return err
		}
		// Serialize the SP's active batch count and dataset rotation only
		// after locking the planning keys. Never hold this lock across I/O.
		if err := q.LockBatchDestination(ctx, storagesql.LockBatchDestinationParams{
			ProviderID: destination.ProviderID, RequiredProfile: destination.RequiredProfile,
		}); err != nil {
			return err
		}
		pending, err := q.CountPendingBatches(ctx, storagesql.CountPendingBatchesParams{
			ProviderID: destination.ProviderID, RequiredProfile: destination.RequiredProfile,
		})
		if err != nil || pending >= maxPendingBatches {
			return err
		}
		dataset, err := q.LockNextDataset(ctx, storagesql.LockNextDatasetParams{
			ProviderID: destination.ProviderID, Payee: destination.Payee, RequiredProfile: destination.RequiredProfile,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.LockBatchCandidateSources(ctx, ids); err != nil {
			return err
		}
		ready, err := q.RecheckBatchCandidates(ctx, storagesql.RecheckBatchCandidatesParams{
			SourceIds: ids, RequiredProfile: destination.RequiredProfile, Payee: destination.Payee,
			ProtectionTarget: protectionTarget, ReadyMarginMs: readyMargin.Milliseconds(),
		})
		if err != nil || len(ready) == 0 {
			return err
		}
		// Readiness may shrink while we wait for locks. It must not
		// introduce another source or piece for which we took no lock.
		locked := 0
		for _, candidate := range ready {
			for locked < len(candidates) && candidates[locked].ID != candidate.ID {
				locked++
			}
			assert.That(ctx, locked < len(candidates) && bytes.Equal(candidates[locked].PieceCid, candidate.PieceCid),
				"rechecked batch is an ordered subset of the locked sources and pieces",
				"source_id", candidate.ID, "dataset_id", dataset.ID)
			locked++
		}
		if len(ready) < batchLimit && !slices.ContainsFunc(ready, func(candidate storagesql.RecheckBatchCandidatesRow) bool { return candidate.Due }) {
			return nil
		}
		creation := Inclusion{TxHash: dataset.CreationTxHash, BlockHash: dataset.CreationBlockHash,
			BlockNumber: dataset.CreationBlockNumber, DataSetID: dataset.AssignedDatasetID,
			ClientDataSetID: dataset.ClientDatasetID, Success: true, Finalized: true}
		work = true
		return w.freezeBatch(ctx, tx, destination, dataset.ID, &creation, ready)
	})
	return work, err
}

func (w *Worker) freezeBatch(ctx context.Context, tx pgx.Tx, destination storagesql.DueBatchDestinationRow, dataset string, creation *Inclusion, ready []storagesql.RecheckBatchCandidatesRow) error {
	assert.That(ctx, len(ready) > 0 && len(ready) <= batchLimit, "backend batch size is within its planning bounds",
		"dataset_id", dataset, "candidate_count", len(ready))
	pieces := make([]string, len(ready))
	sources := make([]string, len(ready))
	roots := make(map[[32]byte]struct{}, len(ready))
	for i, candidate := range ready {
		piece, err := piececid.ParseBinary(candidate.PieceCid)
		if err != nil {
			return err
		}
		roots[piece.Root()] = struct{}{}
		pieces[i], sources[i] = piece.String(), candidate.ID
	}
	// Planning selects distinct roots; the recheck can only narrow that selection.
	assert.That(ctx, len(roots) == len(ready), "backend batch candidates have unique commitment roots",
		"dataset_id", dataset, "candidate_count", len(ready), "root_count", len(roots))
	id, err := newID(ctx, tx)
	if err != nil {
		return err
	}
	var nonce uint64
	for nonce == 0 || uint256.FromUint64(nonce) == creation.ClientDataSetID {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return err
		}
		// Choose add nonces from the low 63 bits so provisioning can avoid this range.
		nonce = binary.BigEndian.Uint64(seed[:]) & (1<<63 - 1)
	}
	intent := Intent{ID: id, ProviderID: destination.ProviderID,
		Nonce: nonce, Creation: creation, PieceCIDs: pieces}
	if err := claimBatchIntent(ctx, tx, w.binding, &intent); err != nil {
		return err
	}
	q := storagesql.New(tx)
	if err := q.FreezeBatch(ctx, storagesql.FreezeBatchParams{
		ID: id, DatasetID: dataset, Nonce: nonce, PlanBudgetMs: backendPlanBudget.Milliseconds(),
	}); err != nil {
		return err
	}
	frozen, err := q.FreezeBatchEntries(ctx, storagesql.FreezeBatchEntriesParams{BatchID: id, SourceIds: sources})
	if err != nil {
		return err
	}
	assert.That(ctx, len(frozen) == len(ready), "frozen batch contains every locked source",
		"batch_id", id, "entry_count", len(frozen), "source_count", len(ready))
	// RETURNING order is immaterial: Curio's assignment order is encoded
	// by entry_index and must match the order used to claim the FWSS nonce.
	for _, entry := range frozen {
		i := int(entry.EntryIndex)
		assert.That(ctx, i >= 0 && i < len(ready) && entry.SourceID == ready[i].ID && bytes.Equal(entry.PieceCid, ready[i].PieceCid),
			"frozen batch preserves the source and piece of each authorization slot",
			"batch_id", id, "entry_index", i, "source_id", entry.SourceID)
	}
	if err := q.SelectDataset(ctx, dataset); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func claimBatchIntent(ctx context.Context, tx pgx.Tx, binding Binding, intent *Intent) error {
	// The receipt anchor gates local issue; the chain and client dataset IDs
	// are the immutable dataset inputs to the authorization digest.
	var account struct {
		ID, ProviderID   string
		Binding          Binding
		Nonce, DataSetID uint64
		ClientDataSetID  uint256.Int
		PieceCIDs        []string
	}
	account.ID, account.ProviderID = intent.ID, intent.ProviderID
	account.Binding, account.Nonce, account.PieceCIDs = binding, intent.Nonce, intent.PieceCIDs
	account.DataSetID, account.ClientDataSetID = intent.Creation.DataSetID, intent.Creation.ClientDataSetID
	semantic, err := json.Marshal(account)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(semantic)
	var operation pgtype.UUID
	if err := operation.Scan(intent.ID); err != nil {
		return err
	}
	return txmanager.ClaimFWSS(ctx, tx, "storage", operation, []txmanager.FWSSClaim{{
		ChainID: binding.ChainID, Payer: binding.Payer,
		Nonce: uint256.FromUint64(intent.Nonce), Role: "add", AuthorizationDigest: digest[:],
	}})
}
