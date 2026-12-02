package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

func (w *Worker) advancePull(ctx context.Context, c ioClaim) error {
	pull, err := w.store.q.ReadPull(ctx, c.id)
	if err != nil {
		return err
	}
	var req PullRequest
	if err := json.Unmarshal(pull.Intent, &req); err != nil {
		return err
	}
	provider := w.providers[req.DestinationProviderID]
	sourceProvider := w.providers[req.SourceProviderID]
	destinationCurrent := provider.Operations != nil && provider.Scope == req.DestinationScope &&
		req.DestinationAccessMode == PublicSource && req.DestinationAccessScope == ""
	sourceCurrent := sourceProvider.Scope == req.SourceScope &&
		req.SourceAccessMode == PublicSource && req.SourceAccessScope == ""
	routeCurrent := sourceProvider.RetrievalURL != "" && sourceProvider.RetrievalURL+"/"+req.PieceCID == req.SourceURL
	cid, profile, placement := pull.PieceCid, pull.RequiredProfile, pull.PlacementID
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, [][]byte{cid}, profile); err != nil {
			return err
		}
		q := storagesql.New(tx)
		lockedDatasets, err := q.LockPullDatasets(ctx, c.id)
		if err != nil {
			return err
		}
		if err := q.LockPullStagedSource(ctx, c.id); err != nil {
			return err
		}
		// A destination enabled since the locking statement cannot authorize first issue.
		state, err := q.PullIssueState(ctx, storagesql.PullIssueStateParams{
			ID: c.id, SourceUrl: req.SourceURL, SourceProvider: req.SourceProviderID, SourceScope: req.SourceScope,
			DestinationProvider: req.DestinationProviderID, DestinationScope: req.DestinationScope,
			RouteCurrent: routeCurrent, ReadyMarginMs: readyMargin.Milliseconds(), LockedDatasetIds: lockedDatasets,
		})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			if !destinationCurrent {
				return errors.New("pull's original destination staging access is not configured")
			}
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.CanIssue || !destinationCurrent || !sourceCurrent || !w.isEligible(req.DestinationProviderID) {
			if err := finishTransfer(ctx, tx, c.id, placement, cid, profile, "", time.Time{}, false); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		issued, err := q.MarkPullIssued(ctx, c.id)
		if err != nil {
			return err
		}
		issuedAt = issued.Time
		return fenceIO(ctx, tx, c)
	}); err != nil || issuedAt.IsZero() {
		return err
	}
	result, err := provider.Operations.Pull(ctx, req)
	if err != nil {
		return err
	}
	if !result.DefinitiveFailure && result.StagingReference == "" {
		if result.PieceCID != "" || result.RetrievalURL != "" || !result.RetainedUntil.IsZero() {
			return errors.New("pull result omitted the exact staging reference")
		}
		return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, retryDelay) })
	}
	if !result.DefinitiveFailure && (result.PieceCID != req.PieceCID || !validURL(result.RetrievalURL) || !result.RetainedUntil.After(issuedAt)) {
		return errors.New("pull returned invalid or uncorrelated staging evidence")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, [][]byte{cid}, profile); err != nil {
			return err
		}
		var source string
		var deadline time.Time
		if !result.DefinitiveFailure {
			// A recovered response is the exact result of the original request,
			// not proof that the source was re-observed at recovery time.
			q := storagesql.New(tx)
			evidence := StagedSource{
				ProviderID: req.DestinationProviderID, ProviderScope: req.DestinationScope, Reference: result.StagingReference,
				AccessMode: req.DestinationAccessMode, AccessScope: req.DestinationAccessScope,
				RetrievalURL: result.RetrievalURL, ObservedAt: issuedAt, RetainedUntil: result.RetainedUntil,
			}
			if err := saveSource(ctx, q, cid, evidence); err != nil {
				return err
			}
			pulled, err := q.PulledSource(ctx, storagesql.PulledSourceParams{
				PieceCid: cid, RequiredProfile: profile, ProviderID: evidence.ProviderID, ProviderScope: evidence.ProviderScope,
				Reference: evidence.Reference, AccessMode: evidence.AccessMode, AccessScope: evidence.AccessScope,
			})
			if err != nil {
				return err
			}
			source = pulled.SourceID
			now, retained := pulled.CheckedAt.Time, pulled.RetainedUntil.Time
			if pulled.Available && retained.After(now.Add(readyMargin)) {
				deadline = commitDeadline(now, retained, int(pulled.Established))
			}
		}
		if err := finishTransfer(ctx, tx, c.id, placement, cid, profile, source, deadline, result.DefinitiveFailure); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}

func finishTransfer(ctx context.Context, tx pgx.Tx, id, placement string, cid []byte, profile, source string, deadline time.Time, failed bool) error {
	q := storagesql.New(tx)
	if err := q.FinishPull(ctx, storagesql.FinishPullParams{ID: id, Failed: failed, SourceID: source}); err != nil {
		return err
	}
	if !deadline.IsZero() {
		rows, err := q.SetPlacementReady(ctx, storagesql.SetPlacementReadyParams{
			ID: placement, SourceID: source, CommitBy: timestamp(deadline),
		})
		if err != nil {
			return err
		}
		if rows != 0 {
			return wakeProtection(ctx, tx, cid, profile)
		}
	}
	state := "canceled"
	if failed {
		state = "failed"
	}
	if err := q.CloseWaitingPlacement(ctx, storagesql.CloseWaitingPlacementParams{ID: placement, State: state}); err != nil {
		return err
	}
	return wakeProtection(ctx, tx, cid, profile)
}

func (w *Worker) advanceRefresh(ctx context.Context, c ioClaim) error {
	refresh, err := w.store.q.ReadRefresh(ctx, c.id)
	if err != nil {
		return err
	}
	cid, source := refresh.PieceCid, refresh.SourceID
	req := RefreshRequest{
		ID: c.id, ProviderID: refresh.ProviderID, StagingReference: refresh.Reference,
		RetainUntil: refresh.RetainUntil.Time,
	}
	piece, err := piececid.ParseBinary(cid)
	if err != nil {
		return err
	}
	req.PieceCID = piece.String()
	provider := w.providers[req.ProviderID]
	bindingCurrent := provider.Operations != nil && provider.Scope == refresh.ProviderScope
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		profiles, err := q.LockSourceProtection(ctx, cid)
		if err != nil {
			return err
		}
		if err := q.LockRefreshSource(ctx, c.id); err != nil {
			return err
		}
		state, err := q.RefreshIssueState(ctx, storagesql.RefreshIssueStateParams{
			ID: c.id, RequiredProfiles: profiles, ProtectionTarget: protectionTarget,
		})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			if !bindingCurrent || !state.ProviderScope.Valid || state.ProviderScope.String != provider.Scope {
				return errors.New("refresh's original provider scope is not configured")
			}
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.Needed || !bindingCurrent {
			if err := q.FinishRefresh(ctx, storagesql.FinishRefreshParams{ID: c.id}); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		issued, err := q.MarkRefreshIssued(ctx, storagesql.MarkRefreshIssuedParams{ID: c.id, ProviderScope: provider.Scope})
		if err != nil {
			return err
		}
		issuedAt = issued.Time
		return fenceIO(ctx, tx, c)
	}); err != nil || issuedAt.IsZero() {
		return err
	}
	result, err := provider.Operations.Refresh(ctx, req)
	if err != nil {
		return err
	}
	if !result.DefinitiveFailure && result.RetainedUntil.IsZero() {
		return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, retryDelay) })
	}
	if !result.DefinitiveFailure && result.RetainedUntil.Before(req.RetainUntil) {
		return fmt.Errorf("retention guarantee ends before the requested deadline %s", req.RetainUntil)
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		if result.DefinitiveFailure {
			// Order loss against concurrent observations by when the refresh
			// was first issued, not by when its response was recovered.
			if err := q.MarkSourceUnavailable(ctx, storagesql.MarkSourceUnavailableParams{ID: source, IssuedAt: timestamp(issuedAt)}); err != nil {
				return err
			}
		} else if err := q.ExtendSourceGuarantee(ctx, storagesql.ExtendSourceGuaranteeParams{
			ID: source, RetainedUntil: timestamp(result.RetainedUntil), IssuedAt: timestamp(issuedAt),
		}); err != nil {
			return err
		}
		if err := q.FinishRefresh(ctx, storagesql.FinishRefreshParams{ID: c.id, Failed: result.DefinitiveFailure}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}
