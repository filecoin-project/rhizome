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

func (w *Worker) planOne(ctx context.Context) (bool, error) {
	eligible := w.eligibleIDs()
	var planned bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		cid, err := storagesql.New(tx).NextPlan(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		planned = true
		return w.planPiece(ctx, tx, cid, eligible)
	})
	return planned, err
}

func (w *Worker) planPiece(ctx context.Context, tx pgx.Tx, cid []byte, eligible []string) error {
	q := storagesql.New(tx)
	demand, err := q.PieceDemand(ctx, cid)
	if err != nil {
		return err
	}
	now := demand.CheckedAt.Time
	// No demand cancels only pre-batch plans, not escaped effects, retained
	// bytes, or established placement relationships.
	if err := q.CancelInapplicablePlacements(ctx, storagesql.CancelInapplicablePlacementsParams{
		PieceCid: cid, Needed: demand.Needed, CheckedAt: demand.CheckedAt, EligibleProviders: eligible,
	}); err != nil {
		return err
	}
	if !demand.Needed {
		return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{PieceCid: cid, PlanAfter: pgtype.Timestamptz{}})
	}

	coverage, err := q.CountCoverage(ctx, storagesql.CountCoverageParams{PieceCid: cid, EligibleProviders: eligible})
	if err != nil {
		return err
	}
	established := int(coverage.Established)
	if established >= protectionTarget {
		if err := q.CancelPiecePlacements(ctx, cid); err != nil {
			return err
		}
		// Provider eligibility and observed progress can change independently of
		// admission. Revisit fully protected pieces less often than deficits.
		return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{PieceCid: cid, PlanAfter: timestamp(now.Add(5 * planRetry))})
	}
	// A loss can increase the urgency of an existing parked copy. Never
	// extend its original deadline as other copies establish.
	if err := q.TightenCommitDeadline(ctx, storagesql.TightenCommitDeadlineParams{
		PieceCid: cid, Deadline: timestamp(now.Add(commitWindow(established))), RetentionMarginMs: (2 * readyMargin).Milliseconds(),
	}); err != nil {
		return err
	}
	planned := int(coverage.Planned)
	if missing := protectionTarget - established - planned; missing > 0 {
		piece, err := piececid.ParseBinary(cid)
		if err != nil {
			return err
		}
		added, err := w.planDeficit(ctx, tx, piece, now, missing, established, eligible)
		if err != nil {
			return err
		}
		planned += added
	}
	// A refresh freezes one absolute deadline. An expired guarantee is worth
	// rechecking only if the usable placements and plans cannot cover demand.
	if err := q.PlanRefreshes(ctx, storagesql.PlanRefreshesParams{
		PieceCid: cid, CheckedAt: demand.CheckedAt, RefreshBy: timestamp(now.Add(refreshMargin)),
		RetainUntil: timestamp(now.Add(refreshFor)), RefreshLimit: batchLimit,
		RecoverExpired: established+planned < min(protectionTarget, len(eligible)), ConfiguredProviders: w.providerIDs,
	}); err != nil {
		return err
	}
	return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{PieceCid: cid, PlanAfter: timestamp(now.Add(planRetry))})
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

func (w *Worker) planDeficit(ctx context.Context, tx pgx.Tx, piece piececid.Piece, now time.Time, missing, established int, eligible []string) (int, error) {
	// Prefer a local parked copy, then a retained remote staged copy. An
	// exact committed relationship is also a source when staging expires.
	q := storagesql.New(tx)
	pieceText := piece.String()
	plans, err := q.PlanSources(ctx, storagesql.PlanSourcesParams{
		EligibleProviders: eligible, PieceCid: piece.Bytes, PieceText: pieceText,
		RouteProviders: w.routeProviders, RouteBases: w.routeBases, MinRetention: timestamp(now.Add(readyMargin)),
		RecentFailure: timestamp(now.Add(-5 * planRetry)), CheckedAt: timestamp(now),
		BackendCooldownMs: backendCooldown.Milliseconds(), Missing: int32(missing),
	})
	if err != nil {
		return 0, err
	}
	planUntil := timestamp(now.Add(prebatchBudget))
	for _, p := range plans {
		if p.Destination == p.ProviderID {
			if err := q.PlanReadyPlacement(ctx, storagesql.PlanReadyPlacementParams{
				PieceCid: piece.Bytes, ProviderID: p.Destination, SourceID: p.SourceID,
				CommitBy: timestamp(commitDeadline(now, p.RetainedUntil.Time, established)), PlanUntil: planUntil,
			}); err != nil {
				return 0, err
			}
			continue
		}
		if err := planPull(ctx, tx, piece, pieceText, w.providers[p.Destination].Scope, p, planUntil); err != nil {
			return 0, err
		}
	}
	return len(plans), nil
}

func planPull(ctx context.Context, tx pgx.Tx, piece piececid.Piece, pieceText, scope string, source storagesql.PlanSourcesRow, planUntil pgtype.Timestamptz) error {
	q := storagesql.New(tx)
	placement, err := q.PlanWaitingPlacement(ctx, storagesql.PlanWaitingPlacementParams{
		PieceCid: piece.Bytes, ProviderID: source.Destination, PlanUntil: planUntil,
	})
	if err != nil {
		return err
	}
	id, err := newID(ctx, tx)
	if err != nil {
		return err
	}
	intent, err := json.Marshal(PullRequest{ID: id, SourceProviderID: source.ProviderID, SourceURL: source.RetrievalUrl,
		DestinationProviderID: source.Destination, DestinationScope: scope, PieceCID: pieceText, ByteLimit: uint64(piece.RawSize())})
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
