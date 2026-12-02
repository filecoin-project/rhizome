CREATE TABLE chain_networks (
    chain_id bigint PRIMARY KEY CHECK (chain_id > 0),
    verifier text NOT NULL CHECK (verifier <> ''),
    filecoin_pay text NOT NULL CHECK (filecoin_pay <> ''),
    UNIQUE (chain_id, verifier, filecoin_pay)
);

CREATE TABLE chain_deployments (
    chain_id bigint NOT NULL REFERENCES chain_networks (chain_id),
    fwss text NOT NULL CHECK (fwss <> ''),
    PRIMARY KEY (chain_id, fwss)
);

-- A selector cannot be repointed, including after its last current user.
CREATE FUNCTION reject_chain_registry_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'chain registry bindings are immutable';
END
$$;
CREATE TRIGGER immutable_chain_networks BEFORE UPDATE OR DELETE ON chain_networks
    FOR EACH ROW EXECUTE FUNCTION reject_chain_registry_change();
CREATE TRIGGER immutable_chain_deployments BEFORE UPDATE OR DELETE ON chain_deployments
    FOR EACH ROW EXECUTE FUNCTION reject_chain_registry_change();

ALTER TABLE client_uploads ADD FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss);
ALTER TABLE client_admissions ADD FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss);
ALTER TABLE tx_requests ADD FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss);
ALTER TABLE tx_fwss_nonce_claims ADD FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss);
ALTER TABLE chain_reconciliation_basis ADD FOREIGN KEY (chain_id) REFERENCES chain_networks (chain_id);
ALTER TABLE senders ADD FOREIGN KEY (chain_id) REFERENCES chain_networks (chain_id);
ALTER TABLE fulfillment_datasets ADD FOREIGN KEY (chain_id, fwss) REFERENCES chain_deployments (chain_id, fwss);
