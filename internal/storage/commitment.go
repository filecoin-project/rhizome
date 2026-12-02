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

// ErrDatasetCreationLost means positive evidence that the registered
// creation anchor was replaced. Unknown readiness must not use this error.
var ErrDatasetCreationLost = errors.New("registered backend dataset creation is no longer canonical")

type backendWork struct {
	intent               Intent
	dataset, profile     string
	statusHash           string
	keys                 [][]byte
	prepared             []byte
	current              *Inclusion
	issued, abandoned    bool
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
	work.issued, work.abandoned, work.targetApplies = row.Issued, row.Abandoned, row.TargetApplies
	work.profile = row.RequiredProfile
	work.checkedAt, work.planUntil, work.trackUntil = row.CheckedAt.Time, row.PlanUntil.Time, row.TrackUntil.Time
	if err := json.Unmarshal(row.Intent, &work.intent); err != nil {
		return work, err
	}
	creation := work.intent.Creation
	if work.intent.ID != id || work.intent.ProviderID != row.ProviderID || work.intent.ProviderScope != row.ProviderScope ||
		work.intent.Nonce != row.Nonce || creation == nil || !creation.Success || !creation.Finalized ||
		creation.DataSetID != row.DatasetID || creation.ClientDataSetID != row.ClientDatasetID ||
		creation.TxHash != row.CreationTxHash || creation.BlockHash != row.CreationBlockHash || creation.BlockNumber != row.CreationBlockNumber {
		return work, errors.New("backend operation disagrees with its registered target")
	}
	work.keys, err = s.q.BatchPieceCIDs(ctx, id)
	if err != nil {
		return work, err
	}
	if row.EffectTxHash != "" {
		count := int(row.AssignmentCount)
		if count != len(work.keys) || count != len(work.intent.PieceCIDs) || count == 0 {
			return work, errors.New("backend assignment disagrees with its frozen batch")
		}
		effect := Inclusion{TxHash: row.EffectTxHash, BlockHash: row.EffectBlockHash, BlockNumber: row.EffectBlockNumber,
			DataSetID: row.DatasetID, ClientDataSetID: row.ClientDatasetID, Success: true, PieceIDs: make([]uint64, count)}
		for j := range effect.PieceIDs {
			effect.PieceIDs[j] = row.AssignmentFirst + uint64(j)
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
	if previous == nil {
		if work.abandoned {
			if work.trackUntil.IsZero() || !work.checkedAt.Before(work.trackUntil) {
				return w.finishBackend(ctx, c, -1)
			}
		} else if work.issued && !work.checkedAt.Before(work.planUntil) {
			return w.releaseBackend(ctx, c, work, true, true)
		}
	}
	if work.issued && work.statusHash == "" {
		// The authorization may have escaped, but there is no status resource
		// we can attribute to it. Do not retry the POST or discover a hash.
		return w.finishBackend(ctx, c, work.planUntil.Sub(work.checkedAt))
	}
	provider := w.providers[work.intent.ProviderID]
	if provider.Operations == nil || provider.Scope != work.intent.ProviderScope {
		if !work.issued {
			return w.releaseBackend(ctx, c, work, false, false)
		}
		return errors.New("backend operation's original provider scope is not configured")
	}
	ops := provider.Operations
	if len(work.prepared) == 0 {
		return w.prepareBackend(ctx, c, work, ops)
	}
	if !work.issued {
		return w.submitBackend(ctx, c, work, ops)
	}

	observed, observeErr := ops.Observe(ctx, work.prepared, work.statusHash, work.intent.Creation, previous)
	if errors.Is(observeErr, ErrDatasetCreationLost) {
		return w.backendRequestError(ctx, c, work, observeErr)
	}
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
		if previous.BlockHash != current.BlockHash {
			return w.publishBackend(ctx, c, work, observed)
		}
	}
	if observed.Failed {
		return w.publishBackend(ctx, c, work, observed)
	}
	if previous != nil {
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

func (w *Worker) releaseBackend(ctx context.Context, c ioClaim, work backendWork, cooldown, track bool) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, work.keys, work.profile); err != nil {
			return err
		}
		return abandonBackend(ctx, tx, c, work, cooldown, track)
	})
}

func (w *Worker) issueContext(ctx context.Context, tx pgx.Tx, c ioClaim, work backendWork) (bool, error) {
	// Match the planning-key -> exact destination order used by freezing.
	if err := lockProtection(ctx, tx, work.keys, work.profile); err != nil {
		return false, err
	}
	q := storagesql.New(tx)
	target, err := q.LockBatchTarget(ctx, c.id)
	if err != nil {
		return false, err
	}
	if err := q.LockBatchSources(ctx, c.id); err != nil {
		return false, err
	}
	state, err := q.BackendIssueState(ctx, c.id)
	if err != nil {
		return false, err
	}
	if state.Closed {
		return false, errLostClaim
	}
	if !target.AcceptsAdditions || !w.isEligible(work.intent.ProviderID) {
		return false, abandonBackend(ctx, tx, c, work, false, false)
	}
	if state.Expired {
		return false, abandonBackend(ctx, tx, c, work, true, false)
	}
	allReady, err := q.BatchSourcesStillReady(ctx, storagesql.BatchSourcesStillReadyParams{
		BatchID: c.id, ProtectionTarget: protectionTarget,
	})
	if err != nil {
		return false, err
	}
	if !allReady {
		return false, abandonBackend(ctx, tx, c, work, false, false)
	}
	return true, nil
}

func (w *Worker) backendRequestError(ctx context.Context, c ioClaim, work backendWork, err error) error {
	if !errors.Is(err, ErrDatasetCreationLost) {
		return err
	}
	// The evidence identifies the immutable registered creation. Even a worker
	// whose I/O lease expired can report that positive loss.
	if err := w.store.MarkDatasetLost(ctx, work.dataset); err != nil {
		return err
	}
	return w.publishBackend(ctx, c, work, Observation{Orphaned: true})
}

func (w *Worker) prepareBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	var canPrepare bool
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canPrepare, err = w.issueContext(ctx, tx, c, work)
		if err != nil || !canPrepare {
			return err
		}
		return fenceIO(ctx, tx, c)
	}); err != nil || !canPrepare {
		return err
	}
	request, err := ops.Prepare(ctx, work.intent)
	if err != nil {
		return w.backendRequestError(ctx, c, work, err)
	}
	if len(request) == 0 {
		return errors.New("provider preparation returned no exact request")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := storagesql.New(tx).SetBackendPrepared(ctx, storagesql.SetBackendPreparedParams{ID: c.id, Prepared: request}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, 0)
	})
}

func (w *Worker) submitBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	var canSubmit bool
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canSubmit, err = w.issueContext(ctx, tx, c, work)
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
	hash, err := ops.Submit(ctx, work.prepared, work.intent.Creation)
	if err != nil {
		return w.backendRequestError(ctx, c, work, err)
	}
	if !validHash(hash) {
		return errors.New("backend submission returned no valid status hash")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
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
		if err := lockProtection(ctx, tx, work.keys, work.profile); err != nil {
			return err
		}
		q := storagesql.New(tx)
		target, err := q.LockBatchTarget(ctx, c.id)
		if err != nil {
			return err
		}
		observation.Orphaned = observation.Orphaned || !target.Applies
		if observation.Orphaned {
			if work.current != nil {
				if err := q.ClearBackendEffect(ctx, c.id); err != nil {
					return err
				}
				if err := q.WakeBatchSourceConsumers(ctx, c.id); err != nil {
					return err
				}
			}
			// A status can retain earlier assignments after re-inclusion.
			// Stop polling it and replan a fresh Add.
			return abandonBackend(ctx, tx, c, work, target.Applies, false)
		}
		if observation.Failed {
			return abandonBackend(ctx, tx, c, work, true, false)
		}
		i := observation.Inclusion
		if work.current == nil {
			if len(i.PieceIDs) != len(work.keys) {
				return errors.New("backend outcome did not map every frozen entry")
			}
			first, last := i.PieceIDs[0], i.PieceIDs[len(i.PieceIDs)-1]
			// Serialize assignments at the exact on-chain dataset ID; a
			// replacement incarnation could reuse that numeric identity.
			// (The other incarnation's registered anchor is distinct.)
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
			AssignmentFirst: i.PieceIDs[0], AssignmentCount: int32(len(i.PieceIDs)),
		}); err != nil {
			return err
		}
		if work.current == nil {
			if err := q.WakeBatchSourceConsumers(ctx, c.id); err != nil {
				return err
			}
			if err := q.WakeBatchPieces(ctx, c.id); err != nil {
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
	shouldTrack, err := q.AbandonBackend(ctx, storagesql.AbandonBackendParams{
		ID: c.id, Cooldown: cooldown, Track: track, RetryMs: retryMS, LateMs: lateMS,
	})
	if err != nil {
		return err
	}
	if err := q.WakeBatchPieces(ctx, c.id); err != nil {
		return err
	}
	delay := time.Duration(-1)
	if shouldTrack {
		delay = 0
	}
	return finishIO(ctx, tx, c, delay)
}
