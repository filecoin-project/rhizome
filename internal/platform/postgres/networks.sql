CREATE TABLE chain_networks (
    chain_id uint256 PRIMARY KEY,
    genesis text NOT NULL CHECK (genesis <> ''),
    verifier text NOT NULL CHECK (verifier <> ''),
    filecoin_pay text NOT NULL CHECK (filecoin_pay <> '')
);

CREATE TABLE chain_deployments (
    chain_id uint256 NOT NULL REFERENCES chain_networks (chain_id),
    fwss text NOT NULL CHECK (fwss <> ''),
    PRIMARY KEY (chain_id, fwss)
);
