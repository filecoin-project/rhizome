package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Discover the marker without a source lock. Fanout locks only the planning
// keys it saw before consuming the marker. Newly created keys start due.
func (w *Worker) wakeOneSource(ctx context.Context) (bool, error) {
	var woke bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		source, err := q.NextSourceWake(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		profiles, err := q.LockSourceProtection(ctx, source.PieceCid)
		if err != nil {
			return err
		}
		if source.Staged {
			err = q.LockStagedSourceWake(ctx, source.ID)
		} else {
			err = q.LockCommittedSourceWake(ctx, source.ID)
		}
		if err != nil {
			return err
		}
		// A new key may have planned while waiting for the source lock,
		// before a concurrent publisher's change. Leave the marker due
		// rather than clearing a wake we cannot apply in lock order.
		allLocked, err := q.SourceWakeKeysLocked(ctx, storagesql.SourceWakeKeysLockedParams{
			PieceCid: source.PieceCid, RequiredProfiles: profiles,
		})
		if err != nil || !allLocked.Bool {
			return err
		}
		var changed int64
		if source.Staged {
			changed, err = q.ConsumeStagedSourceWake(ctx, source.ID)
		} else {
			changed, err = q.ConsumeCommittedSourceWake(ctx, source.ID)
		}
		if err != nil || changed == 0 {
			return err
		}
		woke = true
		return q.WakeSourceProtection(ctx, storagesql.WakeSourceProtectionParams{
			PieceCid: source.PieceCid, RequiredProfiles: profiles,
		})
	})
	return woke, err
}

func (w *Worker) planOne(ctx context.Context) (bool, error) {
	var planned bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		key, err := storagesql.New(tx).NextPlan(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		planned = true
		return w.planPiece(ctx, tx, key.PieceCid, key.RequiredProfile)
	})
	return planned, err
}

func (w *Worker) planPiece(ctx context.Context, tx pgx.Tx, cid []byte, profile string) error {
	q := storagesql.New(tx)
	demand, err := q.PieceDemand(ctx, storagesql.PieceDemandParams{
		PieceCid: cid, RequiredProfile: profile,
	})
	if err != nil {
		return err
	}
	now := demand.CheckedAt.Time
	// No demand cancels only pre-batch plans, not escaped effects, retained
	// bytes, or established placement relationships.
	if err := q.CancelInapplicablePlacements(ctx, storagesql.CancelInapplicablePlacementsParams{
		PieceCid: cid, RequiredProfile: profile, Needed: demand.Needed, CheckedAt: demand.CheckedAt,
		EligibleProviders: w.eligibleIDs(), EligibleScopes: w.eligibleScopes,
	}); err != nil {
		return err
	}
	if !demand.Needed {
		return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{PieceCid: cid, RequiredProfile: profile})
	}

	coverage, err := q.CountCoverage(ctx, storagesql.CountCoverageParams{
		PieceCid: cid, RequiredProfile: profile, EligibleProviders: w.eligibleIDs(), EligibleScopes: w.eligibleScopes,
	})
	if err != nil {
		return err
	}
	established := int(coverage.Established)
	if established >= protectionTarget {
		if err := q.CancelPiecePlacements(ctx, storagesql.CancelPiecePlacementsParams{PieceCid: cid, RequiredProfile: profile}); err != nil {
			return err
		}
		// Provider eligibility and observed progress can change independently of
		// admission. Revisit fully protected pieces less often than deficits.
		return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{
			PieceCid: cid, RequiredProfile: profile, PlanAfter: timestamp(now.Add(5 * planRetry)),
		})
	}
	// A loss can increase the urgency of an existing parked copy. Never
	// extend its original deadline as other copies establish.
	if err := q.TightenCommitDeadline(ctx, storagesql.TightenCommitDeadlineParams{
		PieceCid: cid, RequiredProfile: profile, Deadline: timestamp(now.Add(commitWindow(established))),
		RetentionMarginMs: (2 * readyMargin).Milliseconds(),
	}); err != nil {
		return err
	}
	needCandidates := min(protectionTarget-established-int(coverage.Planned), int(coverage.Candidates))
	var added int
	if needCandidates > 0 {
		piece, err := piececid.ParseBinary(cid)
		if err != nil {
			return err
		}
		added, err = w.planDeficit(ctx, tx, piece, profile, now, needCandidates, established)
		if err != nil {
			return err
		}
	}
	// A refresh freezes one absolute deadline. An expired guarantee is worth
	// rechecking only if the usable placements and plans cannot cover demand.
	if err := q.PlanRefreshes(ctx, storagesql.PlanRefreshesParams{
		PieceCid: cid, CheckedAt: demand.CheckedAt, RefreshBy: timestamp(now.Add(refreshMargin)),
		RetainUntil: timestamp(now.Add(refreshFor)), RefreshLimit: batchLimit,
		RecoverExpired: added < needCandidates,
		ProviderIds: w.providerIDs, ProviderScopes: w.providerScopes,
	}); err != nil {
		return err
	}
	return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{
		PieceCid: cid, RequiredProfile: profile, PlanAfter: timestamp(now.Add(planRetry)),
	})
}

func commitWindow(established int) time.Duration {
	switch established {
	case 0:
		return 0 // Commit the first placement without waiting for a fuller batch.
	case 1:
		return secondCopyWindow
	default:
		return thirdCopyWindow
	}
}

func commitDeadline(now, retained time.Time, established int) time.Time {
	deadline := now.Add(commitWindow(established))
	if cutoff := retained.Add(-2 * readyMargin); cutoff.Before(deadline) {
		return cutoff
	}
	return deadline
}

func (w *Worker) planDeficit(ctx context.Context, tx pgx.Tx, piece piececid.Piece, profile string, now time.Time, missing, established int) (int, error) {
	// Prefer a local parked copy, then a retained remote staged copy. An
	// exact committed relationship is also a source when staging expires.
	q := storagesql.New(tx)
	pieceText := piece.String()
	plans, err := q.PlanSources(ctx, storagesql.PlanSourcesParams{
		EligibleProviders: w.eligibleIDs(), EligibleScopes: w.eligibleScopes,
		PieceCid: piece.Bytes, RequiredProfile: profile, PieceText: pieceText,
		ProviderIds: w.providerIDs, ProviderScopes: w.providerScopes, RouteBases: w.routeBases,
		MinRetention: timestamp(now.Add(readyMargin)),
		RecentFailure: timestamp(now.Add(-5 * planRetry)), CheckedAt: timestamp(now),
		BackendCooldownMs: backendCooldown.Milliseconds(), Missing: int32(missing),
	})
	if err != nil {
		return 0, err
	}
	planUntil := timestamp(now.Add(prebatchBudget))
	for _, p := range plans {
		if p.RetainedUntil.Valid && p.Destination == p.ProviderID && p.DestinationScope == p.ProviderScope {
			if err := q.PlanReadyPlacement(ctx, storagesql.PlanReadyPlacementParams{
				PieceCid: piece.Bytes, RequiredProfile: profile, ProviderID: p.Destination, ProviderScope: p.DestinationScope,
				RegistryID: p.RegistryID, SourceID: p.SourceID,
				CommitBy: timestamp(commitDeadline(now, p.RetainedUntil.Time, established)), PlanUntil: planUntil,
			}); err != nil {
				return 0, err
			}
			continue
		}
		if err := planPull(ctx, tx, piece, pieceText, profile, p, planUntil); err != nil {
			return 0, err
		}
	}
	return len(plans), nil
}

func planPull(ctx context.Context, tx pgx.Tx, piece piececid.Piece, pieceText, profile string, source storagesql.PlanSourcesRow, planUntil pgtype.Timestamptz) error {
	q := storagesql.New(tx)
	placement, err := q.PlanWaitingPlacement(ctx, storagesql.PlanWaitingPlacementParams{
		PieceCid: piece.Bytes, RequiredProfile: profile, ProviderID: source.Destination, ProviderScope: source.DestinationScope,
		RegistryID: source.RegistryID, PlanUntil: planUntil,
	})
	if err != nil {
		return err
	}
	id, err := newID(ctx, tx)
	if err != nil {
		return err
	}
	intent, err := json.Marshal(PullRequest{ID: id, SourceProviderID: source.ProviderID, SourceURL: source.RetrievalUrl,
		SourceScope: source.ProviderScope, SourceAccessMode: source.AccessMode, SourceAccessScope: source.AccessScope,
		DestinationProviderID: source.Destination, DestinationScope: source.DestinationScope, DestinationAccessMode: PublicSource,
		PieceCID: pieceText, ByteLimit: uint64(piece.RawSize())})
	if err != nil {
		return err
	}
	var staged, committed string
	if source.RetainedUntil.Valid {
		staged = source.SourceID
	} else {
		committed = source.SourceID
	}
	if err := q.PlanPull(ctx, storagesql.PlanPullParams{
		ID: id, PlacementID: placement, SourceID: staged, SourcePlacementID: committed, Intent: intent,
	}); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "pull")
}
