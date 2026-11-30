CREATE TABLE rhizome_senders (
    chain_id numeric(78, 0) NOT NULL,
    sender text NOT NULL,
    -- Protect against a chain observation made before another claim finished.
    next_nonce numeric(20, 0) CHECK (next_nonce BETWEEN 0 AND 18446744073709551615),
    -- A reservation survives lease loss, signing and ambiguous submission.
    holder_kind text CHECK (holder_kind IN ('admission', 'proof')),
    holder_id uuid,
    PRIMARY KEY (chain_id, sender),
    CHECK ((holder_kind IS NULL) = (holder_id IS NULL))
);
