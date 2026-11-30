CREATE TABLE rhizome_uploads (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client text NOT NULL,
    idempotency_key text,
    request_binding bytea NOT NULL,
    provider text NOT NULL,
    UNIQUE (client, idempotency_key),
    UNIQUE (client, id)
);

CREATE TABLE rhizome_senders (
    chain_id numeric(78, 0) NOT NULL,
    sender text NOT NULL,
    -- The floor protects against a chain nonce observation made before another
    -- claim finished. Older signed transactions remain available after a reorg.
    next_nonce numeric(20, 0),
    PRIMARY KEY (chain_id, sender)
);

CREATE TABLE rhizome_admissions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    client text NOT NULL,
    client_dataset_id numeric(78, 0) NOT NULL,
    routed_dataset_id numeric(78, 0),
    binding bytea NOT NULL CHECK (octet_length(binding) > 0),
    preflight_block_hash text NOT NULL,
    preflight_block_number numeric(20, 0) NOT NULL CHECK (preflight_block_number >= 0),
    entry_count integer NOT NULL CHECK (entry_count > 0),
    chain_id numeric(78, 0) NOT NULL,
    sender text NOT NULL,
    target text NOT NULL,
    value numeric(78, 0) NOT NULL,
    gas_limit numeric(20, 0) NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'accepted' CHECK (state IN ('accepted', 'signed', 'submitted', 'confirmed', 'reverted')),
    sender_nonce numeric(20, 0),
    -- A reservation survives lease loss, signing, and ambiguous submission.
    -- Only an attributed receipt consumes it.
    reserved boolean NOT NULL DEFAULT false,
    signed_hash text UNIQUE,
    signed_bytes bytea,
    receipt_block_hash text,
    format smallint NOT NULL DEFAULT 1,
    due_at timestamptz DEFAULT clock_timestamp(),
    lease_until timestamptz,
    generation bigint NOT NULL DEFAULT 0,
    claim_at timestamptz GENERATED ALWAYS AS (coalesce(lease_until, due_at)) STORED,
    UNIQUE (id, client),
    FOREIGN KEY (chain_id, sender) REFERENCES rhizome_senders (chain_id, sender),
    CHECK (NOT reserved OR sender_nonce IS NOT NULL),
    CHECK ((signed_hash IS NULL) = (signed_bytes IS NULL)),
    CHECK (signed_bytes IS NULL OR (octet_length(signed_bytes) > 0 AND sender_nonce IS NOT NULL)),
    CHECK ((state = 'accepted') = (signed_hash IS NULL)),
    CHECK ((state IN ('confirmed', 'reverted')) = (receipt_block_hash IS NOT NULL)),
    CHECK (receipt_block_hash IS NULL OR NOT reserved)
);

CREATE UNIQUE INDEX rhizome_one_sender_reservation
    ON rhizome_admissions (chain_id, sender) WHERE reserved;
CREATE UNIQUE INDEX rhizome_sender_nonce_assignments
    ON rhizome_admissions (chain_id, sender, sender_nonce) WHERE sender_nonce IS NOT NULL;
CREATE INDEX rhizome_due_admissions ON rhizome_admissions (claim_at, created_at, id)
    WHERE format = 1 AND claim_at IS NOT NULL;
CREATE INDEX rhizome_due_unsettled ON rhizome_admissions (claim_at)
    WHERE format = 1 AND claim_at IS NOT NULL AND receipt_block_hash IS NULL;

CREATE TABLE rhizome_fwss_nonce_claims (
    chain_id numeric(78, 0) NOT NULL,
    fwss text NOT NULL,
    payer text NOT NULL,
    nonce numeric(78, 0) NOT NULL,
    admission_id uuid NOT NULL REFERENCES rhizome_admissions (id),
    role text NOT NULL CHECK (role IN ('add', 'create')),
    PRIMARY KEY (chain_id, fwss, payer, nonce),
    UNIQUE (admission_id, role)
);

CREATE TABLE rhizome_entries (
    admission_id uuid NOT NULL,
    entry_index integer NOT NULL CHECK (entry_index >= 0),
    client text NOT NULL,
    upload_id uuid NOT NULL,
    piece_cid text NOT NULL CHECK (piece_cid <> ''),
    PRIMARY KEY (admission_id, entry_index),
    FOREIGN KEY (admission_id, client) REFERENCES rhizome_admissions (id, client),
    CONSTRAINT rhizome_entries_upload_fk FOREIGN KEY (client, upload_id) REFERENCES rhizome_uploads (client, id)
);

CREATE TABLE rhizome_receipts (
    admission_id uuid NOT NULL REFERENCES rhizome_admissions (id),
    block_hash text NOT NULL,
    block_number numeric(20, 0) NOT NULL CHECK (block_number >= 0),
    success boolean NOT NULL,
    dataset_id numeric(78, 0),
    piece_ids text[] NOT NULL,
    raw bytea,
    PRIMARY KEY (admission_id, block_hash),
    CHECK (success = (dataset_id IS NOT NULL AND cardinality(piece_ids) > 0))
);

ALTER TABLE rhizome_admissions ADD FOREIGN KEY (id, receipt_block_hash)
    REFERENCES rhizome_receipts (admission_id, block_hash);
