package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"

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
		destination, err := q.DueBatchDestination(ctx, storagesql.DueBatchDestinationParams{
			EligibleProviders: w.eligibleIDs(), ProviderScopes: w.eligibleScopes, ReadyMarginMs: readyMargin.Milliseconds(),
			BatchLimit: batchLimit, MaxPending: maxPendingBatches,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Curio allows each commitment root at most once in an AddPieces request.
		candidates, err := q.BatchCandidates(ctx, storagesql.BatchCandidatesParams{
			ProviderID: destination.ProviderID, ProviderScope: destination.ProviderScope, RequiredProfile: destination.RequiredProfile,
			RegistryID: destination.RegistryID,
			ReadyMarginMs: readyMargin.Milliseconds(), BatchLimit: batchLimit,
		})
		if err != nil || len(candidates) == 0 {
			return err
		}
		keys := make([][]byte, 0, len(candidates))
		for _, c := range candidates {
			keys = append(keys, c.PieceCid)
		}
		if err := lockProtection(ctx, tx, keys, destination.RequiredProfile); err != nil {
			return err
		}
		ids := make([]string, len(candidates))
		for i, candidate := range candidates {
			ids[i] = candidate.ID
		}
		// Serialize the scope's active batch count and dataset rotation only
		// after locking the planning keys. Never hold this lock across I/O.
		if err := q.LockBatchDestination(ctx, storagesql.LockBatchDestinationParams{
			ProviderID: destination.ProviderID, ProviderScope: destination.ProviderScope, RequiredProfile: destination.RequiredProfile,
		}); err != nil {
			return err
		}
		pending, err := q.CountPendingBatches(ctx, storagesql.CountPendingBatchesParams{
			ProviderID: destination.ProviderID, ProviderScope: destination.ProviderScope, RequiredProfile: destination.RequiredProfile,
		})
		if err != nil || pending >= maxPendingBatches {
			return err
		}
		dataset, err := q.LockNextDataset(ctx, storagesql.LockNextDatasetParams{
			ProviderID: destination.ProviderID, ProviderScope: destination.ProviderScope, RequiredProfile: destination.RequiredProfile,
			RegistryID: destination.RegistryID,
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
		ready, due, err := stillReady(ctx, q, ids, candidates)
		if err != nil || len(ready) == 0 || !due && len(ready) < batchLimit {
			return err
		}
		creation := Inclusion{TxHash: dataset.CreationTxHash, BlockHash: dataset.CreationBlockHash,
			BlockNumber: dataset.CreationBlockNumber, DataSetID: dataset.AssignedDatasetID,
			ClientDataSetID: dataset.ClientDatasetID, Success: true, Finalized: true}
		work = true
		return w.freezeBatch(ctx, tx, destination, dataset.ID, &creation, ready)
	})
	return work, err
}

func stillReady(ctx context.Context, q *storagesql.Queries, ids []string, candidates []storagesql.BatchCandidatesRow) ([]storagesql.BatchCandidatesRow, bool, error) {
	matching, err := q.RecheckBatchCandidates(ctx, storagesql.RecheckBatchCandidatesParams{
		PlacementIds: ids,
		ProtectionTarget: protectionTarget, ReadyMarginMs: readyMargin.Milliseconds(),
	})
	if err != nil {
		return nil, false, err
	}
	ready := candidates[:0]
	var i int
	var due bool
	for _, m := range matching {
		due = due || m.Due
		for candidates[i].ID != m.ID {
			i++
		}
		ready = append(ready, candidates[i])
		i++
	}
	return ready, due, nil
}

func (w *Worker) freezeBatch(ctx context.Context, tx pgx.Tx, destination storagesql.DueBatchDestinationRow, dataset string, creation *Inclusion, ready []storagesql.BatchCandidatesRow) error {
	pieces := make([]string, len(ready))
	placements := make([]string, len(ready))
	for i, placement := range ready {
		piece, err := piececid.ParseBinary(placement.PieceCid)
		if err != nil {
			return err
		}
		pieces[i], placements[i] = piece.String(), placement.ID
	}
	id, err := newID(ctx, tx)
	if err != nil {
		return err
	}
	var nonce uint64
	for nonce == 0 || nonce == creation.ClientDataSetID {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return err
		}
		// The upper half is reserved for operator-provisioned creations.
		nonce = binary.BigEndian.Uint64(seed[:]) & (1<<63 - 1)
	}
	intent := Intent{ID: id, ProviderID: destination.ProviderID, ProviderScope: destination.ProviderScope, Binding: w.binding,
		Nonce: nonce, Creation: creation, PieceCIDs: pieces}
	encoded, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	if err := claimBatchIntent(ctx, tx, &intent); err != nil {
		return err
	}
	q := storagesql.New(tx)
	if err := q.FreezeBatch(ctx, storagesql.FreezeBatchParams{
		ID: id, DatasetID: dataset, TargetDatasetID: creation.DataSetID, RequiredProfile: destination.RequiredProfile,
		Nonce: nonce, Intent: encoded, PlanBudgetMs: backendPlanBudget.Milliseconds(),
	}); err != nil {
		return err
	}
	if err := q.FreezeBatchEntries(ctx, storagesql.FreezeBatchEntriesParams{BatchID: id, PlacementIds: placements}); err != nil {
		return err
	}
	if err := q.ConsumeBatchReadiness(ctx, id); err != nil {
		return err
	}
	if err := q.SelectDataset(ctx, dataset); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func claimBatchIntent(ctx context.Context, tx pgx.Tx, intent *Intent) error {
	// The receipt anchor gates local issue; the chain and client dataset IDs
	// are the immutable dataset inputs to the authorization digest.
	var account struct {
		ID, ProviderID, ProviderScope     string
		Binding                           Binding
		Nonce, DataSetID, ClientDataSetID uint64
		PieceCIDs                         []string
	}
	account.ID, account.ProviderID, account.ProviderScope = intent.ID, intent.ProviderID, intent.ProviderScope
	account.Binding, account.Nonce, account.PieceCIDs = intent.Binding, intent.Nonce, intent.PieceCIDs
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
		ChainID: intent.Binding.ChainID, Payer: intent.Binding.Payer,
		Nonce: uint256.FromUint64(intent.Nonce), Role: "add", AuthorizationDigest: digest[:],
	}})
}
