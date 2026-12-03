CREATE TABLE chain_networks (
    chain_id bigint PRIMARY KEY CHECK (chain_id > 0),
    fwss text NOT NULL CHECK (fwss <> ''),
    verifier text NOT NULL CHECK (verifier <> ''),
    filecoin_pay text NOT NULL CHECK (filecoin_pay <> ''),
    branch bigint NOT NULL DEFAULT 1 CHECK (branch > 0)
);

-- A pinned binding cannot be repointed, including after its last current user.
CREATE FUNCTION reject_pinned_identity_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% identity is immutable', TG_TABLE_NAME;
END
$$;
CREATE TRIGGER immutable_chain_networks
    BEFORE UPDATE OF chain_id, fwss, verifier, filecoin_pay OR DELETE ON chain_networks
    FOR EACH ROW EXECUTE FUNCTION reject_pinned_identity_change();
