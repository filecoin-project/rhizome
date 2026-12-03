package storage

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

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
	next := planRetry
	if demand.Needed {
		eligible := w.bindings.eligible
		coverage, err := q.CountCoverage(ctx, storagesql.CountCoverageParams{
			PieceCid: cid, RequiredProfile: profile, EligibleProviders: eligible.providers, EligiblePayees: eligible.payees,
			MinRetention: timestamp(now.Add(readyMargin)),
		})
		if err != nil {
			return err
		}
		if coverage.Established >= protectionTarget {
			next = 5 * planRetry
		} else if err := w.planDeficit(ctx, q, cid, profile, now, protectionTarget-coverage.Covered-coverage.Staged); err != nil {
			return err
		}
	}
	// Demand can return after a branch change; an idle key must remain discoverable.
	return q.SetPlanAfter(ctx, storagesql.SetPlanAfterParams{
		PieceCid: cid, RequiredProfile: profile, PlanAfter: timestamp(now.Add(next)),
	})
}

func (w *Worker) planDeficit(ctx context.Context, q *storagesql.Queries, cid []byte, profile string, now time.Time, missing int64) error {
	routes := w.bindings.routes
	var added int64
	if missing > 0 {
		piece, err := piececid.ParseBinary(cid)
		if err != nil {
			return err
		}
		eligible := w.bindings.eligible
		added, err = q.PlanPulls(ctx, storagesql.PlanPullsParams{
			PieceCid: cid, RequiredProfile: profile, PieceText: piece.String(),
			ProviderIds: routes.providers, RouteBases: routes.bases,
			EligibleProviders: eligible.providers, EligiblePayees: eligible.payees,
			MinRetention: timestamp(now.Add(readyMargin)), RecentFailure: timestamp(now.Add(-5 * planRetry)),
			PlanUntil: timestamp(now.Add(pullPlanBudget)), Missing: int32(missing),
		})
		if err != nil {
			return err
		}
	}
	// A refresh freezes one absolute deadline. An expired guarantee is worth
	// rechecking only if the usable placements, staging and pulls cannot cover demand.
	return q.PlanRefreshes(ctx, storagesql.PlanRefreshesParams{
		PieceCid: cid, CheckedAt: timestamp(now), RefreshBy: timestamp(now.Add(refreshMargin)),
		RetainUntil: timestamp(now.Add(refreshFor)), RefreshLimit: batchLimit,
		RecoverExpired: added < missing, ProviderIds: routes.providers,
	})
}
