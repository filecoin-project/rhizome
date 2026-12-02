CREATE DOMAIN uint64 AS numeric(20, 0)
    CHECK (VALUE BETWEEN 0 AND 18446744073709551615);

CREATE DOMAIN uint256 AS numeric(78, 0)
    CHECK (VALUE BETWEEN 0 AND
      115792089237316195423570985008687907853269984665640564039457584007913129639935);

-- A reserved nonce must leave room for the next nonce floor.
CREATE DOMAIN assignable_sender_nonce AS uint64
    CHECK (VALUE < 18446744073709551615);

CREATE TABLE senders (
    chain_id bigint NOT NULL,
    sender text NOT NULL,
    -- Protect against a chain observation made before another claim finished.
    next_nonce uint64,
    -- A reservation survives lease loss, signing and ambiguous submission.
    holder_id uuid,
    PRIMARY KEY (chain_id, sender)
);

CREATE TABLE client_uploads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client text NOT NULL,
    chain_id bigint NOT NULL,
    fwss text NOT NULL CHECK (fwss <> ''),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    service_url text NOT NULL CHECK (service_url <> ''),
    retrieval_url text NOT NULL CHECK (retrieval_url <> ''),
    creation_url text NOT NULL CHECK (creation_url <> ''),
    creation_deadline timestamptz NOT NULL,
    max_size uint64 NOT NULL CHECK (max_size > 0),
    piece_cid text CHECK (piece_cid <> ''),
    piece_size bigint CHECK (piece_size > 0),
    CHECK (piece_cid IS NULL OR piece_size IS NOT NULL),
    UNIQUE (client, id, chain_id, fwss)
);

CREATE TABLE client_admissions (
    id uuid PRIMARY KEY,
    transaction_request_id uuid NOT NULL UNIQUE,
    client text NOT NULL,
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    payer text NOT NULL,
    payee text NOT NULL CHECK (payee <> ''),
    add_nonce uint256 NOT NULL,
    create_nonce uint256,
    client_dataset_id uint256 NOT NULL,
    dataset_id uint64,
    binding bytea NOT NULL CHECK (octet_length(binding) > 0),
    preflight_block_hash text NOT NULL,
    preflight_block_number uint64 NOT NULL,
    backend_funding text NOT NULL CHECK (backend_funding IN ('unknown', 'sufficient')),
    backend_capacity text NOT NULL CHECK (backend_capacity IN ('unknown', 'sufficient')),
    entry_count integer NOT NULL CHECK (entry_count > 0),
    applied_outcome_revision bigint NOT NULL DEFAULT 0 CHECK (applied_outcome_revision >= 0),
    current_inclusion_revision bigint CHECK (current_inclusion_revision > 0),
    failed boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (id, client, chain_id, fwss),
    UNIQUE (id, chain_id),
    CHECK ((dataset_id IS NULL) = (create_nonce IS NOT NULL)),
    CHECK (create_nonce IS NULL OR (create_nonce = client_dataset_id AND create_nonce <> add_nonce))
);

CREATE TABLE client_entries (
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    client text NOT NULL,
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    upload_id uuid NOT NULL,
    piece_cid text NOT NULL CHECK (piece_cid <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
    witness_ready boolean NOT NULL CHECK (witness_ready),
    service_requested boolean NOT NULL DEFAULT true,
    PRIMARY KEY (admission_id, entry_index),
    FOREIGN KEY (admission_id, client, chain_id, fwss) REFERENCES client_admissions (id, client, chain_id, fwss),
    CONSTRAINT entries_upload_fk FOREIGN KEY (client, upload_id, chain_id, fwss)
        REFERENCES client_uploads (client, id, chain_id, fwss)
);

CREATE TABLE client_admission_work (
    admission_id uuid PRIMARY KEY REFERENCES client_admissions (id),
    due_at timestamptz
);
CREATE INDEX due_client_admission_work ON client_admission_work (due_at, admission_id)
    WHERE due_at IS NOT NULL;

CREATE TABLE client_inclusions (
    admission_id uuid NOT NULL REFERENCES client_admissions (id),
    inclusion_revision bigint NOT NULL CHECK (inclusion_revision > 0),
    dataset_id uint64 NOT NULL,
    block_hash text NOT NULL,
    PRIMARY KEY (admission_id, inclusion_revision)
);

ALTER TABLE client_admissions ADD FOREIGN KEY (id, current_inclusion_revision)
    REFERENCES client_inclusions (admission_id, inclusion_revision);

CREATE TABLE client_memberships (
    chain_id bigint NOT NULL,
    dataset_id uint64 NOT NULL,
    piece_id uint64 NOT NULL,
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL,
    inclusion_revision bigint NOT NULL,
    PRIMARY KEY (chain_id, dataset_id, piece_id),
    UNIQUE (admission_id, entry_index),
    FOREIGN KEY (admission_id, chain_id) REFERENCES client_admissions (id, chain_id),
    FOREIGN KEY (admission_id, entry_index) REFERENCES client_entries (admission_id, entry_index),
    FOREIGN KEY (admission_id, inclusion_revision) REFERENCES client_inclusions (admission_id, inclusion_revision)
);

CREATE TABLE chain_reconciliation_basis (
    chain_id bigint PRIMARY KEY,
    branch bigint NOT NULL DEFAULT 1 CHECK (branch > 0)
);

CREATE TABLE tx_requests (
    id uuid PRIMARY KEY,
    caller_module text NOT NULL,
    caller_scope text NOT NULL DEFAULT '',
    caller_operation_id uuid NOT NULL,
    wake_key uuid NOT NULL,
    chain_id bigint NOT NULL REFERENCES chain_reconciliation_basis (chain_id),
    sender text NOT NULL,
    target text NOT NULL,
    value uint256 NOT NULL,
    gas_limit uint64 NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    expected_entry_count integer NOT NULL CHECK (expected_entry_count >= 0),
    expected_dataset_id uint64,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'accepted'
        CHECK (state IN ('accepted', 'signed', 'submitted', 'confirmed', 'reverted', 'stopped', 'canceled')),
    sender_nonce assignable_sender_nonce,
    receipt_block_hash text,
    outcome_revision bigint NOT NULL DEFAULT 0 CHECK (outcome_revision >= 0),
    inclusion_revision bigint CHECK (inclusion_revision > 0),
    validated_branch bigint CHECK (validated_branch > 0),
    format smallint NOT NULL DEFAULT 1,
    due_at timestamptz DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED,
    UNIQUE (caller_module, caller_operation_id),
    UNIQUE (id, chain_id),
    FOREIGN KEY (chain_id, sender) REFERENCES senders (chain_id, sender),
    CHECK ((caller_module = 'proving') = (caller_scope <> '') AND
           (caller_module = 'proving') = (expected_entry_count = 0)),
    CHECK ((state IN ('confirmed', 'reverted', 'canceled')) = (receipt_block_hash IS NOT NULL)),
    CHECK (state <> 'stopped' OR sender_nonce IS NULL),
    CHECK ((state = 'confirmed') = (inclusion_revision IS NOT NULL)),
    CHECK (receipt_block_hash IS NULL OR validated_branch IS NOT NULL)
);
ALTER TABLE client_admissions ADD FOREIGN KEY (transaction_request_id, chain_id)
    REFERENCES tx_requests (id, chain_id) DEFERRABLE INITIALLY DEFERRED;


CREATE UNIQUE INDEX sender_nonce_assignments
    ON tx_requests (chain_id, sender, sender_nonce) WHERE sender_nonce IS NOT NULL;
CREATE INDEX due_transactions ON tx_requests (claim_at, created_at, id)
    WHERE format = 1 AND claim_at IS NOT NULL;
CREATE INDEX due_unsettled ON tx_requests (claim_at)
    WHERE format = 1 AND claim_at IS NOT NULL AND receipt_block_hash IS NULL;
CREATE INDEX tx_receipt_revalidation ON tx_requests (chain_id, validated_branch)
    WHERE format = 1 AND receipt_block_hash IS NOT NULL AND lease_until IS NULL;

CREATE TABLE tx_attempts (
    request_id uuid NOT NULL,
    attempt_number integer NOT NULL CHECK (attempt_number IN (1, 2)),
    chain_id bigint NOT NULL,
    signed_hash text NOT NULL,
    signed_bytes bytea NOT NULL CHECK (octet_length(signed_bytes) > 0),
    issued boolean NOT NULL DEFAULT false,
    PRIMARY KEY (request_id, attempt_number),
    UNIQUE (chain_id, signed_hash),
    FOREIGN KEY (request_id, chain_id) REFERENCES tx_requests (id, chain_id)
);

CREATE TABLE tx_fwss_nonce_claims (
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    payer text NOT NULL,
    nonce uint256 NOT NULL,
    owner_module text NOT NULL CHECK (owner_module <> ''),
    operation_id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('add', 'create')),
    authorization_digest bytea NOT NULL CHECK (octet_length(authorization_digest) = 32),
    PRIMARY KEY (chain_id, fwss, payer, nonce),
    UNIQUE (owner_module, operation_id, role)
);

CREATE TABLE tx_receipts (
    request_id uuid NOT NULL,
    attempt_number integer NOT NULL,
    block_hash text NOT NULL,
    block_number uint64 NOT NULL,
    success boolean NOT NULL,
    dataset_id uint64,
    piece_ids uint64[] NOT NULL CHECK (array_position(piece_ids, NULL) IS NULL),
    raw bytea,
    PRIMARY KEY (request_id, block_hash),
    FOREIGN KEY (request_id, attempt_number) REFERENCES tx_attempts (request_id, attempt_number),
    CONSTRAINT receipts_outcome_ids_check CHECK (
        (dataset_id IS NOT NULL) = (cardinality(piece_ids) > 0) AND (success OR dataset_id IS NULL)
    )
);

ALTER TABLE tx_requests ADD FOREIGN KEY (id, receipt_block_hash)
    REFERENCES tx_receipts (request_id, block_hash);

CREATE TABLE fulfillment_datasets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    scope text NOT NULL CHECK (scope <> ''),
    chain_id bigint NOT NULL,
    fwss text NOT NULL,
    dataset uint64 NOT NULL CHECK (dataset > 0),
    UNIQUE (scope, dataset),
    UNIQUE (id, scope),
    UNIQUE (id, chain_id)
);

CREATE TABLE fulfillment_dataset_work (
    id uuid PRIMARY KEY,
    -- Duplicated to make each deployment's due scan bounded without a domain lock.
    scope text NOT NULL,
    due_at timestamptz DEFAULT clock_timestamp(),
    FOREIGN KEY (id, scope) REFERENCES fulfillment_datasets (id, scope),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED
);
CREATE INDEX fulfillment_due_datasets ON fulfillment_dataset_work (scope, claim_at, id) WHERE claim_at IS NOT NULL;

CREATE TABLE fulfillment_actions (
    id uuid PRIMARY KEY,
    dataset_id uuid NOT NULL,
    chain_id bigint NOT NULL,
    semantic_key text NOT NULL,
    expected bytea NOT NULL,
    is_proof boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    resolved_at timestamptz,
    awaiting_outcome boolean NOT NULL DEFAULT true,
    applied_revision bigint NOT NULL DEFAULT 0 CHECK (applied_revision >= 0),
    applied_success boolean NOT NULL DEFAULT false,
    FOREIGN KEY (dataset_id, chain_id) REFERENCES fulfillment_datasets (id, chain_id),
    FOREIGN KEY (id, chain_id) REFERENCES tx_requests (id, chain_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE UNIQUE INDEX fulfillment_one_open_action ON fulfillment_actions (dataset_id) WHERE resolved_at IS NULL;
CREATE INDEX fulfillment_outstanding_actions ON fulfillment_actions (dataset_id) WHERE awaiting_outcome;
CREATE INDEX fulfillment_applied_proofs ON fulfillment_actions (dataset_id, created_at DESC, id)
    WHERE is_proof AND applied_success;

-- Register one hint per changed request: a dataset wake may cover many actions.
-- This has no action FK so publication takes neither the dataset nor action lock.
CREATE TABLE fulfillment_outcome_hints (
    dataset_id uuid NOT NULL REFERENCES fulfillment_dataset_work (id),
    action_id uuid NOT NULL,
    PRIMARY KEY (dataset_id, action_id)
);

CREATE TABLE schema_version (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    version integer NOT NULL CHECK (version > 0)
);

