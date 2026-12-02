CREATE TABLE storage_backend_binding (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    verifier text NOT NULL,
    filecoin_pay text NOT NULL,
    payer text NOT NULL,
    FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss),
    FOREIGN KEY (chain_id, verifier, filecoin_pay) REFERENCES chain_networks (chain_id, verifier, filecoin_pay)
);

CREATE TABLE storage_pieces (
    piece_cid bytea PRIMARY KEY CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    plan_after timestamptz
);
CREATE INDEX storage_pieces_due ON storage_pieces (plan_after, piece_cid) WHERE plan_after IS NOT NULL;

CREATE TABLE storage_interests (
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    piece_cid bytea NOT NULL REFERENCES storage_pieces (piece_cid),
    protect boolean NOT NULL,
    PRIMARY KEY (admission_id, entry_index)
);
CREATE INDEX storage_interests_piece ON storage_interests (piece_cid) WHERE protect;

CREATE TABLE storage_staged_sources (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL REFERENCES storage_pieces (piece_cid),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    reference text NOT NULL, -- Empty identifies a source by provider and PieceCID.
    retrieval_url text NOT NULL CHECK (retrieval_url <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
    unavailable_at timestamptz,
    UNIQUE (piece_cid, provider_id, reference),
    UNIQUE (id, piece_cid)
);

CREATE TABLE storage_backend_operations (
    id uuid PRIMARY KEY,
    provider_id text NOT NULL CHECK (provider_id <> ''),
    kind text NOT NULL CHECK (kind IN ('create', 'add')),
    nonce uint64 NOT NULL CHECK (nonce > 0),
    intent jsonb NOT NULL CHECK (jsonb_typeof(intent) = 'object'),
    frozen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    prepared bytea CHECK (octet_length(prepared) > 0),
    plan_until timestamptz NOT NULL,
    issued_at timestamptz,
    status_hash text CHECK (status_hash IS NULL OR (status_hash <> '' AND issued_at IS NOT NULL)),
    abandoned_at timestamptz,
    retry_after timestamptz CHECK (retry_after IS NULL OR abandoned_at IS NOT NULL),
    track_until timestamptz CHECK (track_until IS NULL OR (status_hash IS NOT NULL AND abandoned_at IS NOT NULL)),
    effect_tx_hash text CHECK (effect_tx_hash IS NULL OR (effect_tx_hash <> '' AND status_hash IS NOT NULL)),
    effect_block_hash text CHECK (effect_block_hash <> ''),
    effect_block_number uint64,
    CHECK (issued_at IS NULL OR prepared IS NOT NULL),
    CHECK (num_nonnulls(effect_block_hash, effect_block_number) IN (0, 2)),
    CHECK (effect_block_hash IS NULL OR effect_tx_hash IS NOT NULL)
);
CREATE INDEX storage_backend_active_batches ON storage_backend_operations (provider_id, plan_until)
    WHERE kind = 'add' AND abandoned_at IS NULL AND effect_tx_hash IS NULL;

CREATE TABLE storage_datasets (
    id uuid PRIMARY KEY REFERENCES storage_backend_operations (id),
    provider_id text NOT NULL,
    assigned_dataset_id uint64 CHECK (assigned_dataset_id > 0),
    ready_for_additions boolean NOT NULL DEFAULT false,
    confirmation_generation bigint NOT NULL DEFAULT 0 CHECK (confirmation_generation >= 0),
    CHECK (NOT ready_for_additions OR assigned_dataset_id IS NOT NULL),
    CHECK (assigned_dataset_id IS NULL OR confirmation_generation > 0),
    UNIQUE (id, provider_id)
);

CREATE TABLE storage_dataset_slots (
    provider_id text PRIMARY KEY,
    current_id uuid,
    retry_after timestamptz,
    FOREIGN KEY (current_id, provider_id) REFERENCES storage_datasets (id, provider_id)
);

CREATE TABLE storage_placements (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL REFERENCES storage_pieces (piece_cid),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    -- Pre-batch work only. Freezing consumes readiness; backend state is derived from the batch.
    state text CHECK (state IN ('waiting', 'ready', 'failed', 'canceled')),
    plan_until timestamptz CHECK ((state IS NULL) = (plan_until IS NULL)),
    source_id uuid,
    commit_by timestamptz,
    UNIQUE (id, piece_cid),
    FOREIGN KEY (source_id, piece_cid) REFERENCES storage_staged_sources (id, piece_cid),
    CHECK (state <> 'ready' OR (source_id IS NOT NULL AND commit_by IS NOT NULL))
);
CREATE INDEX storage_placements_piece ON storage_placements (piece_cid, provider_id);
CREATE INDEX storage_placements_ready ON storage_placements (commit_by, id) WHERE state = 'ready';

CREATE TABLE storage_transfers (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    placement_id uuid NOT NULL UNIQUE REFERENCES storage_placements (id),
    source_id uuid REFERENCES storage_staged_sources (id),
    source_placement_id uuid REFERENCES storage_placements (id),
    intent jsonb NOT NULL CHECK (jsonb_typeof(intent) = 'object'),
    issued_at timestamptz,
    finished_at timestamptz,
    failed boolean NOT NULL DEFAULT false,
    result_source_id uuid REFERENCES storage_staged_sources (id),
    CHECK (num_nonnulls(source_id, source_placement_id) = 1),
    CHECK (result_source_id IS NULL OR finished_at IS NOT NULL),
    CHECK (NOT failed OR finished_at IS NOT NULL)
);
CREATE INDEX storage_transfers_failed ON storage_transfers (source_id, finished_at) WHERE failed;
CREATE INDEX storage_transfers_placement_failed ON storage_transfers (source_placement_id, finished_at) WHERE failed;

CREATE TABLE storage_refreshes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id uuid NOT NULL REFERENCES storage_staged_sources (id),
    retain_until timestamptz NOT NULL,
    issued_at timestamptz,
    provider_scope text,
    finished_at timestamptz,
    failed boolean NOT NULL DEFAULT false,
    CHECK (issued_at IS NULL OR provider_scope IS NOT NULL),
    CHECK (NOT failed OR finished_at IS NOT NULL)
);
CREATE UNIQUE INDEX storage_refresh_active ON storage_refreshes (source_id) WHERE finished_at IS NULL;

CREATE TABLE storage_batches (
    id uuid PRIMARY KEY REFERENCES storage_backend_operations (id),
    dataset_id uuid NOT NULL REFERENCES storage_datasets (id),
    target_dataset_id uint64 NOT NULL CHECK (target_dataset_id > 0),
    target_creation_generation bigint NOT NULL CHECK (target_creation_generation > 0),
    assignment_first uint64,
    assignment_count integer CHECK (assignment_count > 0),
    CHECK ((assignment_first IS NULL) = (assignment_count IS NULL)),
    CHECK (assignment_first + assignment_count - 1 <= 18446744073709551615::numeric)
);
CREATE INDEX storage_batches_dataset ON storage_batches (dataset_id);
CREATE INDEX storage_batches_assignments ON storage_batches USING gist (
    numrange(target_dataset_id, target_dataset_id, '[]'),
    numrange(assignment_first, assignment_first + assignment_count, '[)')
) WHERE assignment_first IS NOT NULL;

CREATE TABLE storage_batch_entries (
    batch_id uuid NOT NULL REFERENCES storage_batches (id),
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    placement_id uuid NOT NULL,
    piece_cid bytea NOT NULL,
    PRIMARY KEY (batch_id, entry_index),
    UNIQUE (batch_id, piece_cid),
    UNIQUE (batch_id, placement_id),
    UNIQUE (placement_id),
    FOREIGN KEY (placement_id, piece_cid) REFERENCES storage_placements (id, piece_cid)
);
CREATE INDEX storage_batch_entries_piece ON storage_batch_entries (piece_cid);

-- A slot only selects where to append next. Existing batches remain attached
-- to the exact creation that authorized them, even after the slot changes.
CREATE VIEW storage_applicable_batches AS
SELECT b.*
FROM storage_batches b
JOIN storage_datasets d ON d.id = b.dataset_id
WHERE d.ready_for_additions AND d.assigned_dataset_id = b.target_dataset_id
    AND d.confirmation_generation = b.target_creation_generation;

-- The ordered intent and one contiguous assignment recover exact membership;
-- no per-piece backend outcome is written.
CREATE VIEW storage_established_placements AS
SELECT p.id, e.piece_cid, p.provider_id, b.target_dataset_id AS dataset_id,
    b.assignment_first + e.entry_index AS piece_id
FROM storage_batch_entries e
JOIN storage_placements p ON p.id = e.placement_id AND p.piece_cid = e.piece_cid
JOIN storage_applicable_batches b ON b.id = e.batch_id
JOIN storage_backend_operations op ON op.id = b.id
WHERE op.effect_tx_hash IS NOT NULL AND e.entry_index < b.assignment_count;

CREATE VIEW storage_planned_placements AS
SELECT p.id, p.piece_cid, p.provider_id
FROM storage_placements p
LEFT JOIN storage_staged_sources s ON s.id = p.source_id
LEFT JOIN storage_batch_entries e ON e.placement_id = p.id
LEFT JOIN storage_dataset_slots slot ON slot.provider_id = p.provider_id
LEFT JOIN storage_applicable_batches b ON b.id = e.batch_id
LEFT JOIN storage_backend_operations op ON op.id = e.batch_id
LEFT JOIN storage_datasets d ON d.id = slot.current_id
LEFT JOIN storage_backend_operations creation ON creation.id = slot.current_id
WHERE CASE
    WHEN e.batch_id IS NULL THEN
        p.plan_until > statement_timestamp() AND coalesce(slot.retry_after <= statement_timestamp(), true)
        AND (creation.id IS NULL OR d.ready_for_additions OR creation.plan_until > statement_timestamp())
        AND (p.state = 'waiting' OR
            p.state = 'ready' AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp())
    ELSE op.abandoned_at IS NULL AND op.effect_tx_hash IS NULL AND op.plan_until > statement_timestamp()
        AND slot.current_id = b.dataset_id
        AND (op.issued_at IS NOT NULL OR s.unavailable_at IS NULL AND s.retained_until > statement_timestamp())
END;

CREATE VIEW storage_batch_ready_placements AS
SELECT p.id, p.provider_id, p.piece_cid, p.commit_by, s.retained_until,
    substring(p.piece_cid FROM octet_length(p.piece_cid) - 31) AS commitment_root
FROM storage_placements p JOIN storage_staged_sources s ON s.id = p.source_id
WHERE p.state = 'ready' AND p.plan_until > statement_timestamp() AND s.unavailable_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM storage_established_placements x WHERE x.piece_cid = p.piece_cid AND x.provider_id = p.provider_id)
    AND EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = p.piece_cid AND i.protect);

CREATE TABLE storage_io (
    id uuid PRIMARY KEY,
    kind text NOT NULL CHECK (kind IN ('pull', 'refresh', 'backend')),
    format smallint NOT NULL DEFAULT 1 CHECK (format > 0),
    due_at timestamptz DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED
);
CREATE INDEX storage_io_due ON storage_io (claim_at, id) WHERE format = 1 AND claim_at IS NOT NULL;
