package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/jackc/pgx/v5"
)

func (w *Worker) advancePull(ctx context.Context, c ioClaim) error {
	eligible := w.eligibleIDs()
	var cid, encoded []byte
	var placement string
	if err := w.store.pool.QueryRow(ctx, `SELECT p.piece_cid, p.id::text, t.intent
		FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
		WHERE t.id = $1::text::uuid`, c.id).Scan(&cid, &placement, &encoded); err != nil {
		return err
	}
	var req PullRequest
	if err := json.Unmarshal(encoded, &req); err != nil {
		return err
	}
	provider, err := w.provider(req.DestinationProviderID)
	if err != nil {
		return err
	}
	if provider.Scope != req.DestinationScope {
		return errors.New("pull's original destination scope is not configured")
	}
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		var prior *time.Time
		var canIssue bool
		if err := tx.QueryRow(ctx, `SELECT t.issued_at, p.state = 'waiting' AND
			p.provider_id = ANY($2::text[]) AND (CASE WHEN t.source_id IS NOT NULL THEN
			s.unavailable_at IS NULL AND s.retained_until > clock_timestamp() AND s.retrieval_url = $3
			ELSE committed.state = 'committed' AND committed.retrieval_url = $3 END) AND
			EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = p.piece_cid AND i.protect)
			FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
			LEFT JOIN storage_staged_sources s ON s.id = t.source_id
			LEFT JOIN storage_placements committed ON committed.id = t.source_placement_id
			WHERE t.id = $1::text::uuid`, c.id, eligible, req.SourceURL).
			Scan(&prior, &canIssue); err != nil {
			return err
		}
		if prior != nil {
			issuedAt = *prior
			return fenceIO(ctx, tx, c)
		}
		if !canIssue {
			if err := finishTransfer(ctx, tx, c.id, placement, cid, "", time.Time{}, nil); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		if err := tx.QueryRow(ctx, `UPDATE storage_transfers SET issued_at = clock_timestamp() WHERE id = $1::text::uuid
			RETURNING issued_at`, c.id).Scan(&issuedAt); err != nil {
			return err
		}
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
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		var source string
		var deadline time.Time
		if !result.DefinitiveFailure {
			var established int
			var now time.Time
			if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), count(DISTINCT provider_id)
				FROM storage_placements WHERE piece_cid = $1 AND state = 'committed' AND provider_id = ANY($2::text[])`,
				cid, eligible).Scan(&now, &established); err != nil {
				return err
			}
			deadline = commitDeadline(now, result.RetainedUntil, established)
			observed := now
			if !result.RetainedUntil.After(now) {
				// An old recovered success is still an exact source reference,
				// never evidence that its retention is current.
				observed = issuedAt
			}
			var err error
			source, err = saveSource(ctx, tx, cid, req.DestinationProviderID, result.StagingReference, result.RetrievalURL, observed, result.RetainedUntil)
			if err != nil {
				return err
			}
		}
		if err := finishTransfer(ctx, tx, c.id, placement, cid, source, deadline, &result); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}

func finishTransfer(ctx context.Context, tx pgx.Tx, id, placement string, cid []byte, source string, deadline time.Time, result *PullResult) error {
	var evidence []byte
	failed := result != nil && result.DefinitiveFailure
	if result != nil {
		var err error
		evidence, err = json.Marshal(result)
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE storage_transfers SET finished_at = clock_timestamp(), failed = $2,
		result_source_id = NULLIF($3, '')::uuid, result = $4::jsonb WHERE id = $1::text::uuid`, id, failed, source, evidence); err != nil {
		return err
	}
	if source == "" {
		state := "canceled"
		if failed {
			state = "failed"
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_placements SET state = $2 WHERE id = $1::text::uuid AND state = 'waiting'`, placement, state); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE storage_placements SET state = 'ready', source_id = $2::text::uuid, commit_by = $3
		WHERE id = $1::text::uuid AND state = 'waiting'`, placement, source, deadline); err != nil {
		return err
	}
	return duePiece(ctx, tx, cid)
}

func (w *Worker) advanceRefresh(ctx context.Context, c ioClaim) error {
	eligible := w.eligibleIDs()
	var cid []byte
	var source string
	req := RefreshRequest{ID: c.id}
	if err := w.store.pool.QueryRow(ctx, `SELECT s.piece_cid, s.id::text, s.provider_id, s.reference, r.retain_until
		FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = $1::text::uuid`, c.id).
		Scan(&cid, &source, &req.ProviderID, &req.StagingReference, &req.RetainUntil); err != nil {
		return err
	}
	piece, err := piececid.ParseBinary(cid)
	if err != nil {
		return err
	}
	req.PieceCID = piece.String()
	provider, err := w.provider(req.ProviderID)
	if err != nil {
		return err
	}
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		var prior *time.Time
		var scope *string
		var needed bool
		if err := tx.QueryRow(ctx, `SELECT r.issued_at, r.provider_scope, s.unavailable_at IS NULL AND s.retained_until < r.retain_until AND
			EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = s.piece_cid AND i.protect) AND
			(SELECT count(DISTINCT p.provider_id) FROM storage_placements p WHERE p.piece_cid = s.piece_cid
			 AND p.state = 'committed' AND p.provider_id = ANY($2::text[])) < $3
			FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = $1::text::uuid`,
			c.id, eligible, protectionTarget).Scan(&prior, &scope, &needed); err != nil {
			return err
		}
		if prior != nil {
			if scope == nil || *scope != provider.Scope {
				return errors.New("refresh's original provider scope is not configured")
			}
			issuedAt = *prior
			return fenceIO(ctx, tx, c)
		}
		if !needed {
			if _, err := tx.Exec(ctx, `UPDATE storage_refreshes SET finished_at = clock_timestamp() WHERE id = $1::text::uuid`, c.id); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		if err := tx.QueryRow(ctx, `UPDATE storage_refreshes SET issued_at = clock_timestamp(), provider_scope = $2
			WHERE id = $1::text::uuid RETURNING issued_at`, c.id, provider.Scope).Scan(&issuedAt); err != nil {
			return err
		}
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
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		if result.DefinitiveFailure {
			if _, err := tx.Exec(ctx, `UPDATE storage_staged_sources SET unavailable_at = clock_timestamp()
				WHERE id = $1::text::uuid AND observed_at <= $2`, source, issuedAt); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `UPDATE storage_staged_sources SET retained_until = GREATEST(retained_until, $2),
			observed_at = GREATEST(observed_at, $3) WHERE id = $1::text::uuid AND unavailable_at IS NULL`, source, result.RetainedUntil, issuedAt); err != nil {
			return err
		}
		var effective *time.Time
		if !result.DefinitiveFailure {
			effective = &result.RetainedUntil
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_refreshes SET finished_at = clock_timestamp(), failed = $2, effective_deadline = $3
			WHERE id = $1::text::uuid`, c.id, result.DefinitiveFailure, effective); err != nil {
			return err
		}
		if err := duePiece(ctx, tx, cid); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}
