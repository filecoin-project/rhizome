package storage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

const (
	backendPlanBudget = 2 * time.Minute
	backendCooldown   = time.Minute
	backendLateBudget = 15 * time.Minute
	maxPendingBatches = 4
)

type backendWork struct {
	intent               Intent
	dataset, statusHash  string
	keys                 [][]byte
	prepared             []byte
	current              *Inclusion
	issued, abandoned    bool
	targetChanged        bool
	targetApplies        bool
	checkedAt, planUntil time.Time
	trackUntil           time.Time
}

func (s *Store) readBackendWork(ctx context.Context, id string) (backendWork, error) {
	var work backendWork
	row, err := s.q.ReadBackendWork(ctx, id)
	if err != nil {
		return work, err
	}
	work.dataset, work.statusHash, work.prepared = row.Dataset, row.StatusHash, row.Prepared
	work.issued, work.abandoned = row.Issued, row.Abandoned
	work.targetChanged, work.targetApplies = row.TargetChanged, row.TargetApplies
	work.checkedAt, work.planUntil, work.trackUntil = row.CheckedAt.Time, row.PlanUntil.Time, row.TrackUntil.Time
	if err := json.Unmarshal(row.Intent, &work.intent); err != nil {
		return work, err
	}
	if work.intent.ID != id || work.intent.ProviderID != row.ProviderID || work.intent.Nonce != row.Nonce ||
		row.IsCreation != (work.intent.Creation == nil) || !row.IsCreation && work.intent.Creation.DataSetID != row.DatasetID {
		return work, errors.New("backend operation disagrees with its frozen intent")
	}
	if !row.IsCreation {
		work.keys, err = s.q.BatchPieceCIDs(ctx, id)
		if err != nil {
			return work, err
		}
	}
	if row.EffectTxHash != "" {
		effect := Inclusion{TxHash: row.EffectTxHash, BlockHash: row.EffectBlockHash, BlockNumber: row.EffectBlockNumber,
			DataSetID: row.DatasetID, ClientDataSetID: row.Nonce, Success: true, Finalized: row.ReadyForAdditions}
		if !row.IsCreation {
			effect.ClientDataSetID = work.intent.Creation.ClientDataSetID
			count := int(row.AssignmentCount)
			if count != len(work.keys) || count != len(work.intent.PieceCIDs) || count == 0 {
				return work, errors.New("backend assignment disagrees with its frozen batch")
			}
			effect.PieceIDs = make([]uint64, count)
			for j := range effect.PieceIDs {
				effect.PieceIDs[j] = row.AssignmentFirst + uint64(j)
			}
		}
		work.current = &effect
	}
	return work, nil
}

func (w *Worker) advanceBackend(ctx context.Context, c ioClaim) error {
	work, err := w.store.readBackendWork(ctx, c.id)
	if err != nil {
		return err
	}
	if work.intent.Binding != w.binding {
		return errors.New("frozen backend operation belongs to a different deployment")
	}
	previous := work.current
	if !work.targetApplies && (previous != nil || !work.abandoned || !work.trackUntil.IsZero()) {
		return w.publishBackend(ctx, c, work, Observation{Orphaned: true})
	}
	// A creation has no accepting slot until it reaches depth. Its known
	// prefinal inclusion remains useful while we watch it, but cannot reserve
	// the slot past the same deadline as an otherwise unresolved creation.
	if previous == nil || work.intent.Creation == nil && !previous.Finalized {
		if work.abandoned {
			if work.trackUntil.IsZero() || !work.checkedAt.Before(work.trackUntil) {
				return w.finishBackend(ctx, c, -1)
			}
		} else if !work.checkedAt.Before(work.planUntil) || work.targetChanged {
			return w.store.begin(ctx, func(tx pgx.Tx) error {
				if _, err := lockBackend(ctx, tx, work); err != nil {
					return err
				}
				return abandonBackend(ctx, tx, c, work, work.issued || !work.targetChanged, true)
			})
		}
	}
	if work.issued && work.statusHash == "" {
		// The authorization may have escaped, but there is no status resource
		// we can attribute to it. Do not retry the POST or discover a hash.
		return w.finishBackend(ctx, c, work.planUntil.Sub(work.checkedAt))
	}
	provider, err := w.provider(work.intent.ProviderID)
	if err != nil {
		return err
	}
	if provider.Scope != work.intent.ProviderScope {
		return errors.New("backend operation's original provider scope is not configured")
	}
	ops := provider.Operations
	if len(work.prepared) == 0 {
		return w.prepareBackend(ctx, c, work, ops)
	}
	if !work.issued {
		return w.submitBackend(ctx, c, work, ops)
	}

	observed, observeErr := ops.Observe(ctx, work.prepared, work.statusHash, previous)
	if observed.Orphaned && previous != nil {
		// Commit positive retirement before trying to install a replacement.
		return w.publishBackend(ctx, c, work, Observation{Orphaned: true, Failed: observed.Failed})
	}
	if observeErr != nil {
		return observeErr
	}
	if err := validateObservation(work.intent, observed); err != nil {
		return err
	}
	if previous != nil && observed.Failed {
		return errors.New("backend observation contradicted its validated prior context")
	}
	if current := observed.Inclusion; current != nil && current.Success {
		if previous == nil {
			return w.publishBackend(ctx, c, work, observed)
		}
		if !sameEffect(previous, current) {
			return errors.New("backend effect changed without positive orphan evidence")
		}
		if previous.BlockHash != "" && current.BlockHash == "" {
			current.BlockHash, current.BlockNumber = previous.BlockHash, previous.BlockNumber
		}
		creation := work.intent.Creation == nil
		current.Finalized = creation && (current.Finalized || previous.Finalized)
		if previous.BlockHash != current.BlockHash || previous.Finalized != current.Finalized {
			return w.publishBackend(ctx, c, work, observed)
		}
	}
	if observed.Failed {
		return w.publishBackend(ctx, c, work, observed)
	}
	if previous != nil && (work.intent.Creation != nil || previous.Finalized) {
		return w.finishBackend(ctx, c, checkInclusion)
	}
	until := work.planUntil
	if !work.trackUntil.IsZero() {
		until = work.trackUntil
	}
	return w.finishBackend(ctx, c, min(retryDelay, until.Sub(work.checkedAt)))
}

func (w *Worker) finishBackend(ctx context.Context, c ioClaim, delay time.Duration) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, delay) })
}

// Keep the same piece -> provider lock order as batch freezing. The provider
// lock also serializes creation, its slot, and all its additions.
func lockBackend(ctx context.Context, tx pgx.Tx, work backendWork) (string, error) {
	if err := lockPieces(ctx, tx, work.keys); err != nil {
		return "", err
	}
	slot, _, err := lockSlot(ctx, tx, work.intent.ProviderID)
	return slot, err
}

func (w *Worker) issueContext(ctx context.Context, tx pgx.Tx, c ioClaim, work backendWork, eligible []string) (bool, *Inclusion, error) {
	slot, err := lockBackend(ctx, tx, work)
	if err != nil {
		return false, nil, err
	}
	q := storagesql.New(tx)
	state, err := q.BackendIssueState(ctx, c.id)
	if err != nil {
		return false, nil, err
	}
	if state.Closed {
		return false, nil, errLostClaim
	}
	if state.Expired {
		return false, nil, abandonBackend(ctx, tx, c, work, true, false)
	}
	if !slices.Contains(eligible, work.intent.ProviderID) {
		return false, nil, abandonBackend(ctx, tx, c, work, work.intent.Creation == nil, false)
	}
	if work.intent.Creation == nil {
		return true, nil, fenceIO(ctx, tx, c)
	}
	if slot != work.dataset {
		return false, nil, abandonBackend(ctx, tx, c, work, false, false)
	}
	anchor, scope, _, err := lockDataset(ctx, tx, work.dataset)
	if err != nil {
		return false, nil, err
	}
	if anchor == nil {
		return false, nil, finishIO(ctx, tx, c, retryDelay)
	}
	applies, err := q.BatchTargetApplies(ctx, c.id)
	if err != nil {
		return false, nil, err
	}
	if !applies || scope != work.intent.ProviderScope || anchor.ClientDataSetID != work.intent.Creation.ClientDataSetID {
		return false, nil, abandonBackend(ctx, tx, c, work, false, false)
	}
	allReady, err := q.BatchSourcesStillReady(ctx, storagesql.BatchSourcesStillReadyParams{
		BatchID: c.id, EligibleProviders: eligible, ProtectionTarget: protectionTarget,
	})
	if err != nil {
		return false, nil, err
	}
	if !allReady {
		return false, nil, abandonBackend(ctx, tx, c, work, false, false)
	}
	return true, anchor, fenceIO(ctx, tx, c)
}

func (w *Worker) prepareBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	eligible := w.eligibleIDs()
	var canPrepare bool
	var anchor *Inclusion
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canPrepare, anchor, err = w.issueContext(ctx, tx, c, work, eligible)
		return err
	}); err != nil || !canPrepare {
		return err
	}
	intent := work.intent
	intent.Creation = anchor
	request, err := ops.Prepare(ctx, intent)
	if err != nil {
		return err
	}
	if len(request) == 0 {
		return errors.New("provider preparation returned no exact request")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if _, err := lockBackend(ctx, tx, work); err != nil {
			return err
		}
		if err := storagesql.New(tx).SetBackendPrepared(ctx, storagesql.SetBackendPreparedParams{ID: c.id, Prepared: request}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, 0)
	})
}

func (w *Worker) submitBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	eligible := w.eligibleIDs()
	var canSubmit bool
	var anchor *Inclusion
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canSubmit, anchor, err = w.issueContext(ctx, tx, c, work, eligible)
		if err != nil || !canSubmit {
			return err
		}
		if err := storagesql.New(tx).MarkBackendIssued(ctx, c.id); err != nil {
			return err
		}
		return fenceIO(ctx, tx, c)
	}); err != nil || !canSubmit {
		return err
	}
	hash, err := ops.Submit(ctx, work.prepared, anchor)
	if err != nil {
		return err
	}
	if !validHash(hash) {
		return errors.New("backend submission returned no valid status hash")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if _, err := lockBackend(ctx, tx, work); err != nil {
			return err
		}
		if err := storagesql.New(tx).SaveBackendStatus(ctx, storagesql.SaveBackendStatusParams{ID: c.id, StatusHash: hash}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, retryDelay)
	})
}

func validateObservation(intent Intent, observation Observation) error {
	i := observation.Inclusion
	if i == nil {
		return nil
	}
	if !validHash(i.TxHash) || i.BlockHash != "" && !validHash(i.BlockHash) || i.BlockHash == "" && (i.BlockNumber != 0 || i.Finalized) ||
		i.Success && (observation.Failed || observation.Orphaned) || !i.Success && len(i.PieceIDs) != 0 {
		return errors.New("invalid backend inclusion evidence")
	}
	if !i.Success {
		return nil
	}
	if intent.Creation == nil {
		if i.BlockHash == "" || i.DataSetID == 0 || i.ClientDataSetID != intent.Nonce || len(i.PieceIDs) != 0 {
			return errors.New("creation inclusion differs from its frozen intent")
		}
		return nil
	}
	if i.DataSetID != intent.Creation.DataSetID || i.ClientDataSetID != intent.Creation.ClientDataSetID || len(i.PieceIDs) != len(intent.PieceCIDs) || len(i.PieceIDs) == 0 {
		return errors.New("AddPieces inclusion differs from the frozen batch")
	}
	if uint64(len(i.PieceIDs)-1) > math.MaxUint64-i.PieceIDs[0] {
		return errors.New("AddPieces assignment overflows uint64")
	}
	for j, id := range i.PieceIDs {
		if id != i.PieceIDs[0]+uint64(j) {
			return errors.New("AddPieces outcome does not preserve ordered assignments")
		}
	}
	return nil
}

func sameEffect(a, b *Inclusion) bool {
	return a.TxHash == b.TxHash && (a.BlockHash == "" || b.BlockHash == "" || a.BlockHash == b.BlockHash && a.BlockNumber == b.BlockNumber) &&
		a.DataSetID == b.DataSetID && a.ClientDataSetID == b.ClientDataSetID && slices.Equal(a.PieceIDs, b.PieceIDs)
}

func (w *Worker) publishBackend(ctx context.Context, c ioClaim, work backendWork, observation Observation) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if _, err := lockBackend(ctx, tx, work); err != nil {
			return err
		}
		q := storagesql.New(tx)
		creation := work.intent.Creation == nil
		parentApplies := true
		if !creation {
			var err error
			parentApplies, err = q.BatchTargetApplies(ctx, c.id)
			if err != nil {
				return err
			}
			observation.Orphaned = observation.Orphaned || !parentApplies
		}
		if observation.Orphaned {
			if err := q.ClearBackendEffect(ctx, c.id); err != nil {
				return err
			}
			if !creation {
				if err := q.ClearBatchAssignment(ctx, c.id); err != nil {
					return err
				}
				// The provider status may retain an earlier assignment after
				// re-inclusion. Stop polling that status; replan a fresh Add.
				return abandonBackend(ctx, tx, c, work, parentApplies, false)
			}
			if err := q.ClearCreationAssignment(ctx, c.id); err != nil {
				return err
			}
			if observation.Failed || work.current.Finalized || work.abandoned || !work.checkedAt.Before(work.planUntil) {
				return abandonBackend(ctx, tx, c, work, true, !observation.Failed)
			}
			return finishIO(ctx, tx, c, 0)
		}
		if observation.Failed {
			return abandonBackend(ctx, tx, c, work, true, false)
		}
		i := observation.Inclusion
		if !creation && work.current == nil {
			first, last := i.PieceIDs[0], i.PieceIDs[len(i.PieceIDs)-1]
			// A deep reorg can reuse a numeric dataset ID under another
			// provider's slot. Serialize publication by that exact chain key.
			if err := q.LockAssignmentDataset(ctx, i.DataSetID); err != nil {
				return err
			}
			overlaps, err := q.OverlappingAssignment(ctx, storagesql.OverlappingAssignmentParams{
				DatasetID: i.DataSetID, ID: c.id, FirstID: first, LastID: last,
			})
			if err != nil {
				return err
			}
			if overlaps {
				// Neither observation proves the other batch is orphaned.
				// Keep polling the saved status without claiming membership.
				return finishIO(ctx, tx, c, retryDelay)
			}
		}
		var blockNumber *uint64
		if i.BlockHash != "" {
			blockNumber = &i.BlockNumber
		}
		if err := q.SetBackendEffect(ctx, storagesql.SetBackendEffectParams{
			ID: c.id, TxHash: i.TxHash, BlockHash: i.BlockHash, BlockNumber: blockNumber,
		}); err != nil {
			return err
		}
		if creation {
			if err := q.SetCreationAssignment(ctx, storagesql.SetCreationAssignmentParams{
				ID: c.id, DatasetID: i.DataSetID, ReadyForAdditions: i.Finalized,
			}); err != nil {
				return err
			}
		} else if work.current == nil {
			if len(i.PieceIDs) != len(work.keys) {
				return errors.New("backend outcome did not map every frozen entry")
			}
			if err := q.SetBatchAssignment(ctx, storagesql.SetBatchAssignmentParams{
				ID: c.id, AssignmentFirst: i.PieceIDs[0], AssignmentCount: int32(len(i.PieceIDs)),
			}); err != nil {
				return err
			}
			if err := wakeBatch(ctx, tx, c.id); err != nil {
				return err
			}
		}
		return finishIO(ctx, tx, c, checkInclusion)
	})
}

// Release only the planning reservation. An escaped operation is immutable;
// a known status resource can still prove a late result on those exact entries.
func abandonBackend(ctx context.Context, tx pgx.Tx, c ioClaim, work backendWork, cooldown, track bool) error {
	track = track && work.statusHash != ""
	retryMS, lateMS := backendCooldown.Milliseconds(), backendLateBudget.Milliseconds()
	q := storagesql.New(tx)
	if err := q.AbandonBackend(ctx, storagesql.AbandonBackendParams{
		ID: c.id, Cooldown: cooldown, Track: track, RetryMs: retryMS, LateMs: lateMS,
	}); err != nil {
		return err
	}
	if work.intent.Creation == nil {
		if err := q.CloseDatasetSlot(ctx, storagesql.CloseDatasetSlotParams{ID: c.id, Cooldown: cooldown, RetryMs: retryMS}); err != nil {
		}
	} else if err := wakeBatch(ctx, tx, c.id); err != nil {
		return err
	}
	delay := time.Duration(-1)
	if track {
		delay = 0
	}
	return finishIO(ctx, tx, c, delay)
}

func wakeBatch(ctx context.Context, tx pgx.Tx, id string) error {
	return storagesql.New(tx).WakeBatchPieces(ctx, id)
}
