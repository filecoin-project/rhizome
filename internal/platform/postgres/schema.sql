CREATE DOMAIN uint64 AS numeric(20, 0)
    CHECK (VALUE BETWEEN 0 AND 18446744073709551615);

CREATE DOMAIN uint256 AS numeric(78, 0)
    CHECK (VALUE BETWEEN 0 AND
      115792089237316195423570985008687907853269984665640564039457584007913129639935);

-- An assigned nonce must leave room for its successor.
CREATE DOMAIN assignable_sender_nonce AS uint64
    CHECK (VALUE < 18446744073709551615);

CREATE TABLE senders (
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    sender text NOT NULL,
    PRIMARY KEY (chain_id, sender)
);

CREATE TABLE client_uploads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client text NOT NULL,
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    provider_id text NOT NULL CHECK (provider_id <> ''),
    creation_deadline timestamptz NOT NULL,
    max_size uint64 NOT NULL CHECK (max_size > 0),
    piece_cid text CHECK (piece_cid <> ''),
    piece_size bigint CHECK (piece_size > 0),
    CHECK (piece_cid IS NULL OR piece_size IS NOT NULL),
    UNIQUE (client, id, chain_id)
);

CREATE TABLE client_datasets (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    payer text NOT NULL CHECK (payer <> ''),
    payee text NOT NULL CHECK (payee <> ''),
    client_dataset_id uint256 NOT NULL,
    required_profile text NOT NULL CHECK (required_profile <> ''),
    UNIQUE (chain_id, payer, client_dataset_id),
    UNIQUE (id, chain_id)
);
CREATE TRIGGER immutable_client_datasets
    BEFORE UPDATE OF id, chain_id, payer, payee, client_dataset_id, required_profile ON client_datasets
    FOR EACH ROW EXECUTE FUNCTION reject_pinned_identity_change();

CREATE TABLE client_admissions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client_dataset_ref uuid NOT NULL,
    client text NOT NULL,
    chain_id bigint NOT NULL,
    add_nonce uint256 NOT NULL,
    create_nonce uint256,
    binding bytea NOT NULL CHECK (octet_length(binding) > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (id, client, chain_id),
    UNIQUE (id, chain_id),
    FOREIGN KEY (client_dataset_ref, chain_id) REFERENCES client_datasets (id, chain_id),
    CHECK (create_nonce IS NULL OR create_nonce <> add_nonce)
);
CREATE UNIQUE INDEX client_dataset_creation ON client_admissions (client_dataset_ref) WHERE create_nonce IS NOT NULL;
CREATE INDEX client_dataset_admissions ON client_admissions (client_dataset_ref);

CREATE TABLE client_entries (
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    client text NOT NULL,
    chain_id bigint NOT NULL,
    upload_id uuid NOT NULL,
    piece_cid bytea NOT NULL CHECK (octet_length(piece_cid) BETWEEN 39 AND 47),
    PRIMARY KEY (admission_id, entry_index),
    FOREIGN KEY (admission_id, client, chain_id) REFERENCES client_admissions (id, client, chain_id),
    CONSTRAINT entries_upload_fk FOREIGN KEY (client, upload_id, chain_id)
        REFERENCES client_uploads (client, id, chain_id)
);
CREATE INDEX client_entries_by_piece ON client_entries (piece_cid, admission_id);

CREATE TABLE tx_requests (
    id uuid PRIMARY KEY,
    caller_module text NOT NULL CHECK (caller_module IN ('client', 'proving')),
    wake_key uuid NOT NULL,
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    sender text NOT NULL,
    target text NOT NULL,
    value uint256 NOT NULL,
    gas_limit uint64 NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    expected_entry_count integer NOT NULL CHECK (expected_entry_count >= 0),
    expected_dataset_id uint64,
    -- Immutable execution precondition for an accepted Client append.
    append_creation_request_id uuid,
    append_creation_block uint64,
    append_creation_hash text CHECK (append_creation_hash <> ''),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'confirmed', 'reverted', 'stopped', 'canceled')),
    sender_nonce assignable_sender_nonce,
    receipt_block_hash text,
    receipt_block_number uint64,
    receipt_dataset_id uint64,
    receipt_first_piece_id uint64,
    validated_branch bigint CHECK (validated_branch > 0),
    receipt_finalized boolean NOT NULL DEFAULT false,
    due_at timestamptz DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED,
    UNIQUE (id, chain_id),
    FOREIGN KEY (chain_id, sender) REFERENCES senders (chain_id, sender),
    FOREIGN KEY (append_creation_request_id, chain_id) REFERENCES tx_requests (id, chain_id),
    CHECK (append_creation_request_id <> id),
    CHECK (num_nonnulls(append_creation_request_id, append_creation_block, append_creation_hash) =
        CASE WHEN caller_module = 'client' AND expected_dataset_id IS NOT NULL THEN 3 ELSE 0 END),
    CHECK ((caller_module = 'proving') = (expected_entry_count = 0)),
    CHECK ((state IN ('confirmed', 'reverted', 'canceled')) = (receipt_block_hash IS NOT NULL)),
    CHECK (state <> 'stopped' OR sender_nonce IS NULL),
    CHECK (num_nonnulls(receipt_block_hash, receipt_block_number, validated_branch) IN (0, 3)),
    CHECK (NOT receipt_finalized OR (receipt_block_hash IS NOT NULL AND claim_at IS NULL)),
    CHECK (num_nonnulls(receipt_dataset_id, receipt_first_piece_id) =
        CASE WHEN caller_module = 'client' AND state = 'confirmed' THEN 2 ELSE 0 END),
    CHECK (receipt_first_piece_id + expected_entry_count - 1 <= 18446744073709551615::numeric)
);
ALTER TABLE client_admissions ADD FOREIGN KEY (id, chain_id)
    REFERENCES tx_requests (id, chain_id) DEFERRABLE INITIALLY DEFERRED;


CREATE UNIQUE INDEX sender_nonce_assignments
    ON tx_requests (chain_id, sender, sender_nonce) WHERE sender_nonce IS NOT NULL;
CREATE INDEX sender_unsettled_prefix
    ON tx_requests (chain_id, sender, sender_nonce) WHERE sender_nonce IS NOT NULL AND NOT receipt_finalized;
CREATE INDEX due_transactions ON tx_requests (claim_at, created_at, id)
    WHERE claim_at IS NOT NULL;
CREATE INDEX due_unsettled ON tx_requests (claim_at)
    WHERE claim_at IS NOT NULL AND receipt_block_hash IS NULL;
CREATE INDEX tx_receipt_revalidation ON tx_requests (chain_id, validated_branch)
    WHERE receipt_block_hash IS NOT NULL AND NOT receipt_finalized AND lease_until IS NULL;
CREATE INDEX tx_client_creation_assigned_id ON tx_requests (chain_id, receipt_dataset_id, sender, target)
    WHERE caller_module = 'client' AND state = 'confirmed' AND expected_dataset_id IS NULL;
CREATE INDEX tx_proof_unresolved ON tx_requests (wake_key, (CASE WHEN receipt_block_hash IS NULL THEN 0 ELSE validated_branch END))
    WHERE caller_module = 'proving' AND state <> 'stopped' AND NOT receipt_finalized;

CREATE TABLE tx_attempts (
    request_id uuid NOT NULL,
    attempt_number integer NOT NULL CHECK (attempt_number IN (1, 2)),
    chain_id bigint NOT NULL,
    signed_hash text NOT NULL,
    signed_bytes bytea NOT NULL CHECK (octet_length(signed_bytes) > 0),
    PRIMARY KEY (request_id, attempt_number),
    UNIQUE (chain_id, signed_hash),
    FOREIGN KEY (request_id, chain_id) REFERENCES tx_requests (id, chain_id)
);

CREATE TABLE tx_fwss_nonce_claims (
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    payer text NOT NULL,
    nonce uint256 NOT NULL,
    owner_module text NOT NULL CHECK (owner_module <> ''),
    operation_id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('add', 'create')),
    PRIMARY KEY (chain_id, payer, nonce),
    UNIQUE (owner_module, operation_id, role)
);

-- Transaction management's current evidence, keyed by request ID. Keep the
-- raw receipt and state visible: no receipt, stopped and stale are distinct.
CREATE VIEW tx_request_evidence AS
SELECT t.*, b.fwss, b.branch,
       (t.receipt_finalized OR COALESCE(t.validated_branch = b.branch, false))::boolean AS receipt_applies
FROM tx_requests t JOIN chain_networks b ON b.chain_id = t.chain_id;

-- Use current transaction outcomes. A failure stops new repair work only
-- while its receipt applies; this read does not authorize removal.
CREATE VIEW client_protection_demand AS
SELECT a.id AS admission_id, e.piece_cid, d.required_profile
FROM client_entries e
JOIN client_admissions a ON a.id = e.admission_id
JOIN client_datasets d ON d.id = a.client_dataset_ref
JOIN tx_request_evidence t ON t.id = a.id
WHERE t.state <> 'stopped'
  AND NOT (t.state IN ('reverted', 'canceled') AND t.receipt_applies);

-- A single receipt owns the ordered assignment and its block. No copy of
-- either is applied on the Client side.
CREATE VIEW client_applicable_inclusions AS
SELECT t.id AS admission_id, t.chain_id, t.receipt_dataset_id AS dataset_id,
       t.receipt_block_hash AS block_hash, t.receipt_block_number AS block_number,
       attempt.signed_hash AS transaction_hash, t.receipt_first_piece_id AS first_piece_id,
       numrange(t.receipt_first_piece_id, t.receipt_first_piece_id + t.expected_entry_count, '[)') AS piece_range,
       t.append_creation_request_id, t.append_creation_block, t.append_creation_hash,
       t.expected_dataset_id, t.wake_key, t.fwss, t.sender, t.target
FROM tx_request_evidence t
JOIN tx_attempts attempt ON attempt.request_id = t.id AND attempt.attempt_number = 1
WHERE t.caller_module = 'client' AND t.state = 'confirmed' AND t.receipt_applies;

CREATE VIEW client_dataset_creations AS
SELECT a.client_dataset_ref AS id, i.chain_id, i.dataset_id, i.block_number AS creation_block,
       i.block_hash AS creation_hash, i.transaction_hash AS creation_tx,
       a.id AS creation_request_id, a.client, i.fwss, i.sender, i.target
FROM client_admissions a JOIN client_applicable_inclusions i ON i.admission_id = a.id
WHERE a.create_nonce IS NOT NULL AND i.expected_dataset_id IS NULL AND i.wake_key = a.client_dataset_ref;

CREATE TABLE proof_dataset_work (
    dataset_id uuid PRIMARY KEY,
    chain_id bigint NOT NULL,
    due_at timestamptz DEFAULT clock_timestamp(),
    FOREIGN KEY (dataset_id, chain_id) REFERENCES client_datasets (id, chain_id),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED
);
CREATE INDEX proof_due_datasets ON proof_dataset_work (chain_id, claim_at, dataset_id) WHERE claim_at IS NOT NULL;

CREATE TABLE proof_actions (
    id uuid PRIMARY KEY,
    dataset_id uuid NOT NULL,
    chain_id bigint NOT NULL,
    verifier_dataset_id uint64 NOT NULL CHECK (verifier_dataset_id > 0),
    creation_block_number uint64 NOT NULL,
    creation_block_hash text NOT NULL,
    creation_tx_hash text NOT NULL,
    expected bytea NOT NULL,
    is_proof boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY (dataset_id, chain_id) REFERENCES client_datasets (id, chain_id),
    FOREIGN KEY (id, chain_id) REFERENCES tx_requests (id, chain_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX proof_by_dataset ON proof_actions (dataset_id, created_at DESC, id) WHERE is_proof;

CREATE TABLE schema_version (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    version integer NOT NULL CHECK (version > 0)
);

