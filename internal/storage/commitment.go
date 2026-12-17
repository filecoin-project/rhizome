package storage

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

const (
	backendPlanBudget = 2 * time.Minute
	backendLateBudget = 15 * time.Minute
	maxPendingBatches = 4
)

// ErrDatasetCreationLost means positive evidence that the registered
// creation anchor was replaced. Unknown readiness must not use this error.
var ErrDatasetCreationLost = errors.New("registered backend dataset creation is no longer canonical")

type backendWork struct {
	intent                                    Intent
	dataset, profile, payee                   string
	statusHash                                string
	keys                                      [][]byte
	prepared                                  []byte
	issued, abandoned                         bool
	targetApplies, confirmed, statusDisagrees bool
	firstID                                   uint64
	checkedAt, planUntil                      time.Time
	trackUntil, auditAfter                    time.Time
}

func (s *Store) readBackendWork(ctx context.Context, id string) (backendWork, error) {
	var work backendWork
	row, err := s.q.ReadBackendWork(ctx, id)
	if err != nil {
		return work, err
	}
	work.dataset, work.statusHash, work.prepared = row.Dataset, row.StatusHash, row.Prepared
	work.issued, work.abandoned, work.targetApplies = row.Issued, row.Abandoned, row.TargetApplies
	work.profile, work.payee = row.RequiredProfile, row.Payee
	work.checkedAt, work.planUntil, work.trackUntil = row.CheckedAt.Time, row.PlanUntil.Time, row.TrackUntil.Time
	work.auditAfter = row.AuditAfter.Time
	work.confirmed, work.firstID, work.statusDisagrees = row.EffectTxHash != "", row.AssignmentFirst, row.StatusDisagrees
	work.intent = Intent{
		ID: id, ProviderID: row.ProviderID, Nonce: row.Nonce,
		Creation: &Inclusion{TxHash: row.CreationTxHash, BlockHash: row.CreationBlockHash,
			BlockNumber: row.CreationBlockNumber, DataSetID: row.DatasetID, ClientDataSetID: row.ClientDatasetID,
			Success: true, Finalized: true},
	}
	entries, err := s.q.BatchEntries(ctx, id)
	if err != nil {
		return work, err
	}
	assert.That(ctx, len(entries) > 0 && len(entries) <= batchLimit, "retained backend batch size is within its planning bounds",
		"batch_id", id, "entry_count", len(entries))
	if work.confirmed {
		assert.That(ctx, int(row.AssignmentCount) == len(entries), "backend assignment count matches frozen entries",
			"batch_id", id, "assignment_count", row.AssignmentCount, "entry_count", len(entries))
	}
	work.keys = make([][]byte, len(entries))
	for i, entry := range entries {
		assert.That(ctx, int(entry.EntryIndex) == i, "frozen backend batch entry indexes are contiguous from zero",
			"batch_id", id, "entry_index", entry.EntryIndex, "expected_index", i)
		work.keys[i] = entry.PieceCid
	}
	return work, nil
}

func (w *Worker) advanceBackend(ctx context.Context, c ioClaim) error {
	work, err := w.store.readBackendWork(ctx, c.id)
	if err != nil {
		return err
	}
	if !work.targetApplies && (work.confirmed || !work.abandoned || !work.trackUntil.IsZero()) {
		return w.publishBackend(ctx, c, work, Observation{}, true)
	}
	if work.confirmed && !work.auditAfter.IsZero() {
		return w.auditBackend(ctx, c, work)
	}
	if !work.confirmed && work.abandoned &&
		(work.trackUntil.IsZero() || !work.checkedAt.Before(work.trackUntil)) {
		return w.finishBackend(ctx, c, -1)
	}
	if !work.confirmed && !work.abandoned && !work.checkedAt.Before(work.planUntil) {
		return w.releaseBackend(ctx, c, work, planExpired)
	}
	if work.issued && work.statusHash == "" {
		// The authorization may have escaped, but there is no status resource
		// we can attribute to it. Do not retry the POST or discover a hash.
		return w.finishBackend(ctx, c, work.planUntil.Sub(work.checkedAt))
	}
	provider := w.providers[work.intent.ProviderID]
	if provider.Operations == nil || provider.Payee != work.payee {
		if !work.issued {
			return w.releaseBackend(ctx, c, work, backendUnavailable)
		}
		return errors.New("backend operation's original provider and payee are not configured")
	}
	ops := provider.Operations
	if !work.issued {
		return w.submitBackend(ctx, c, work, ops)
	}

	observed, err := ops.Observe(ctx, work.prepared, work.statusHash)
	if err != nil {
		return err
	}
	if observed.TxHash != "" && (!validHash(observed.TxHash) || observed.Failed ||
		len(work.keys) == 0 || uint64(len(work.keys)-1) > math.MaxUint64-observed.FirstID) {
		return errors.New("invalid backend assignment")
	}
	if work.confirmed {
		disagrees := observed.Failed || observed.TxHash != "" && work.firstID != observed.FirstID
		if (observed.Failed || observed.TxHash != "") && disagrees != work.statusDisagrees {
			return w.store.begin(ctx, func(tx pgx.Tx) error {
				audit, err := storagesql.New(tx).SetBackendDisagreement(ctx, storagesql.SetBackendDisagreementParams{ID: c.id, Disagrees: disagrees})
				if err != nil {
					return err
				}
				if audit {
					return finishIO(ctx, tx, c, 0)
				}
				return finishIO(ctx, tx, c, watchStatus)
			})
		}
		return w.finishBackend(ctx, c, watchStatus)
	}
	if observed.TxHash != "" || observed.Failed {
		return w.publishBackend(ctx, c, work, observed, false)
	}
	until := work.planUntil
	if !work.trackUntil.IsZero() {
		until = work.trackUntil
	}
	return w.finishBackend(ctx, c, min(retryDelay, until.Sub(work.checkedAt)))
}

// ScheduleBatchAudit requests a fresh chain read for a reported assignment.
// It does not discover or adopt work that Curio never confirmed.
func (s *Store) ScheduleBatchAudit(ctx context.Context, batchID string) error {
	return s.q.RequestBackendAudit(ctx, batchID)
}

func (w *Worker) auditBackend(ctx context.Context, c ioClaim, work backendWork) error {
	creation := work.intent.Creation
	result, err := w.auditBatch(ctx, BatchAudit{
		DatasetID: creation.DataSetID, Nonce: work.intent.Nonce,
		FirstID: work.firstID, Count: len(work.keys),
		NotBefore: work.auditAfter, CreationBlock: creation.BlockNumber, CreationHash: creation.BlockHash,
	})
	if err != nil {
		return err
	}
	switch result {
	case AuditUnknown:
		return w.finishBackend(ctx, c, retryDelay)
	case AuditMatch:
		return w.store.begin(ctx, func(tx pgx.Tx) error {
			current, err := completeBackendAudit(ctx, storagesql.New(tx), c.id, work.auditAfter)
			if err != nil {
				return err
			}
			if !current {
				return finishIO(ctx, tx, c, 0)
			}
			return finishIO(ctx, tx, c, watchStatus)
		})
	case AuditDatasetLost:
		return w.publishDatasetLoss(ctx, c, work)
	default:
		assert.That(ctx, result == AuditMismatch, "successful backend batch audit returns a recognized result",
			"batch_id", c.id, "audit_result", result)
	}
	return w.publishBackend(ctx, c, work, Observation{}, true)
}

func completeBackendAudit(ctx context.Context, q *storagesql.Queries, id string, after time.Time) (bool, error) {
	n, err := q.CompleteBackendAudit(ctx, storagesql.CompleteBackendAuditParams{ID: id, AuditAfter: timestamp(after)})
	return n != 0, err
}

func (w *Worker) finishBackend(ctx context.Context, c ioClaim, delay time.Duration) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, delay) })
}

func (w *Worker) publishDatasetLoss(ctx context.Context, c ioClaim, work backendWork) error {
	return w.store.beginDatasetLoss(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		batches, err := lockLossBatches(ctx, q, work.dataset, c.id)
		if err != nil {
			return err
		}
		if work.confirmed {
			current, err := completeBackendAudit(ctx, q, c.id, work.auditAfter)
			if err != nil {
				return err
			}
			if !current {
				return finishIO(ctx, tx, c, 0)
			}
		}
		if err := retireBackendCoverage(ctx, q, c.id, &work); err != nil {
			return err
		}
		// Abandon the reporter separately so bulk cleanup cannot clear its
		// lease or pending wake before the final fence.
		if _, err := q.AbandonBackend(ctx, storagesql.AbandonBackendParams{ID: c.id}); err != nil {
			return err
		}
		if err := markDatasetLost(ctx, q, work.dataset, batches); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}

type backendRelease uint8

const (
	backendUnavailable backendRelease = iota
	planExpired
	addFailed
)

func (w *Worker) releaseBackend(ctx context.Context, c ioClaim, work backendWork, reason backendRelease) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, work.keys, work.profile); err != nil {
			return err
		}
		return abandonBackend(ctx, tx, c, work, reason)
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
	if !target.AcceptsAdditions || !w.providers[work.intent.ProviderID].ReplicaEligible {
		return false, abandonBackend(ctx, tx, c, work, backendUnavailable)
	}
	if state.Expired {
		return false, abandonBackend(ctx, tx, c, work, planExpired)
	}
	allReady, err := q.BatchCanIssue(ctx, c.id)
	if err != nil {
		return false, err
	}
	if !allReady {
		return false, abandonBackend(ctx, tx, c, work, backendUnavailable)
	}
	return true, nil
}

func (w *Worker) submitBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	work.intent.PieceCIDs = make([]string, len(work.keys))
	for j, key := range work.keys {
		piece, err := piececid.ParseBinary(key)
		if err != nil {
			return err
		}
		work.intent.PieceCIDs[j] = piece.String()
	}
	request, err := ops.Prepare(ctx, work.intent)
	if errors.Is(err, ErrDatasetCreationLost) {
		return w.publishDatasetLoss(ctx, c, work)
	}
	if err != nil {
		return err
	}
	assert.That(ctx, len(request) > 0, "successful backend preparation returns an exact request", "batch_id", c.id)
	var canSubmit bool
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canSubmit, err = w.issueContext(ctx, tx, c, work)
		if err != nil || !canSubmit {
			return err
		}
		if err := storagesql.New(tx).MarkBackendIssued(ctx, storagesql.MarkBackendIssuedParams{ID: c.id, Prepared: request}); err != nil {
			return err
		}
		return fenceIO(ctx, tx, c)
	}); err != nil || !canSubmit {
		return err
	}
	hash, err := ops.Submit(ctx, request)
	if err != nil {
		return err
	}
	assert.That(ctx, validHash(hash), "successful backend submission returns a valid status hash", "batch_id", c.id)
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := storagesql.New(tx).SaveBackendStatus(ctx, storagesql.SaveBackendStatusParams{ID: c.id, StatusHash: hash}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, retryDelay)
	})
}

func (w *Worker) publishBackend(ctx context.Context, c ioClaim, work backendWork, observed Observation, retire bool) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, work.keys, work.profile); err != nil {
			return err
		}
		q := storagesql.New(tx)
		target, err := q.LockBatchTarget(ctx, c.id)
		if err != nil {
			return err
		}
		if retire || !target.Applies {
			if target.Applies && work.confirmed {
				current, err := completeBackendAudit(ctx, q, c.id, work.auditAfter)
				if err != nil {
					return err
				}
				if !current {
					return finishIO(ctx, tx, c, 0)
				}
			}
			if work.confirmed {
				if err := retireBackendCoverage(ctx, q, c.id, &work); err != nil {
					return err
				}
			}
			// A status can retain earlier assignments after re-inclusion.
			// Stop polling it and replan a fresh Add.
			if !target.Applies {
				return abandonBackend(ctx, tx, c, work, backendUnavailable)
			}
			return abandonBackend(ctx, tx, c, work, addFailed)
		}
		if observed.TxHash == "" {
			return abandonBackend(ctx, tx, c, work, addFailed)
		}
		// The target row serializes assignments for this exact registration,
		// including late completions after it stops accepting additions.
		overlaps, err := q.OverlappingAssignment(ctx, storagesql.OverlappingAssignmentParams{
			DatasetID: work.dataset, ID: c.id,
			FirstID: observed.FirstID, AssignmentCount: int32(len(work.keys)),
		})
		if err != nil {
			return err
		}
		if overlaps {
			// A conflicting provider result does not invalidate either batch.
			return finishIO(ctx, tx, c, retryDelay)
		}
		if err := q.SetBackendEffect(ctx, storagesql.SetBackendEffectParams{
			ID: c.id, TxHash: observed.TxHash,
			AssignmentFirst: observed.FirstID, AssignmentCount: int32(len(work.keys)),
		}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, retryDelay)
	})
}

func retireBackendCoverage(ctx context.Context, q *storagesql.Queries, id string, work *backendWork) error {
	if work.confirmed {
		if err := q.ClearBackendEffect(ctx, id); err != nil {
			return err
		}
	}
	return q.WakeProtectionWork(ctx, storagesql.WakeProtectionWorkParams{
		PieceCids: work.keys, RequiredProfile: work.profile,
	})
}

// Release only the planning reservation. An escaped operation is immutable;
// a known status resource can still prove a late result on those exact entries.
func abandonBackend(ctx context.Context, tx pgx.Tx, c ioClaim, work backendWork, reason backendRelease) error {
	q := storagesql.New(tx)
	shouldTrack, err := q.AbandonBackend(ctx, storagesql.AbandonBackendParams{
		ID: c.id, Cooldown: reason != backendUnavailable,
		Track: reason == planExpired && work.statusHash != "", LateMs: backendLateBudget.Milliseconds(),
	})
	if err != nil {
		return err
	}
	delay := time.Duration(-1)
	if shouldTrack {
		delay = 0
	}
	return finishIO(ctx, tx, c, delay)
}
