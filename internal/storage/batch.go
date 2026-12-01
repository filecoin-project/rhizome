package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Batch discovery and freezing share these facts. Each decision applies its
// own retention cutoff; freezing also rechecks the protection deficit.
const batchReadyPlacements = `WITH batch_ready_placements AS NOT MATERIALIZED (
	SELECT p.id, p.provider_id, p.piece_cid, p.commit_by, s.retained_until,
		substring(p.piece_cid FROM octet_length(p.piece_cid) - 31) AS commitment_root
	FROM storage_placements p JOIN storage_staged_sources s ON s.id = p.source_id
	WHERE p.state = 'ready' AND s.unavailable_at IS NULL
		AND EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = p.piece_cid AND i.protect)
)`

type readyPlacement struct {
	id    string
	piece piececid.Piece
}

func (w *Worker) freezeOne(ctx context.Context) (bool, error) {
	eligible := w.eligibleIDs()
	scopes := make([]string, len(eligible))
	for i, id := range eligible {
		scopes[i] = w.providers[id].Scope
	}
	var work bool
	err := w.store.begin(ctx, func(tx pgx.Tx) error {
		var provider string
		err := tx.QueryRow(ctx, batchReadyPlacements+`
			SELECT p.provider_id FROM batch_ready_placements p
			JOIN unnest($1::text[], $3::text[]) AS target(id, scope) ON target.id = p.provider_id
			LEFT JOIN storage_dataset_slots slot ON slot.provider_id = p.provider_id
			LEFT JOIN storage_datasets d ON d.id = slot.current_id
			LEFT JOIN storage_backend_operations creation ON creation.id = d.id
			WHERE p.retained_until > statement_timestamp() + $2::bigint * interval '1 millisecond'
			AND (slot.current_id IS NULL OR d.state = 'accepting' AND (creation.intent ->> 'ProviderScope') = target.scope)
			GROUP BY p.provider_id, slot.current_id
			HAVING slot.current_id IS NULL OR min(p.commit_by) <= statement_timestamp() OR
				count(DISTINCT p.commitment_root) >= $4
			ORDER BY min(p.commit_by), p.provider_id LIMIT 1`, eligible, readyMargin.Milliseconds(), scopes, batchLimit).Scan(&provider)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		candidates, err := w.batchCandidates(ctx, tx, provider)
		if err != nil || len(candidates) == 0 {
			return err
		}
		keys := make([][]byte, 0, len(candidates))
		for _, c := range candidates {
			keys = append(keys, c.piece.Bytes)
		}
		if err := lockPieces(ctx, tx, keys); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO storage_dataset_slots (provider_id) VALUES ($1) ON CONFLICT DO NOTHING`, provider); err != nil {
			return err
		}
		dataset, err := lockSlot(ctx, tx, provider)
		if err != nil {
			return err
		}
		var creation *Inclusion
		if dataset != "" {
			var scope string
			creation, scope, err = lockDataset(ctx, tx, dataset)
			if err != nil || creation == nil || scope != w.providers[provider].Scope {
				return err
			}
		}
		ready, due, err := w.stillReady(ctx, tx, candidates, eligible)
		if err != nil || len(ready) == 0 {
			return err
		}
		if dataset == "" {
			work = true
			return w.createDataset(ctx, tx, provider)
		}
		if !due && len(ready) < batchLimit {
			return nil
		}
		work = true
		return w.freezeBatch(ctx, tx, provider, dataset, creation, ready)
	})
	return work, err
}

func (w *Worker) batchCandidates(ctx context.Context, tx pgx.Tx, provider string) ([]readyPlacement, error) {
	// Curio allows each commitment root at most once in an AddPieces request.
	rows, err := tx.Query(ctx, batchReadyPlacements+`
		SELECT id::text, piece_cid FROM (
			SELECT DISTINCT ON (commitment_root) id, piece_cid, commit_by
			FROM batch_ready_placements
			WHERE provider_id = $1 AND retained_until > statement_timestamp() + $2::bigint * interval '1 millisecond'
			ORDER BY commitment_root, commit_by, id
		) AS ready ORDER BY commit_by, ready.id LIMIT $3`, provider, readyMargin.Milliseconds(), batchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var placements []readyPlacement
	for rows.Next() {
		var p readyPlacement
		var key []byte
		if err := rows.Scan(&p.id, &key); err != nil {
			return nil, err
		}
		p.piece, err = piececid.ParseBinary(key)
		if err != nil {
			return nil, err
		}
		placements = append(placements, p)
	}
	return placements, rows.Err()
}

func (w *Worker) stillReady(ctx context.Context, tx pgx.Tx, candidates []readyPlacement, eligible []string) ([]readyPlacement, bool, error) {
	ids := make([]string, len(candidates))
	for i, p := range candidates {
		ids[i] = p.id
	}
	rows, err := tx.Query(ctx, batchReadyPlacements+`
		SELECT p.id::text, p.commit_by <= statement_timestamp()
		FROM unnest($1::text[]) WITH ORDINALITY AS candidate(id, entry_index)
		JOIN batch_ready_placements p ON p.id = candidate.id::uuid
		WHERE p.retained_until > clock_timestamp() + $4::bigint * interval '1 millisecond'
		AND NOT EXISTS (SELECT 1 FROM storage_placements x WHERE x.piece_cid = p.piece_cid AND x.provider_id = p.provider_id AND x.state = 'committed')
		AND (SELECT count(DISTINCT x.provider_id) FROM storage_placements x WHERE x.piece_cid = p.piece_cid
			AND x.provider_id = ANY($2::text[]) AND x.state = 'committed') < $3
		ORDER BY candidate.entry_index`, ids, eligible, protectionTarget, readyMargin.Milliseconds())
	if err != nil {
		return nil, false, err
	}
	type match struct {
		id  string
		due bool
	}
	matching, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		err := row.Scan(&m.id, &m.due)
		return m, err
	})
	if err != nil {
		return nil, false, err
	}
	ready := candidates[:0]
	var i int
	var due bool
	for _, m := range matching {
		due = due || m.due
		for candidates[i].id != m.id {
			i++
		}
		ready = append(ready, candidates[i])
		i++
	}
	return ready, due, nil
}

func lockSlot(ctx context.Context, tx pgx.Tx, provider string) (string, error) {
	var current string
	err := tx.QueryRow(ctx, `SELECT coalesce(current_id::text, '') FROM storage_dataset_slots WHERE provider_id = $1 FOR UPDATE`, provider).Scan(&current)
	return current, err
}

func lockDataset(ctx context.Context, tx pgx.Tx, id string) (*Inclusion, string, error) {
	var encoded []byte
	var state, scope string
	var datasetID *string
	err := tx.QueryRow(ctx, `SELECT d.state, d.dataset_id::text, o.observation, b.intent ->> 'ProviderScope' FROM storage_datasets d
		JOIN storage_backend_operations b ON b.id = d.id LEFT JOIN storage_backend_outcomes o
		  ON o.operation_id = b.id AND b.current_inclusion_revision IS NOT NULL AND o.revision = b.outcome_revision
		WHERE d.id = $1::text::uuid FOR UPDATE OF d`, id).Scan(&state, &datasetID, &encoded, &scope)
	if err != nil || state != "accepting" {
		return nil, scope, err
	}
	var observation Observation
	if err := json.Unmarshal(encoded, &observation); err != nil {
		return nil, "", err
	}
	c := observation.Inclusion
	if c == nil || datasetID == nil || *datasetID != number(c.DataSetID) || !c.Success || !c.Finalized || !c.ProviderTracked {
		return nil, "", errors.New("accepting dataset has no matching finalized creation")
	}
	return c, scope, nil
}

func (w *Worker) createDataset(ctx context.Context, tx pgx.Tx, provider string) error {
	id, err := w.freezeIntent(ctx, tx, provider, nil, nil)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_datasets (id, provider_id) VALUES ($1::text::uuid, $2)`, id, provider); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE storage_dataset_slots SET current_id = $2::text::uuid WHERE provider_id = $1`, provider, id); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func (w *Worker) freezeBatch(ctx context.Context, tx pgx.Tx, provider, dataset string, creation *Inclusion, ready []readyPlacement) error {
	pieces := make([]string, len(ready))
	placements := make([]string, len(ready))
	keys := make([][]byte, len(ready))
	for i, placement := range ready {
		pieces[i], placements[i], keys[i] = placement.piece.String(), placement.id, placement.piece.Bytes
	}
	id, err := w.freezeIntent(ctx, tx, provider, creation, pieces)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_batches (id, dataset_id) VALUES ($1::text::uuid, $2::text::uuid)`, id, dataset); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO storage_batch_entries (batch_id, entry_index, placement_id, piece_cid)
		SELECT $1::text::uuid, entry_index - 1, placement::uuid, piece_cid
		FROM unnest($2::text[], $3::bytea[]) WITH ORDINALITY AS t(placement, piece_cid, entry_index)`, id, placements, keys); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE storage_placements p SET state = 'frozen' FROM storage_batch_entries e
		WHERE e.batch_id = $1::text::uuid AND p.id = e.placement_id`, id); err != nil {
		return err
	}
	return queueIO(ctx, tx, id, "backend")
}

func (w *Worker) freezeIntent(ctx context.Context, tx pgx.Tx, provider string, creation *Inclusion, pieces []string) (string, error) {
	id, err := newID(ctx, tx)
	if err != nil {
		return "", err
	}
	var nonce uint64
	for nonce == 0 {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return "", err
		}
		nonce = binary.BigEndian.Uint64(seed[:])
	}
	intent := Intent{ID: id, ProviderID: provider, ProviderScope: w.providers[provider].Scope, Binding: w.binding,
		Nonce: nonce, Creation: creation, PieceCIDs: pieces}
	encoded, err := json.Marshal(intent)
	if err != nil {
		return "", err
	}
	// The nonce binds the immutable authorization inputs, not the creation
	// block anchoring a later validation of the same dataset.
	var account struct {
		ID, ProviderID, ProviderScope     string
		Binding                           Binding
		Nonce, DataSetID, ClientDataSetID uint64
		PieceCIDs                         []string
	}
	account.ID, account.ProviderID, account.ProviderScope = id, provider, intent.ProviderScope
	account.Binding, account.Nonce, account.PieceCIDs = w.binding, nonce, pieces
	kind := "create"
	if creation != nil {
		kind = "add"
		account.DataSetID, account.ClientDataSetID = creation.DataSetID, creation.ClientDataSetID
	}
	semantic, err := json.Marshal(account)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(semantic)
	var operation pgtype.UUID
	if err := operation.Scan(id); err != nil {
		return "", err
	}
	if err := txmanager.ClaimFWSS(ctx, tx, "storage", operation, []txmanager.FWSSClaim{{
		ChainID: w.binding.ChainID, FWSS: w.binding.FWSS, Payer: w.binding.Payer,
		Nonce: number(nonce), Role: kind, AuthorizationDigest: digest[:],
	}}); err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO storage_backend_operations (id, provider_id, kind, nonce, intent)
		VALUES ($1::text::uuid, $2, $3, $4::text::uint64, $5::jsonb)`, id, provider, kind, number(nonce), encoded)
	return id, err
}

func number(n uint64) string { return strconv.FormatUint(n, 10) }
