CREATE INDEX rhizome_fulfillment_resolved_proofs
    ON rhizome_fulfillment_proofs (scope, key) WHERE receipt_block_hash IS NOT NULL;
CREATE INDEX rhizome_fulfillment_unresolved_proofs
    ON rhizome_fulfillment_proofs (scope, chain_id, sender, sender_nonce)
    WHERE broadcast AND receipt_block_hash IS NULL;
