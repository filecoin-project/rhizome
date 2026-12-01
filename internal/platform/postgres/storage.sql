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
    provider_id text NOT NULL CHECK (provider_id <> ''),
    retrieval_url text NOT NULL CHECK (retrieval_url <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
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
    outcome_revision bigint NOT NULL DEFAULT 0 CHECK (outcome_revision >= 0),
    current_inclusion_revision bigint CHECK (current_inclusion_revision > 0),
    CHECK (current_inclusion_revision <= outcome_revision)
);

CREATE TABLE storage_datasets (
    id uuid PRIMARY KEY REFERENCES storage_backend_operations (id),
    provider_id text NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'accepting', 'closed', 'failed')),
    dataset_id uint64,
    UNIQUE (id, provider_id),
    CHECK ((state = 'accepting') = (dataset_id IS NOT NULL))
);

CREATE TABLE storage_dataset_slots (
    provider_id text PRIMARY KEY,
    current_id uuid,
    FOREIGN KEY (current_id, provider_id) REFERENCES storage_datasets (id, provider_id)
);

CREATE TABLE storage_placements (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    piece_cid bytea NOT NULL REFERENCES storage_pieces (piece_cid),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    state text NOT NULL CHECK (state IN ('waiting', 'ready', 'frozen', 'committed', 'superseded', 'failed', 'canceled')),
    source_id uuid,
    commit_by timestamptz,
    retrieval_url text CHECK (retrieval_url <> ''),
    UNIQUE (id, piece_cid),
    FOREIGN KEY (source_id, piece_cid) REFERENCES storage_staged_sources (id, piece_cid),
    CHECK (state NOT IN ('ready', 'frozen', 'committed', 'superseded') OR (source_id IS NOT NULL AND commit_by IS NOT NULL))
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
    result jsonb CHECK (jsonb_typeof(result) = 'object'),
    CHECK (num_nonnulls(source_id, source_placement_id) = 1),
    CHECK (result IS NULL OR finished_at IS NOT NULL),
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
    effective_deadline timestamptz,
    failed boolean NOT NULL DEFAULT false,
    CHECK (issued_at IS NULL OR provider_scope IS NOT NULL),
    CHECK (effective_deadline IS NULL OR (effective_deadline >= retain_until AND finished_at IS NOT NULL AND NOT failed)),
    CHECK (NOT failed OR finished_at IS NOT NULL)
);
CREATE UNIQUE INDEX storage_refresh_active ON storage_refreshes (source_id) WHERE finished_at IS NULL;

CREATE TABLE storage_batches (
    id uuid PRIMARY KEY REFERENCES storage_backend_operations (id),
    dataset_id uuid NOT NULL REFERENCES storage_datasets (id)
);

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

CREATE TABLE storage_backend_outcomes (
    operation_id uuid NOT NULL REFERENCES storage_backend_operations (id),
    revision bigint NOT NULL CHECK (revision > 0),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    observation jsonb NOT NULL CHECK (jsonb_typeof(observation) = 'object'),
    PRIMARY KEY (operation_id, revision)
);
ALTER TABLE storage_backend_operations ADD FOREIGN KEY (id, current_inclusion_revision)
    REFERENCES storage_backend_outcomes (operation_id, revision);

CREATE TABLE storage_placement_memberships (
    dataset_id uint64 NOT NULL,
    piece_id uint64 NOT NULL,
    placement_id uuid NOT NULL UNIQUE,
    batch_id uuid NOT NULL,
    inclusion_revision bigint NOT NULL,
    PRIMARY KEY (dataset_id, piece_id),
    FOREIGN KEY (batch_id, placement_id) REFERENCES storage_batch_entries (batch_id, placement_id),
    FOREIGN KEY (batch_id, inclusion_revision) REFERENCES storage_backend_outcomes (operation_id, revision)
);

CREATE TABLE storage_submissions (
    operation_id uuid NOT NULL REFERENCES storage_backend_operations (id),
    attempt bigint NOT NULL CHECK (attempt > 0),
    issued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    tx_hash text CHECK (tx_hash <> ''),
    PRIMARY KEY (operation_id, attempt)
);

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
