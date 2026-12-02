CREATE TABLE storage_backend_binding (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    payer text NOT NULL CHECK (payer <> '')
);
CREATE TRIGGER immutable_storage_backend_binding BEFORE UPDATE OR DELETE ON storage_backend_binding
    FOR EACH ROW EXECUTE FUNCTION reject_pinned_identity_change();

CREATE TABLE piece_work (
    piece_cid bytea NOT NULL CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    required_profile text NOT NULL CHECK (required_profile <> ''),
    plan_after timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (piece_cid, required_profile)
);
CREATE INDEX piece_work_due ON piece_work (plan_after, piece_cid, required_profile);

CREATE TABLE storage_staged_sources (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    access_mode text NOT NULL DEFAULT 'public' CHECK (access_mode IN ('public', 'restricted')),
    access_scope text NOT NULL DEFAULT '',
    reference text NOT NULL, -- Empty identifies a source by provider and PieceCID.
    retrieval_url text NOT NULL CHECK (retrieval_url <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
    unavailable_at timestamptz,
    staged_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK ((access_mode = 'public') = (access_scope = '')),
    UNIQUE (piece_cid, provider_id, reference, access_mode, access_scope),
    UNIQUE (id, piece_cid)
);
CREATE INDEX staged_sources_by_retention ON storage_staged_sources (retained_until)
    WHERE unavailable_at IS NULL AND access_mode = 'public';

CREATE TABLE storage_datasets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    profile text NOT NULL CHECK (profile <> ''),
    payee text NOT NULL CHECK (payee <> ''),
    assigned_dataset_id uint64 NOT NULL CHECK (assigned_dataset_id > 0),
    client_dataset_id uint256 NOT NULL,
    creation_tx_hash text NOT NULL CHECK (creation_tx_hash <> ''),
    creation_block_hash text NOT NULL CHECK (creation_block_hash <> ''),
    creation_block_number uint64 NOT NULL,
    access_mode text NOT NULL DEFAULT 'public' CHECK (access_mode IN ('public', 'restricted')),
    access_scope text NOT NULL DEFAULT '',
    eligible boolean NOT NULL DEFAULT true,
    lost_at timestamptz,
    last_selected_at timestamptz,
    accepts_additions boolean GENERATED ALWAYS AS (
        eligible AND lost_at IS NULL AND access_mode = 'public'
    ) STORED NOT NULL,
    CHECK (lost_at IS NULL OR NOT eligible),
    CHECK ((access_mode = 'public') = (access_scope = '')),
    UNIQUE (assigned_dataset_id, creation_tx_hash, creation_block_hash)
);
-- Batches inherit their exact destination and required profile from this registration.
CREATE TRIGGER immutable_storage_dataset_identity BEFORE UPDATE OF
    id, provider_id, profile, payee, assigned_dataset_id, client_dataset_id,
    creation_tx_hash, creation_block_hash, creation_block_number ON storage_datasets
    FOR EACH ROW EXECUTE FUNCTION reject_pinned_identity_change();
CREATE UNIQUE INDEX storage_live_dataset_ids ON storage_datasets (assigned_dataset_id) WHERE lost_at IS NULL;
CREATE INDEX storage_destination_pool ON storage_datasets (provider_id, profile, payee, last_selected_at, id)
    WHERE accepts_additions;

CREATE VIEW storage_eligible_destinations AS
SELECT DISTINCT provider_id, profile, payee
FROM storage_datasets WHERE accepts_additions;

CREATE TABLE storage_refreshes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id uuid NOT NULL REFERENCES storage_staged_sources (id),
    retain_until timestamptz NOT NULL,
    issued_at timestamptz,
    finished_at timestamptz
);
CREATE UNIQUE INDEX storage_refresh_active ON storage_refreshes (source_id) WHERE finished_at IS NULL;

CREATE TABLE storage_batches (
    id uuid PRIMARY KEY,
    dataset_id uuid NOT NULL REFERENCES storage_datasets (id),
    nonce uint64 NOT NULL CHECK (nonce > 0),
    prepared bytea CHECK (octet_length(prepared) > 0),
    plan_until timestamptz NOT NULL,
    issued_at timestamptz,
    status_hash text CHECK (status_hash IS NULL OR (status_hash <> '' AND issued_at IS NOT NULL)),
    abandoned_at timestamptz,
    retry_after timestamptz CHECK (retry_after IS NULL OR abandoned_at IS NOT NULL),
    track_until timestamptz CHECK (track_until IS NULL OR (status_hash IS NOT NULL AND abandoned_at IS NOT NULL)),
    effect_tx_hash text CHECK (effect_tx_hash IS NULL OR (effect_tx_hash <> '' AND status_hash IS NOT NULL)),
    audit_after timestamptz,
    status_disagrees boolean NOT NULL DEFAULT false CHECK (NOT status_disagrees OR effect_tx_hash IS NOT NULL),
    assignment_first uint64,
    assignment_count integer CHECK (assignment_count BETWEEN 1 AND 32),
    CHECK ((issued_at IS NULL) = (prepared IS NULL)),
    CHECK (audit_after IS NULL OR effect_tx_hash IS NOT NULL),
    CHECK ((effect_tx_hash IS NULL) = (assignment_first IS NULL)),
    CHECK ((assignment_first IS NULL) = (assignment_count IS NULL)),
    CHECK (assignment_first + assignment_count - 1 <= 18446744073709551615::numeric)
);
CREATE INDEX storage_batches_dataset ON storage_batches (dataset_id);
CREATE INDEX storage_batches_active ON storage_batches (dataset_id, plan_until)
    WHERE abandoned_at IS NULL AND effect_tx_hash IS NULL;
CREATE INDEX storage_batches_assignments ON storage_batches (dataset_id, assignment_first)
    WHERE assignment_first IS NOT NULL;

CREATE TABLE storage_batch_entries (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_id uuid NOT NULL REFERENCES storage_batches (id),
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    piece_cid bytea NOT NULL,
    source_id uuid NOT NULL,
    UNIQUE (batch_id, entry_index),
    UNIQUE (batch_id, piece_cid),
    UNIQUE (id, piece_cid),
    FOREIGN KEY (source_id, piece_cid) REFERENCES storage_staged_sources (id, piece_cid)
);
CREATE INDEX storage_batch_entries_piece ON storage_batch_entries (piece_cid, batch_id);

CREATE TABLE storage_transfers (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL,
    required_profile text NOT NULL,
    provider_id text NOT NULL CHECK (provider_id <> ''),
    source_id uuid,
    source_entry_id uuid,
    source_url text NOT NULL CHECK (source_url <> ''),
    plan_until timestamptz NOT NULL,
    issued_at timestamptz,
    finished_at timestamptz,
    failed boolean NOT NULL DEFAULT false,
    FOREIGN KEY (piece_cid, required_profile) REFERENCES piece_work (piece_cid, required_profile),
    FOREIGN KEY (source_id, piece_cid) REFERENCES storage_staged_sources (id, piece_cid),
    FOREIGN KEY (source_entry_id, piece_cid) REFERENCES storage_batch_entries (id, piece_cid),
    CHECK (num_nonnulls(source_id, source_entry_id) = 1),
    CHECK (NOT failed OR (issued_at IS NOT NULL AND finished_at IS NOT NULL))
);
CREATE INDEX storage_transfers_active ON storage_transfers (piece_cid, required_profile, plan_until)
    WHERE finished_at IS NULL;
CREATE INDEX storage_transfers_failed ON storage_transfers (piece_cid, required_profile, provider_id, finished_at)
    WHERE failed;

-- Eligibility for new work is separate from ongoing validity of the exact destination.
-- The ordered entries and one contiguous assignment recover exact membership;
-- no per-piece backend outcome is written.
CREATE VIEW storage_established_placements AS
SELECT e.id, e.batch_id, e.entry_index, e.piece_cid, d.profile AS required_profile, d.provider_id,
    d.assigned_dataset_id AS dataset_id, b.assignment_first + e.entry_index AS piece_id, d.access_mode, d.access_scope
FROM storage_batch_entries e
JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id
WHERE d.lost_at IS NULL AND e.entry_index < b.assignment_count;

CREATE VIEW storage_planned_placements AS
SELECT t.piece_cid, t.required_profile, t.provider_id
FROM storage_transfers t
WHERE t.finished_at IS NULL AND t.plan_until > statement_timestamp() AND EXISTS (
    SELECT 1 FROM storage_eligible_destinations d
    WHERE (d.provider_id, d.profile) = (t.provider_id, t.required_profile))
UNION ALL
SELECT e.piece_cid, d.profile AS required_profile, d.provider_id
FROM storage_batch_entries e
JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id
JOIN storage_staged_sources s ON s.id = e.source_id
WHERE d.lost_at IS NULL AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL AND b.plan_until > statement_timestamp()
    AND (b.issued_at IS NOT NULL OR (s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
        AND s.provider_id = d.provider_id AND s.access_mode = 'public' AND d.accepts_additions));

CREATE VIEW storage_coverage AS
SELECT piece_cid, required_profile, provider_id, bool_or(established) AS established
FROM (
    SELECT piece_cid, required_profile, provider_id, true AS established FROM storage_established_placements
    UNION ALL
    SELECT piece_cid, required_profile, provider_id, false AS established FROM storage_planned_placements
) AS coverage
GROUP BY piece_cid, required_profile, provider_id;

CREATE VIEW storage_batch_cooldowns AS
SELECT e.piece_cid, d.profile AS required_profile, d.provider_id
FROM storage_batch_entries e JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id
WHERE b.effect_tx_hash IS NULL AND (b.issued_at IS NOT NULL OR d.accepts_additions)
    AND (b.retry_after > statement_timestamp() OR b.abandoned_at IS NULL AND
         b.plan_until + interval '1 minute' > statement_timestamp());

-- Staging is a source, not a reservation. The coverage and destination checks
-- used to find candidates are repeated under the piece, dataset and source locks.
CREATE VIEW storage_batch_ready AS
SELECT s.id, s.piece_cid, d.provider_id, d.payee, d.profile AS required_profile, s.retained_until, coverage.covered,
    LEAST(s.retained_until - interval '1 minute', s.staged_at +
        CASE coverage.established WHEN 0 THEN interval '0 seconds' WHEN 1 THEN interval '5 seconds'
            ELSE interval '20 seconds' END) AS commit_by,
    substring(s.piece_cid FROM octet_length(s.piece_cid) - 31) AS commitment_root
FROM storage_staged_sources s JOIN storage_eligible_destinations d USING (provider_id)
CROSS JOIN LATERAL (
    SELECT count(*) AS covered, count(*) FILTER (WHERE c.established) AS established,
        coalesce(bool_or(c.provider_id = d.provider_id), false) AS already_covered
    FROM storage_coverage c
    WHERE (c.piece_cid, c.required_profile) = (s.piece_cid, d.profile)
) coverage
WHERE NOT coverage.already_covered AND s.unavailable_at IS NULL AND s.access_mode = 'public'
    AND s.retained_until > statement_timestamp()
    AND NOT EXISTS (SELECT 1 FROM storage_batch_cooldowns b
        WHERE (b.piece_cid, b.required_profile, b.provider_id) = (s.piece_cid, d.profile, d.provider_id))
    AND EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE (demand.piece_cid, demand.required_profile) = (s.piece_cid, d.profile));

CREATE TABLE storage_io (
    id uuid PRIMARY KEY,
    kind text NOT NULL CHECK (kind IN ('pull', 'refresh', 'backend')),
    due_at timestamptz DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED
);
CREATE INDEX storage_io_due ON storage_io (claim_at, id) WHERE claim_at IS NOT NULL;
