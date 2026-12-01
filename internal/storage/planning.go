package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/jackc/pgx/v5"
)

func (w *Worker) planOne(ctx context.Context) (bool, error) {
	eligible := w.eligibleIDs()
	var planned bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var cid []byte
		err := tx.QueryRow(ctx, `SELECT piece_cid FROM storage_pieces WHERE plan_after <= statement_timestamp()
			ORDER BY plan_after, piece_cid LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&cid)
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
	var needed bool
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp(),
		EXISTS(SELECT 1 FROM storage_interests WHERE piece_cid = $1 AND protect)`, cid).Scan(&now, &needed); err != nil {
		return err
	}
	// Never cancel a frozen authorization or discard a possibly issued pull.
	// Canceled pull placements are not counted, but their effects still reconcile.
	if _, err := tx.Exec(ctx, `UPDATE storage_placements AS p SET state = 'canceled'
		WHERE p.piece_cid = $1 AND p.state IN ('waiting', 'ready') AND (
			NOT $2::boolean OR NOT (p.provider_id = ANY($3::text[])) OR
			EXISTS (SELECT 1 FROM storage_placements x WHERE x.piece_cid = p.piece_cid
				AND x.provider_id = p.provider_id AND x.state = 'committed') OR
			p.state = 'ready' AND NOT EXISTS (SELECT 1 FROM storage_staged_sources s WHERE s.id = p.source_id
				AND s.unavailable_at IS NULL AND s.retained_until > $4))`, cid, needed, eligible, now); err != nil {
		return err
	}
	if !needed {
		return setPlanAfter(ctx, tx, cid, nil)
	}

	var established, covered int
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT provider_id) FILTER (WHERE state = 'committed'), count(DISTINCT provider_id)
		FROM storage_placements WHERE piece_cid = $1 AND provider_id = ANY($2::text[]) AND
		state IN ('waiting', 'ready', 'frozen', 'committed')`, cid, eligible).Scan(&established, &covered); err != nil {
		return err
	}
	if established >= protectionTarget {
		if _, err := tx.Exec(ctx, `UPDATE storage_placements SET state = 'canceled'
			WHERE piece_cid = $1 AND state IN ('waiting', 'ready')`, cid); err != nil {
			return err
		}
		// Provider eligibility and observed progress can change independently of
		// admission. Revisit fully protected pieces less often than deficits.
		return setPlanAfter(ctx, tx, cid, now.Add(5*planRetry))
	}
	if covered < protectionTarget {
		piece, err := piececid.ParseBinary(cid)
		if err != nil {
			return err
		}
		if err := w.planDeficit(ctx, tx, piece, now, protectionTarget-covered, established, eligible); err != nil {
			return err
		}
	}
	if err := planRefreshes(ctx, tx, cid, now); err != nil {
		return err
	}
	return setPlanAfter(ctx, tx, cid, now.Add(planRetry))
}

func setPlanAfter(ctx context.Context, tx pgx.Tx, cid []byte, when any) error {
	_, err := tx.Exec(ctx, `UPDATE storage_pieces SET plan_after = $2 WHERE piece_cid = $1`, cid, when)
	return err
}

type sourceChoice struct {
	id, provider, url string
	retained          *time.Time
}

func commitDeadline(now, retained time.Time, established int) time.Time {
	var window time.Duration
	switch established {
	case 0:
		// Commit the first placement without waiting for a fuller batch.
	case 1:
		window = secondCopyWindow
	default:
		window = thirdCopyWindow
	}
	deadline := now.Add(window)
	if retentionDeadline := retained.Add(-2 * readyMargin); retentionDeadline.Before(deadline) {
		return retentionDeadline
	}
	return deadline
}

func (w *Worker) planDeficit(ctx context.Context, tx pgx.Tx, piece piececid.Piece, now time.Time, missing, established int, eligible []string) error {
	// Prefer a local parked copy, then a retained remote staged copy. An
	// exact committed relationship is also a source when staging expires.
	rows, err := tx.Query(ctx, `SELECT destination.id, source.id::text, source.provider_id, source.retrieval_url, source.retained_until
		FROM unnest($1::text[]) AS destination(id)
		CROSS JOIN LATERAL (
			SELECT s.id, s.provider_id, s.retrieval_url, s.retained_until FROM (
				SELECT id, provider_id, retrieval_url, retained_until FROM storage_staged_sources
				WHERE piece_cid = $2 AND unavailable_at IS NULL AND retained_until > $3
				UNION ALL
				SELECT id, provider_id, retrieval_url, NULL::timestamptz FROM storage_placements
				WHERE piece_cid = $2 AND state = 'committed' AND retrieval_url IS NOT NULL AND provider_id <> destination.id
			) AS s
			WHERE s.provider_id = destination.id OR NOT EXISTS (
				SELECT 1 FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
				WHERE (t.source_id = s.id OR t.source_placement_id = s.id) AND p.provider_id = destination.id AND t.failed AND t.finished_at > $4)
			ORDER BY (s.provider_id = destination.id) DESC, s.retained_until DESC NULLS LAST, s.id LIMIT 1
		) AS source
		WHERE NOT EXISTS (SELECT 1 FROM storage_placements p
			WHERE p.piece_cid = $2 AND p.provider_id = destination.id AND p.state IN ('waiting', 'ready', 'frozen', 'committed'))
		ORDER BY (source.provider_id = destination.id) DESC, source.retained_until DESC NULLS LAST, destination.id LIMIT $5`,
		eligible, piece.Bytes, now.Add(readyMargin), now.Add(-5*planRetry), missing)
	if err != nil {
		return err
	}
	type plan struct {
		destination string
		source      sourceChoice
	}
	plans, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (plan, error) {
		var p plan
		err := row.Scan(&p.destination, &p.source.id, &p.source.provider, &p.source.url, &p.source.retained)
		return p, err
	})
	if err != nil {
		return err
	}
	for _, p := range plans {
		if p.destination == p.source.provider {
			if _, err := tx.Exec(ctx, `INSERT INTO storage_placements (piece_cid, provider_id, state, source_id, commit_by)
				VALUES ($1, $2, 'ready', $3::text::uuid, $4)`, piece.Bytes, p.destination, p.source.id,
				commitDeadline(now, *p.source.retained, established)); err != nil {
				return err
			}
			continue
		}
		if err := planPull(ctx, tx, piece, p.destination, w.providers[p.destination].Scope, p.source); err != nil {
			return err
		}
	}
	return nil
}

func planPull(ctx context.Context, tx pgx.Tx, piece piececid.Piece, destination, scope string, source sourceChoice) error {
	var placement string
	if err := tx.QueryRow(ctx, `INSERT INTO storage_placements (piece_cid, provider_id, state) VALUES ($1, $2, 'waiting')
		RETURNING id::text`, piece.Bytes, destination).Scan(&placement); err != nil {
		return err
	}
	id, err := newID(ctx, tx)
	if err != nil {
		return err
	}
	intent, err := json.Marshal(PullRequest{ID: id, SourceProviderID: source.provider, SourceURL: source.url,
		DestinationProviderID: destination, DestinationScope: scope, PieceCID: piece.String(), ByteLimit: uint64(piece.RawSize())})
	if err != nil {
		return err
	}
	var staged, committed string
	if source.retained == nil {
		committed = source.id
	} else {
		staged = source.id
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_transfers (id, placement_id, source_id, source_placement_id, intent)
		VALUES ($1::text::uuid, $2::text::uuid, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5::jsonb)`,
		id, placement, staged, committed, intent); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "pull")
}

func planRefreshes(ctx context.Context, tx pgx.Tx, cid []byte, now time.Time) error {
	// One unresolved refresh per exact source. The next deadline is absolute
	// and frozen, so replay can never inadvertently extend it again.
	_, err := tx.Exec(ctx, `WITH refreshes AS (
		INSERT INTO storage_refreshes (source_id, retain_until)
		SELECT s.id, $3 FROM storage_staged_sources s WHERE s.piece_cid = $1 AND
			s.unavailable_at IS NULL AND s.retained_until <= $2 AND
			NOT EXISTS (SELECT 1 FROM storage_refreshes r WHERE r.source_id = s.id AND r.finished_at IS NULL)
		ORDER BY s.retained_until, s.id LIMIT $4 RETURNING id
	)
	INSERT INTO storage_io (id, kind) SELECT id, 'refresh' FROM refreshes`, cid, now.Add(refreshMargin), now.Add(refreshFor), batchLimit)
	return err
}
