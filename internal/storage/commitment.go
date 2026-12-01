package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/jackc/pgx/v5"
)

const (
	resubmitGap       = time.Minute
	maxSilentAttempts = 3
)

type backendWork struct {
	intent                        Intent
	kind, dataset                 string
	keys                          [][]byte
	prepared                      []byte
	latest                        Observation
	current                       bool
	targetRebound                 bool
	revision, attempt, unanswered int64
	latestHash                    string
	lastIssue                     *time.Time
	checkedAt                     time.Time
}

func (s *Store) readBackendWork(ctx context.Context, id string) (backendWork, error) {
	var work backendWork
	var intent, outcome []byte
	var nonce, provider string
	err := s.pool.QueryRow(ctx, `SELECT op.kind, op.provider_id, op.nonce::text, op.intent, op.prepared,
		coalesce(b.dataset_id, op.id)::text, op.outcome_revision, op.current_inclusion_revision IS NOT NULL, o.observation,
		coalesce(latest.attempt, 0), latest.issued_at, coalesce(known.tx_hash, ''),
		coalesce(latest.attempt, 0) - coalesce(known.attempt, 0), clock_timestamp(),
		coalesce(d.state = 'failed' OR d.state = 'accepting' AND d.dataset_id::text <> (op.intent #>> '{Creation,DataSetID}'), false)
		FROM storage_backend_operations op LEFT JOIN storage_batches b ON b.id = op.id
		LEFT JOIN storage_datasets d ON d.id = b.dataset_id
		LEFT JOIN storage_backend_outcomes o ON o.operation_id = op.id AND o.revision = op.outcome_revision
		LEFT JOIN LATERAL (SELECT attempt, issued_at FROM storage_submissions WHERE operation_id = op.id ORDER BY attempt DESC LIMIT 1) latest ON true
		LEFT JOIN LATERAL (SELECT attempt, tx_hash FROM storage_submissions WHERE operation_id = op.id AND tx_hash IS NOT NULL
			ORDER BY attempt DESC LIMIT 1) known ON true
		WHERE op.id = $1::text::uuid`, id).Scan(&work.kind, &provider, &nonce, &intent, &work.prepared, &work.dataset,
		&work.revision, &work.current, &outcome, &work.attempt, &work.lastIssue, &work.latestHash, &work.unanswered, &work.checkedAt,
		&work.targetRebound)
	if err != nil {
		return work, err
	}
	if err := json.Unmarshal(intent, &work.intent); err != nil {
		return work, err
	}
	if work.intent.ID != id || work.intent.ProviderID != provider || number(work.intent.Nonce) != nonce || (work.kind == "create") != (work.intent.Creation == nil) {
		return work, errors.New("backend operation disagrees with its frozen intent")
	}
	if len(outcome) != 0 {
		if err := json.Unmarshal(outcome, &work.latest); err != nil {
			return work, err
		}
	}
	if work.kind == "add" {
		rows, err := s.pool.Query(ctx, `SELECT piece_cid FROM storage_batch_entries WHERE batch_id = $1::text::uuid ORDER BY entry_index`, id)
		if err != nil {
			return work, err
		}
		work.keys, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return work, err
		}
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
	if work.attempt == 0 {
		return w.submitBackend(ctx, c, work, ops)
	}
	if work.targetRebound && !work.current {
		if err := w.supersedeBatch(ctx, c, work); err != nil {
			return err
		}
	}
	var previous *Inclusion
	if work.current {
		previous = work.latest.Inclusion
	}
	observed, observeErr := ops.Observe(ctx, work.prepared, work.latestHash, previous)
	if observed.Orphaned && previous != nil {
		// Commit retirement before trying to install a possibly conflicting
		// replacement. Positive orphan evidence remains useful even when
		// discovery of the replacement hit an error.
		return w.publishBackend(ctx, c, work, Observation{Orphaned: true})
	}
	if observeErr != nil {
		return observeErr
	}
	if err := validateObservation(work.intent, observed); err != nil {
		return err
	}
	if previous != nil && observed.Inclusion != nil && !sameEffect(previous, observed.Inclusion) {
		return errors.New("backend effect changed without positive orphan evidence")
	}
	if observed.Orphaned || previous != nil && observed.DefinitiveFailure {
		return errors.New("backend observation contradicted its validated prior context")
	}
	if observed.DefinitiveFailure || observed.Inclusion != nil && !sameEvidence(work.latest.Inclusion, observed.Inclusion) {
		return w.publishBackend(ctx, c, work, observed)
	}
	if previous == nil && work.lastIssue != nil && !work.checkedAt.Before(work.lastIssue.Add(resubmitGap)) &&
		(work.unanswered > 0 && work.unanswered < maxSilentAttempts || work.unanswered == 0 && observed.Retryable) {
		return w.submitBackend(ctx, c, work, ops)
	}
	delay := retryDelay
	if previous != nil {
		delay = checkInclusion
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, delay) })
}

// Rebinding creation to another on-chain dataset does not retarget an escaped
// batch. Keep reconciling its exact authorization, but stop counting it toward
// the current placement deficit. The replacement uses another placement ID.
func (w *Worker) supersedeBatch(ctx context.Context, c ioClaim, work backendWork) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		slot, anchor, err := lockBackend(ctx, tx, work)
		if err != nil {
			return err
		}
		if datasetChanged(work, slot, anchor) {
			if err := setBatchPlacements(ctx, tx, c.id, "superseded"); err != nil {
				return err
			}
		}
		return fenceIO(ctx, tx, c)
	})
}

func datasetChanged(work backendWork, slot string, anchor *Inclusion) bool {
	return slot != work.dataset || anchor != nil &&
		(anchor.DataSetID != work.intent.Creation.DataSetID || anchor.ClientDataSetID != work.intent.Creation.ClientDataSetID)
}

// Backend operations share the destination lock with batch freezing. Piece
// locks, when needed, precede the slot/dataset and the operation row.
func lockBackend(ctx context.Context, tx pgx.Tx, work backendWork) (string, *Inclusion, error) {
	if err := lockPieces(ctx, tx, work.keys); err != nil {
		return "", nil, err
	}
	current, err := lockSlot(ctx, tx, work.intent.ProviderID)
	if err != nil {
		return "", nil, err
	}
	anchor, scope, err := lockDataset(ctx, tx, work.dataset)
	if err != nil {
		return "", nil, err
	}
	if scope != work.intent.ProviderScope {
		return "", nil, errors.New("backend operation and dataset have different provider scopes")
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT outcome_revision FROM storage_backend_operations WHERE id = $1::text::uuid FOR UPDATE`, work.intent.ID).Scan(&revision); err != nil {
		return "", nil, err
	}
	if revision != work.revision {
		return "", nil, errLostClaim
	}
	return current, anchor, nil
}

func (w *Worker) issueContext(ctx context.Context, tx pgx.Tx, c ioClaim, work backendWork, eligible bool) (bool, *Inclusion, error) {
	slot, anchor, err := lockBackend(ctx, tx, work)
	if err != nil {
		return false, nil, err
	}
	if work.kind == "create" {
		return true, nil, fenceIO(ctx, tx, c)
	}
	if datasetChanged(work, slot, anchor) {
		if work.attempt == 0 {
			return false, nil, cancelUnissuedBatch(ctx, tx, c)
		}
		return false, nil, finishIO(ctx, tx, c, retryDelay)
	}
	if work.attempt == 0 {
		var allReady bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (
			SELECT 1 FROM storage_batch_entries e JOIN storage_placements p ON p.id = e.placement_id
			JOIN storage_staged_sources s ON s.id = p.source_id WHERE e.batch_id = $1::text::uuid AND
			(s.unavailable_at IS NOT NULL OR s.retained_until <= clock_timestamp() OR NOT EXISTS (
			 SELECT 1 FROM storage_interests i WHERE i.piece_cid = e.piece_cid AND i.protect)))`, c.id).Scan(&allReady); err != nil {
			return false, nil, err
		}
		if !allReady || !eligible {
			return false, nil, cancelUnissuedBatch(ctx, tx, c)
		}
	}
	if anchor == nil {
		return false, nil, finishIO(ctx, tx, c, retryDelay)
	}
	return true, anchor, fenceIO(ctx, tx, c)
}

func cancelUnissuedBatch(ctx context.Context, tx pgx.Tx, c ioClaim) error {
	if err := setBatchPlacements(ctx, tx, c.id, "canceled"); err != nil {
		return err
	}
	return finishIO(ctx, tx, c, -1)
}

func (w *Worker) prepareBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	eligible := w.assessment.EligibleReplica(provider.ID(work.intent.ProviderID))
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
		if _, _, err := lockBackend(ctx, tx, work); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_backend_operations SET prepared = $2 WHERE id = $1::text::uuid AND prepared IS NULL`, c.id, request); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, 0)
	})
}

func (w *Worker) submitBackend(ctx context.Context, c ioClaim, work backendWork, ops Operations) error {
	eligible := w.assessment.EligibleReplica(provider.ID(work.intent.ProviderID))
	var canSubmit bool
	var anchor *Inclusion
	attempt := work.attempt + 1
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var err error
		canSubmit, anchor, err = w.issueContext(ctx, tx, c, work, eligible)
		if err != nil || !canSubmit {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO storage_submissions (operation_id, attempt) VALUES ($1::text::uuid, $2)`, c.id, attempt); err != nil {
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
		return errors.New("backend submission returned no valid transaction hash")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if _, _, err := lockBackend(ctx, tx, work); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_submissions SET tx_hash = $3 WHERE operation_id = $1::text::uuid AND attempt = $2`, c.id, attempt, hash); err != nil {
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
	if !validHash(i.TxHash) || !validHash(i.BlockHash) || i.Success && observation.DefinitiveFailure || !i.Success && len(i.PieceIDs) != 0 {
		return errors.New("invalid backend inclusion evidence")
	}
	if !i.Success {
		return nil
	}
	if intent.Creation == nil {
		if i.DataSetID == 0 || i.ClientDataSetID != intent.Nonce || len(i.PieceIDs) != 0 {
			return errors.New("creation inclusion differs from its frozen intent")
		}
		return nil
	}
	if i.DataSetID != intent.Creation.DataSetID || i.ClientDataSetID != intent.Creation.ClientDataSetID || len(i.PieceIDs) != len(intent.PieceCIDs) || len(i.PieceIDs) == 0 {
		return errors.New("AddPieces inclusion differs from the frozen batch")
	}
	for j := 1; j < len(i.PieceIDs); j++ {
		if i.PieceIDs[j-1] == math.MaxUint64 || i.PieceIDs[j] != i.PieceIDs[j-1]+1 {
			return errors.New("AddPieces outcome does not preserve ordered assignments")
		}
	}
	return nil
}

func sameEffect(a, b *Inclusion) bool {
	return a != nil && b != nil && a.TxHash == b.TxHash && a.BlockHash == b.BlockHash && a.BlockNumber == b.BlockNumber &&
		a.DataSetID == b.DataSetID && a.ClientDataSetID == b.ClientDataSetID && a.Success == b.Success && slices.Equal(a.PieceIDs, b.PieceIDs)
}

func sameEvidence(a, b *Inclusion) bool {
	return sameEffect(a, b) && a.Finalized == b.Finalized && a.ProviderTracked == b.ProviderTracked
}

func (w *Worker) publishBackend(ctx context.Context, c ioClaim, work backendWork, observation Observation) error {
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		slot, anchor, err := lockBackend(ctx, tx, work)
		if err != nil {
			return err
		}
		success := observation.Inclusion != nil && observation.Inclusion.Success
		if success && work.kind == "add" && datasetChanged(work, slot, anchor) {
			return errors.New("backend append observation conflicts with the current finalized dataset")
		}
		next := work.revision + 1
		encoded, err := json.Marshal(observation)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO storage_backend_outcomes (operation_id, revision, observation)
			VALUES ($1::text::uuid, $2, $3::jsonb)`, c.id, next, encoded); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE storage_backend_operations SET outcome_revision = $2, current_inclusion_revision = CASE
			WHEN $3::boolean THEN NULL WHEN $4::boolean THEN coalesce(current_inclusion_revision, $2) ELSE current_inclusion_revision END
			WHERE id = $1::text::uuid`, c.id, next, observation.Orphaned, success); err != nil {
			return err
		}
		var delay time.Duration
		switch {
		case observation.Orphaned:
			if err := retireBackend(ctx, tx, work); err != nil {
				return err
			}
		case observation.DefinitiveFailure:
			if err := failBackend(ctx, tx, work); err != nil {
				return err
			}
			delay = -1
		case success:
			if work.kind == "create" {
				if err := applyCreation(ctx, tx, c.id, observation.Inclusion); err != nil {
					return err
				}
			} else if !work.current {
				if err := w.applyAppend(ctx, tx, work, next, observation.Inclusion); err != nil {
					return err
				}
			}
			delay = checkInclusion
		default:
			delay = retryDelay
		}
		return finishIO(ctx, tx, c, delay)
	})
}

func applyCreation(ctx context.Context, tx pgx.Tx, id string, inclusion *Inclusion) error {
	state := "pending"
	var dataset any
	if inclusion.Finalized && inclusion.ProviderTracked {
		state, dataset = "accepting", number(inclusion.DataSetID)
	}
	_, err := tx.Exec(ctx, `UPDATE storage_datasets SET state = $2, dataset_id = $3::text::uint64 WHERE id = $1::text::uuid`, id, state, dataset)
	return err
}

func (w *Worker) applyAppend(ctx context.Context, tx pgx.Tx, work backendWork, revision int64, inclusion *Inclusion) error {
	ids := make([]string, len(inclusion.PieceIDs))
	for j, id := range inclusion.PieceIDs {
		ids[j] = number(id)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO storage_placement_memberships (dataset_id, piece_id, placement_id, batch_id, inclusion_revision)
		SELECT $2::text::uint64, ids.piece_id::uint64, e.placement_id, e.batch_id, $4 FROM storage_batch_entries e
		JOIN unnest($3::text[]) WITH ORDINALITY AS ids(piece_id, entry_index) ON ids.entry_index = e.entry_index + 1
		WHERE e.batch_id = $1::text::uuid`, work.intent.ID, number(inclusion.DataSetID), ids, revision)
	if err != nil {
		return err
	}
	if int64(len(ids)) != tag.RowsAffected() {
		return fmt.Errorf("backend outcome did not map every frozen entry")
	}
	if base := w.providers[work.intent.ProviderID].RetrievalURL; base != "" {
		if _, err := tx.Exec(ctx, `UPDATE storage_placements p SET retrieval_url = $2 || '/' || x.cid
			FROM storage_batch_entries e JOIN unnest($3::text[]) WITH ORDINALITY AS x(cid, entry_index)
			ON x.entry_index = e.entry_index + 1 WHERE e.batch_id = $1::text::uuid AND p.id = e.placement_id`,
			work.intent.ID, strings.TrimRight(base, "/"), work.intent.PieceCIDs); err != nil {
			return err
		}
	}
	return setBatchPlacements(ctx, tx, work.intent.ID, "committed")
}

func retireBackend(ctx context.Context, tx pgx.Tx, work backendWork) error {
	if work.kind == "create" {
		_, err := tx.Exec(ctx, `UPDATE storage_datasets SET state = 'closed', dataset_id = NULL WHERE id = $1::text::uuid`, work.intent.ID)
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM storage_placement_memberships WHERE batch_id = $1::text::uuid`, work.intent.ID); err != nil {
		return err
	}
	return setBatchPlacements(ctx, tx, work.intent.ID, "frozen")
}

func failBackend(ctx context.Context, tx pgx.Tx, work backendWork) error {
	if work.kind != "create" {
		return setBatchPlacements(ctx, tx, work.intent.ID, "failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE storage_datasets SET state = 'failed', dataset_id = NULL WHERE id = $1::text::uuid`, work.intent.ID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE storage_dataset_slots SET current_id = NULL WHERE current_id = $1::text::uuid`, work.intent.ID)
	return err
}

func setBatchPlacements(ctx context.Context, tx pgx.Tx, id, state string) error {
	_, err := tx.Exec(ctx, `WITH changed AS (
		UPDATE storage_placements p SET state = $2 FROM storage_batch_entries e
		WHERE e.batch_id = $1::text::uuid AND e.placement_id = p.id AND p.state <> $2 RETURNING p.piece_cid
	)
	UPDATE storage_pieces SET plan_after = LEAST(plan_after, statement_timestamp()) WHERE piece_cid IN (SELECT piece_cid FROM changed)`, id, state)
	return err
}
