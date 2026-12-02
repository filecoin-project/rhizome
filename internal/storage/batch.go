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

type readyPlacement struct {
	id    string
	piece piececid.Piece
}

func (w *Worker) freezeOne(ctx context.Context) (bool, error) {
	eligible := w.eligibleIDs()
	scopes := make([]string, len(eligible))
	for i, id := range eligible {
		scopes[i] = w.providers[id].Scope
	}
	var work bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		provider, err := q.DueBatchProvider(ctx, storagesql.DueBatchProviderParams{
			EligibleProviders: eligible, ProviderScopes: scopes, ReadyMarginMs: readyMargin.Milliseconds(),
			BatchLimit: batchLimit, MaxPending: maxPendingBatches,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		candidates, err := w.batchCandidates(ctx, tx, provider)
		if err != nil || len(candidates) == 0 {
			return err
		}
		keys := make([][]byte, 0, len(candidates))
		for _, c := range candidates {
			keys = append(keys, c.piece.Bytes)
		}
		if err := lockPieces(ctx, tx, keys); err != nil {
			return err
		}
		if err := q.EnsureSlot(ctx, provider); err != nil {
			return err
		}
		dataset, cooled, err := lockSlot(ctx, tx, provider)
		if err != nil || cooled {
			return err
		}
		var creation *Inclusion
		var generation int64
		if dataset != "" {
			var scope string
			creation, scope, generation, err = lockDataset(ctx, tx, dataset)
			if err != nil || creation == nil || scope != w.providers[provider].Scope {
				return err
			}
			pending, err := q.CountPendingBatches(ctx, storagesql.CountPendingBatchesParams{DatasetID: dataset, ProviderID: provider})
			if err != nil || pending >= maxPendingBatches {
				return err
			}
		}
		ready, due, err := w.stillReady(ctx, tx, candidates, eligible)
		if err != nil || len(ready) == 0 {
			return err
		}
		if dataset == "" {
			work = true
			return w.createDataset(ctx, tx, provider)
		}
		if !due && len(ready) < batchLimit {
			return nil
		}
		work = true
		return w.freezeBatch(ctx, tx, provider, dataset, generation, creation, ready)
	})
	return work, err
}

func (w *Worker) batchCandidates(ctx context.Context, tx pgx.Tx, provider string) ([]readyPlacement, error) {
	// Curio allows each commitment root at most once in an AddPieces request.
	rows, err := storagesql.New(tx).BatchCandidates(ctx, storagesql.BatchCandidatesParams{
		ProviderID: provider, ReadyMarginMs: readyMargin.Milliseconds(), BatchLimit: batchLimit,
	})
	if err != nil {
		return nil, err
	}
	placements := make([]readyPlacement, 0, len(rows))
	for _, row := range rows {
		piece, err := piececid.ParseBinary(row.PieceCid)
		if err != nil {
			return nil, err
		}
		placements = append(placements, readyPlacement{id: row.ID, piece: piece})
	}
	return placements, nil
}

func (w *Worker) stillReady(ctx context.Context, tx pgx.Tx, candidates []readyPlacement, eligible []string) ([]readyPlacement, bool, error) {
	ids := make([]string, len(candidates))
	for i, p := range candidates {
		ids[i] = p.id
	}
	matching, err := storagesql.New(tx).RecheckBatchCandidates(ctx, storagesql.RecheckBatchCandidatesParams{
		PlacementIds: ids, EligibleProviders: eligible, ProtectionTarget: protectionTarget, ReadyMarginMs: readyMargin.Milliseconds(),
	})
	if err != nil {
		return nil, false, err
	}
	ready := candidates[:0]
	var i int
	var due bool
	for _, m := range matching {
		due = due || m.Due
		for candidates[i].id != m.ID {
			i++
		}
		ready = append(ready, candidates[i])
		i++
	}
	return ready, due, nil
}

func lockSlot(ctx context.Context, tx pgx.Tx, provider string) (string, bool, error) {
	row, err := storagesql.New(tx).LockSlot(ctx, provider)
	return row.CurrentID, row.Cooled, err
}

func lockDataset(ctx context.Context, tx pgx.Tx, id string) (*Inclusion, string, int64, error) {
	row, err := storagesql.New(tx).LockDataset(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", 0, nil
	}
	if err != nil {
		return nil, "", 0, err
	}
	if !row.ReadyForAdditions {
		return nil, row.ProviderScope, 0, nil
	}
	return &Inclusion{TxHash: row.EffectTxHash, BlockHash: row.EffectBlockHash, BlockNumber: row.EffectBlockNumber,
		DataSetID: row.AssignedDatasetID, ClientDataSetID: row.Nonce, Success: true, Finalized: true},
		row.ProviderScope, row.ConfirmationGeneration, nil
}

func (w *Worker) createDataset(ctx context.Context, tx pgx.Tx, provider string) error {
	id, err := w.freezeIntent(ctx, tx, provider, nil, nil)
	if err != nil {
		return err
	}
	q := storagesql.New(tx)
	if err := q.CreateDataset(ctx, storagesql.CreateDatasetParams{ID: id, ProviderID: provider}); err != nil {
		return err
	}
	if err := q.SelectDataset(ctx, storagesql.SelectDatasetParams{DatasetID: id, ProviderID: provider}); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func (w *Worker) freezeBatch(ctx context.Context, tx pgx.Tx, provider, dataset string, generation int64, creation *Inclusion, ready []readyPlacement) error {
	pieces := make([]string, len(ready))
	placements := make([]string, len(ready))
	for i, placement := range ready {
		pieces[i], placements[i] = placement.piece.String(), placement.id
	}
	id, err := w.freezeIntent(ctx, tx, provider, creation, pieces)
	if err != nil {
		return err
	}
	q := storagesql.New(tx)
	if err := q.FreezeBatch(ctx, storagesql.FreezeBatchParams{
		ID: id, DatasetID: dataset, TargetDatasetID: creation.DataSetID, TargetCreationGeneration: generation,
	}); err != nil {
		return err
	}
	if err := q.FreezeBatchEntries(ctx, storagesql.FreezeBatchEntriesParams{BatchID: id, PlacementIds: placements}); err != nil {
		return err
	}
	if err := q.ConsumeBatchReadiness(ctx, id); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func (w *Worker) freezeIntent(ctx context.Context, tx pgx.Tx, provider string, creation *Inclusion, pieces []string) (string, error) {
	id, err := newID(ctx, tx)
	if err != nil {
		return "", err
	}
	var nonce uint64
	for nonce == 0 {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return "", err
		}
		nonce = binary.BigEndian.Uint64(seed[:])
	}
	intent := Intent{ID: id, ProviderID: provider, ProviderScope: w.providers[provider].Scope, Binding: w.binding,
		Nonce: nonce, Creation: creation, PieceCIDs: pieces}
	encoded, err := json.Marshal(intent)
	if err != nil {
		return "", err
	}
	// The receipt anchor gates local issue; the chain and client dataset IDs
	// are the immutable dataset inputs to the authorization digest.
	var account struct {
		ID, ProviderID, ProviderScope     string
		Binding                           Binding
		Nonce, DataSetID, ClientDataSetID uint64
		PieceCIDs                         []string
	}
	account.ID, account.ProviderID, account.ProviderScope = id, provider, intent.ProviderScope
	account.Binding, account.Nonce, account.PieceCIDs = w.binding, nonce, pieces
	kind := "create"
	if creation != nil {
		kind = "add"
		account.DataSetID, account.ClientDataSetID = creation.DataSetID, creation.ClientDataSetID
	}
	semantic, err := json.Marshal(account)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(semantic)
	var operation pgtype.UUID
	if err := operation.Scan(id); err != nil {
		return "", err
	}
	if err := txmanager.ClaimFWSS(ctx, tx, "storage", operation, []txmanager.FWSSClaim{{
		ChainID: w.binding.ChainID, FWSS: w.binding.FWSS, Payer: w.binding.Payer,
		Nonce: uint256.FromUint64(nonce), Role: kind, AuthorizationDigest: digest[:],
	}}); err != nil {
		return "", err
	}
	err = storagesql.New(tx).FreezeOperation(ctx, storagesql.FreezeOperationParams{
		ID: id, ProviderID: provider, Kind: kind, Nonce: nonce, Intent: encoded, PlanBudgetMs: backendPlanBudget.Milliseconds(),
	})
	return id, err
}
