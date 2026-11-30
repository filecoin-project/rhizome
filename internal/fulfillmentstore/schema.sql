CREATE TABLE rhizome_fulfillment_leases (
    scope text PRIMARY KEY CHECK (scope <> ''),
    generation bigint NOT NULL CHECK (generation > 0),
    lease_until timestamptz NOT NULL
);

CREATE TABLE rhizome_fulfillment_records (
    scope text NOT NULL REFERENCES rhizome_fulfillment_leases (scope),
    key text COLLATE "C" NOT NULL CHECK (key <> ''),
    revision bigint NOT NULL CHECK (revision > 0),
    value bytea NOT NULL,
    PRIMARY KEY (scope, key)
);

CREATE TABLE rhizome_fulfillment_actions (
    scope text NOT NULL REFERENCES rhizome_fulfillment_leases (scope),
    key text NOT NULL CHECK (key <> ''),
    kind text NOT NULL CHECK (kind <> ''),
    request bytea NOT NULL,
    result bytea,
    PRIMARY KEY (scope, key)
);

CREATE TABLE rhizome_fulfillment_proofs (
    id uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    scope text NOT NULL REFERENCES rhizome_fulfillment_leases (scope),
    key text NOT NULL CHECK (key <> ''),
    chain_id numeric(78, 0) NOT NULL,
    sender text NOT NULL,
    target text NOT NULL,
    value numeric(78, 0) NOT NULL,
    gas_limit numeric(20, 0) NOT NULL CHECK (gas_limit > 0),
    calldata bytea NOT NULL CHECK (octet_length(calldata) > 0),
    expected bytea NOT NULL,
    sender_nonce numeric(20, 0) CHECK (sender_nonce >= 0 AND sender_nonce < 18446744073709551615),
    signed_hash text,
    signed_bytes bytea,
    broadcast boolean NOT NULL DEFAULT false,
    cancellation_hash text UNIQUE,
    cancellation_bytes bytea,
    receipt_tx_hash text,
    receipt_block_hash text,
    canceled boolean NOT NULL DEFAULT false,
    PRIMARY KEY (scope, key),
    FOREIGN KEY (chain_id, sender) REFERENCES rhizome_senders (chain_id, sender),
    CHECK ((signed_hash IS NULL) = (signed_bytes IS NULL)),
    CHECK (signed_bytes IS NULL OR (octet_length(signed_bytes) > 0 AND sender_nonce IS NOT NULL)),
    CHECK (NOT broadcast OR (signed_hash IS NOT NULL AND NOT canceled)),
    CHECK ((cancellation_hash IS NULL) = (cancellation_bytes IS NULL)),
    CHECK (cancellation_bytes IS NULL OR (broadcast AND octet_length(cancellation_bytes) > 0 AND cancellation_hash <> signed_hash)),
    CHECK ((receipt_tx_hash IS NULL) = (receipt_block_hash IS NULL)),
    CHECK (receipt_tx_hash IS NULL OR (broadcast AND
        (receipt_tx_hash = signed_hash OR receipt_tx_hash IS NOT DISTINCT FROM cancellation_hash)))
);

CREATE UNIQUE INDEX rhizome_fulfillment_escaped_nonce_assignments
    ON rhizome_fulfillment_proofs (chain_id, sender, sender_nonce) WHERE broadcast;
CREATE UNIQUE INDEX rhizome_fulfillment_escaped_hashes
    ON rhizome_fulfillment_proofs (signed_hash) WHERE broadcast;

CREATE TABLE rhizome_fulfillment_proof_receipts (
    proof_id uuid NOT NULL REFERENCES rhizome_fulfillment_proofs (id),
    tx_hash text NOT NULL,
    block_hash text NOT NULL,
    block_number numeric(20, 0) NOT NULL CHECK (block_number >= 0),
    success boolean NOT NULL,
    raw bytea,
    PRIMARY KEY (proof_id, tx_hash, block_hash)
);

ALTER TABLE rhizome_fulfillment_proofs ADD FOREIGN KEY (id, receipt_tx_hash, receipt_block_hash)
    REFERENCES rhizome_fulfillment_proof_receipts (proof_id, tx_hash, block_hash);

ALTER TABLE rhizome_senders ADD COLUMN proof_reservation text;

-- Legacy admission workers lock rhizome_senders before updating reserved.
-- Reject the old worker's reservation in SQL while a proof owns the lane.
CREATE FUNCTION rhizome_guard_admission_reservation() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.reserved AND NOT OLD.reserved AND EXISTS (
        SELECT 1 FROM rhizome_senders
        WHERE chain_id = NEW.chain_id AND sender = NEW.sender AND proof_reservation IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'sender has an outstanding proof reservation' USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER rhizome_guard_admission_reservation BEFORE UPDATE OF reserved ON rhizome_admissions
    FOR EACH ROW EXECUTE FUNCTION rhizome_guard_admission_reservation();
