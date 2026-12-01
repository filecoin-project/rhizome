CREATE DOMAIN uint64 AS numeric(20, 0)
    CHECK (VALUE BETWEEN 0 AND 18446744073709551615);

CREATE DOMAIN uint256 AS numeric(78, 0)
    CHECK (VALUE BETWEEN 0 AND
      115792089237316195423570985008687907853269984665640564039457584007913129639935);

-- A reserved nonce must leave room for the next nonce floor.
CREATE DOMAIN assignable_sender_nonce AS uint64
    CHECK (VALUE < 18446744073709551615);

CREATE TABLE senders (
    chain_id uint256 NOT NULL,
    sender text NOT NULL,
    -- Protect against a chain observation made before another claim finished.
    next_nonce uint64,
    -- A reservation survives lease loss, signing and ambiguous submission.
    holder_kind text CHECK (holder_kind IN ('admission', 'proof')),
    holder_id uuid,
    PRIMARY KEY (chain_id, sender),
    CHECK ((holder_kind IS NULL) = (holder_id IS NULL))
);

CREATE TABLE client_uploads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client text NOT NULL,
    chain_id uint256 NOT NULL,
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
    UNIQUE (client, id)
);

CREATE TABLE client_admissions (
    id uuid PRIMARY KEY,
    transaction_request_id uuid NOT NULL UNIQUE,
    client text NOT NULL,
    chain_id uint256 NOT NULL,
    fwss text NOT NULL,
    payer text NOT NULL,
    add_nonce uint256 NOT NULL,
    create_nonce uint256,
    client_dataset_id uint256 NOT NULL,
    dataset_id uint256,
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
    UNIQUE (id, client),
    UNIQUE (id, chain_id),
    CHECK ((dataset_id IS NULL) = (create_nonce IS NOT NULL)),
    CHECK (create_nonce IS NULL OR (create_nonce = client_dataset_id AND create_nonce <> add_nonce))
);

CREATE TABLE client_entries (
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    client text NOT NULL,
    upload_id uuid NOT NULL,
    piece_cid text NOT NULL CHECK (piece_cid <> ''),
    observed_at timestamptz NOT NULL,
    retained_until timestamptz NOT NULL CHECK (retained_until > observed_at),
    witness_ready boolean NOT NULL CHECK (witness_ready),
    service_requested boolean NOT NULL DEFAULT true,
    PRIMARY KEY (admission_id, entry_index),
    FOREIGN KEY (admission_id, client) REFERENCES client_admissions (id, client),
    CONSTRAINT entries_upload_fk FOREIGN KEY (client, upload_id) REFERENCES client_uploads (client, id)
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
    dataset_id uint256 NOT NULL,
    block_hash text NOT NULL,
    PRIMARY KEY (admission_id, inclusion_revision)
);

ALTER TABLE client_admissions ADD FOREIGN KEY (id, current_inclusion_revision)
    REFERENCES client_inclusions (admission_id, inclusion_revision);

CREATE TABLE client_memberships (
    chain_id uint256 NOT NULL,
    dataset_id uint256 NOT NULL,
    piece_id uint256 NOT NULL,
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
    chain_id uint256 PRIMARY KEY,
    branch bigint NOT NULL DEFAULT 1 CHECK (branch > 0)
);

CREATE TABLE tx_requests (
    id uuid PRIMARY KEY,
    caller_module text NOT NULL,
    caller_operation_id uuid NOT NULL,
    wake_key uuid NOT NULL,
    chain_id uint256 NOT NULL REFERENCES chain_reconciliation_basis (chain_id),
    sender text NOT NULL,
    target text NOT NULL,
    value uint256 NOT NULL,
    gas_limit uint64 NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    expected_entry_count integer NOT NULL CHECK (expected_entry_count > 0),
    expected_dataset_id uint256,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'accepted' CHECK (state IN ('accepted', 'signed', 'submitted', 'confirmed', 'reverted')),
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
    CHECK ((state IN ('confirmed', 'reverted')) = (receipt_block_hash IS NOT NULL)),
    CHECK ((state = 'confirmed') = (inclusion_revision IS NOT NULL)),
    CHECK (receipt_block_hash IS NULL OR validated_branch IS NOT NULL)
);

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
    attempt_number integer NOT NULL CHECK (attempt_number > 0),
    chain_id uint256 NOT NULL,
    signed_hash text NOT NULL,
    signed_bytes bytea NOT NULL CHECK (octet_length(signed_bytes) > 0),
    PRIMARY KEY (request_id, attempt_number),
    UNIQUE (chain_id, signed_hash),
    FOREIGN KEY (request_id, chain_id) REFERENCES tx_requests (id, chain_id)
);

CREATE TABLE tx_fwss_nonce_claims (
    chain_id uint256 NOT NULL,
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
    request_id uuid NOT NULL REFERENCES tx_requests (id),
    block_hash text NOT NULL,
    block_number uint64 NOT NULL,
    success boolean NOT NULL,
    dataset_id uint256,
    piece_ids text[] NOT NULL,
    raw bytea,
    PRIMARY KEY (request_id, block_hash),
    CONSTRAINT receipts_outcome_ids_check CHECK (
        success = (dataset_id IS NOT NULL) AND success = (cardinality(piece_ids) > 0)
    )
);

ALTER TABLE tx_requests ADD FOREIGN KEY (id, receipt_block_hash)
    REFERENCES tx_receipts (request_id, block_hash);

CREATE TABLE fulfillment_leases (
    scope text PRIMARY KEY CHECK (scope <> ''),
    generation bigint NOT NULL CHECK (generation > 0),
    lease_until timestamptz NOT NULL
);

CREATE TABLE fulfillment_records (
    scope text NOT NULL REFERENCES fulfillment_leases (scope),
    key text COLLATE "C" NOT NULL CHECK (key <> ''),
    revision bigint NOT NULL CHECK (revision > 0),
    value bytea NOT NULL,
    PRIMARY KEY (scope, key)
);

CREATE TABLE fulfillment_proofs (
    id uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    scope text NOT NULL REFERENCES fulfillment_leases (scope),
    key text NOT NULL CHECK (key <> ''),
    chain_id uint256 NOT NULL,
    sender text NOT NULL,
    target text NOT NULL,
    value uint256 NOT NULL,
    gas_limit uint64 NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    expected bytea NOT NULL,
    sender_nonce assignable_sender_nonce,
    signed_hash text,
    signed_bytes bytea,
    broadcast boolean NOT NULL DEFAULT false,
    cancellation_hash text UNIQUE,
    cancellation_bytes bytea,
    receipt_tx_hash text,
    receipt_block_hash text,
    canceled boolean NOT NULL DEFAULT false,
    PRIMARY KEY (scope, key),
    FOREIGN KEY (chain_id, sender) REFERENCES senders (chain_id, sender),
    CHECK ((signed_hash IS NULL) = (signed_bytes IS NULL)),
    CHECK (signed_bytes IS NULL OR (octet_length(signed_bytes) > 0 AND sender_nonce IS NOT NULL)),
    CHECK (NOT broadcast OR (signed_hash IS NOT NULL AND NOT canceled)),
    CHECK ((cancellation_hash IS NULL) = (cancellation_bytes IS NULL)),
    CHECK (cancellation_bytes IS NULL OR (broadcast AND octet_length(cancellation_bytes) > 0 AND cancellation_hash <> signed_hash)),
    CHECK ((receipt_tx_hash IS NULL) = (receipt_block_hash IS NULL)),
    CHECK (receipt_tx_hash IS NULL OR (broadcast AND
        (receipt_tx_hash = signed_hash OR receipt_tx_hash IS NOT DISTINCT FROM cancellation_hash)))
);

CREATE UNIQUE INDEX fulfillment_escaped_nonce_assignments
    ON fulfillment_proofs (chain_id, sender, sender_nonce) WHERE broadcast;
CREATE UNIQUE INDEX fulfillment_escaped_hashes
    ON fulfillment_proofs (signed_hash) WHERE broadcast;

CREATE TABLE fulfillment_proof_receipts (
    proof_id uuid NOT NULL REFERENCES fulfillment_proofs (id),
    tx_hash text NOT NULL,
    block_hash text NOT NULL,
    block_number uint64 NOT NULL,
    success boolean NOT NULL,
    raw bytea,
    PRIMARY KEY (proof_id, tx_hash, block_hash)
);

ALTER TABLE fulfillment_proofs ADD FOREIGN KEY (id, receipt_tx_hash, receipt_block_hash)
    REFERENCES fulfillment_proof_receipts (proof_id, tx_hash, block_hash);

CREATE INDEX fulfillment_resolved_proofs
    ON fulfillment_proofs (scope, key) WHERE receipt_block_hash IS NOT NULL;
CREATE INDEX fulfillment_unresolved_proofs
    ON fulfillment_proofs (scope, chain_id, sender, sender_nonce)
    WHERE broadcast AND receipt_block_hash IS NULL;

CREATE TABLE schema_version (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    version integer NOT NULL CHECK (version > 0)
);

