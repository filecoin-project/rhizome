CREATE TABLE storage_backend_binding (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    verifier text NOT NULL,
    filecoin_pay text NOT NULL,
    payer text NOT NULL,
    FOREIGN KEY (chain_id, fwss, verifier, filecoin_pay)
        REFERENCES chain_networks (chain_id, fwss, verifier, filecoin_pay)
);
CREATE TRIGGER immutable_storage_backend_binding BEFORE UPDATE OR DELETE ON storage_backend_binding
    FOR EACH ROW EXECUTE FUNCTION reject_chain_registry_change();

CREATE TABLE piece_work (
    piece_cid bytea NOT NULL CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    required_profile text NOT NULL CHECK (required_profile <> ''),
    plan_after timestamptz DEFAULT clock_timestamp(),
    PRIMARY KEY (piece_cid, required_profile)
);
CREATE INDEX piece_work_due ON piece_work (plan_after, piece_cid, required_profile) WHERE plan_after IS NOT NULL;

CREATE TABLE storage_staged_sources (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    provider_scope text NOT NULL CHECK (provider_scope <> ''),
    access_mode text NOT NULL DEFAULT 'public' CHECK (access_mode IN ('public', 'restricted')),
    access_scope text NOT NULL DEFAULT '',
    reference text NOT NULL, -- Empty identifies a source by provider and PieceCID.
    retrieval_url text NOT NULL CHECK (retrieval_url <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
    unavailable_at timestamptz,
    wake_due boolean NOT NULL DEFAULT true,
    CHECK ((access_mode = 'public') = (access_scope = '')),
    UNIQUE (piece_cid, provider_id, provider_scope, reference, access_mode, access_scope),
    UNIQUE (id, piece_cid)
);
CREATE INDEX staged_sources_by_piece ON storage_staged_sources (piece_cid);
CREATE INDEX staged_source_wakes ON storage_staged_sources (id) WHERE wake_due;

CREATE TABLE storage_datasets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    provider_scope text NOT NULL CHECK (provider_scope <> ''),
    registry_id uint64 NOT NULL CHECK (registry_id > 0),
    profile text NOT NULL CHECK (profile <> ''),
    payer text NOT NULL CHECK (payer <> ''),
    payee text NOT NULL CHECK (payee <> ''),
    assigned_dataset_id uint64 NOT NULL CHECK (assigned_dataset_id > 0),
    client_dataset_id uint64 NOT NULL CHECK (client_dataset_id > 0),
    creation_tx_hash text NOT NULL CHECK (creation_tx_hash <> ''),
    creation_block_hash text NOT NULL CHECK (creation_block_hash <> ''),
    creation_block_number uint64 NOT NULL,
    access_mode text NOT NULL DEFAULT 'public' CHECK (access_mode IN ('public', 'restricted')),
    access_scope text NOT NULL DEFAULT '',
    eligible boolean NOT NULL DEFAULT true,
    last_disabled_at timestamptz,
    lost_at timestamptz,
    last_selected_at timestamptz,
    -- NULL excludes new work; a frozen batch must be newer than the last disable.
    new_work_after timestamptz GENERATED ALWAYS AS (
        CASE WHEN eligible AND lost_at IS NULL AND access_mode = 'public' AND access_scope = ''
            THEN coalesce(last_disabled_at, '-infinity'::timestamptz) END
    ) STORED,
    CHECK (lost_at IS NULL OR NOT eligible),
    CHECK ((access_mode = 'public') = (access_scope = '')),
    UNIQUE (assigned_dataset_id, creation_tx_hash, creation_block_hash),
    UNIQUE (id, assigned_dataset_id, profile)
);
CREATE UNIQUE INDEX storage_live_dataset_ids ON storage_datasets (assigned_dataset_id) WHERE lost_at IS NULL;
CREATE INDEX storage_destination_pool ON storage_datasets (provider_id, provider_scope, profile, last_selected_at, id)
    WHERE new_work_after IS NOT NULL;

CREATE VIEW storage_eligible_destinations AS
SELECT id, provider_id, provider_scope, registry_id, profile, last_selected_at
FROM storage_datasets WHERE new_work_after IS NOT NULL;

CREATE TABLE storage_placements (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL,
    required_profile text NOT NULL,
    provider_id text NOT NULL CHECK (provider_id <> ''),
    provider_scope text NOT NULL CHECK (provider_scope <> ''),
    registry_id uint64 NOT NULL CHECK (registry_id > 0),
    -- Pre-batch work only. Freezing consumes readiness; backend state is derived from the batch.
    state text CHECK (state IN ('waiting', 'ready', 'failed', 'canceled')),
    plan_until timestamptz CHECK ((state IS NULL) = (plan_until IS NULL)),
    source_id uuid,
    commit_by timestamptz,
    UNIQUE (id, piece_cid),
    FOREIGN KEY (piece_cid, required_profile) REFERENCES piece_work (piece_cid, required_profile),
    FOREIGN KEY (source_id, piece_cid) REFERENCES storage_staged_sources (id, piece_cid),
    CHECK (state <> 'ready' OR (source_id IS NOT NULL AND commit_by IS NOT NULL))
);
CREATE INDEX storage_placements_piece ON storage_placements (piece_cid, required_profile, registry_id);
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
    id uuid PRIMARY KEY,
    dataset_id uuid NOT NULL,
    target_dataset_id uint64 NOT NULL CHECK (target_dataset_id > 0),
    required_profile text NOT NULL,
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
    assignment_first uint64,
    assignment_count integer CHECK (assignment_count > 0),
    FOREIGN KEY (dataset_id, target_dataset_id, required_profile) REFERENCES storage_datasets (id, assigned_dataset_id, profile),
    CHECK (issued_at IS NULL OR prepared IS NOT NULL),
    CHECK (num_nonnulls(effect_block_hash, effect_block_number) IN (0, 2)),
    CHECK (effect_block_hash IS NULL OR effect_tx_hash IS NOT NULL),
    CHECK ((effect_tx_hash IS NULL) = (assignment_first IS NULL)),
    CHECK ((assignment_first IS NULL) = (assignment_count IS NULL)),
    CHECK (assignment_first + assignment_count - 1 <= 18446744073709551615::numeric)
);
CREATE INDEX storage_batches_dataset ON storage_batches (dataset_id);
CREATE INDEX storage_batches_active ON storage_batches (dataset_id, plan_until)
    WHERE abandoned_at IS NULL AND effect_tx_hash IS NULL;
CREATE INDEX storage_batches_assignments ON storage_batches USING gist (
    numrange(target_dataset_id, target_dataset_id, '[]'),
    numrange(assignment_first, assignment_first + assignment_count, '[)')
) WHERE assignment_first IS NOT NULL;

CREATE TABLE storage_batch_entries (
    batch_id uuid NOT NULL REFERENCES storage_batches (id),
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    placement_id uuid NOT NULL,
    piece_cid bytea NOT NULL,
    source_wake_due boolean NOT NULL DEFAULT false,
    PRIMARY KEY (batch_id, entry_index),
    UNIQUE (batch_id, piece_cid),
    UNIQUE (batch_id, placement_id),
    UNIQUE (placement_id),
    FOREIGN KEY (placement_id, piece_cid) REFERENCES storage_placements (id, piece_cid)
);
CREATE INDEX storage_batch_entries_piece ON storage_batch_entries (piece_cid);
CREATE INDEX committed_source_wakes ON storage_batch_entries (placement_id) WHERE source_wake_due;

-- Eligibility for new work is separate from ongoing validity of the exact destination.
-- The ordered intent and one contiguous assignment recover exact membership;
-- no per-piece backend outcome is written.
CREATE VIEW storage_established_placements AS
SELECT p.id, e.piece_cid, p.required_profile, p.provider_id, p.provider_scope, p.registry_id,
    b.target_dataset_id AS dataset_id, b.assignment_first + e.entry_index AS piece_id, d.access_mode, d.access_scope
FROM storage_batch_entries e
JOIN storage_placements p ON p.id = e.placement_id AND p.piece_cid = e.piece_cid
JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id
WHERE d.lost_at IS NULL AND e.entry_index < b.assignment_count;

CREATE VIEW storage_planned_placements AS
SELECT p.id, p.piece_cid, p.required_profile, p.provider_id, p.provider_scope, p.registry_id
FROM storage_placements p
LEFT JOIN storage_staged_sources s ON s.id = p.source_id
LEFT JOIN storage_batch_entries e ON e.placement_id = p.id
LEFT JOIN storage_batches b ON b.id = e.batch_id
LEFT JOIN storage_datasets target ON target.id = b.dataset_id
WHERE CASE
    WHEN e.batch_id IS NULL THEN
        p.plan_until > statement_timestamp() AND EXISTS (
            SELECT 1 FROM storage_eligible_destinations d WHERE (d.provider_id, d.provider_scope, d.registry_id, d.profile) =
                (p.provider_id, p.provider_scope, p.registry_id, p.required_profile))
        AND (p.state = 'waiting' OR
            p.state = 'ready' AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp())
    ELSE target.lost_at IS NULL AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL AND b.plan_until > statement_timestamp()
        AND (b.issued_at IS NOT NULL OR (s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
            AND b.frozen_at > target.new_work_after))
END;

CREATE VIEW storage_batch_ready_placements AS
SELECT p.id, p.provider_id, p.provider_scope, p.registry_id, p.piece_cid, p.required_profile, p.commit_by, s.retained_until,
    substring(p.piece_cid FROM octet_length(p.piece_cid) - 31) AS commitment_root
FROM storage_placements p JOIN storage_staged_sources s ON s.id = p.source_id
WHERE p.state = 'ready' AND p.plan_until > statement_timestamp() AND s.unavailable_at IS NULL
    AND s.provider_id = p.provider_id AND s.provider_scope = p.provider_scope AND s.access_mode = 'public'
    AND NOT EXISTS (SELECT 1 FROM storage_established_placements x WHERE x.piece_cid = p.piece_cid
        AND x.required_profile = p.required_profile AND x.registry_id = p.registry_id)
    AND EXISTS (SELECT 1 FROM client_protection_demand i WHERE i.piece_cid = p.piece_cid AND i.required_profile = p.required_profile);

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
