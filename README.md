# Rhizome

Rhizome is a managed service provider (MSP) for Filecoin Onchain Cloud. Clients upload directly to a storage provider; Rhizome coordinates replication, verification, and repair across providers.

## Run admission and initial protection

The service needs PostgreSQL, a client-facing chain deployment, a pinned backend deployment, and Curio providers implementing the [upload, retention, witness-readiness and pull contracts](docs/design/execution-and-integrations.md). Configure at least three eligible SPs for admission. The pinned single-Curio stack from the original spike does not meet these requirements; it can still be started for upstream development with `python3 dev/start.py`. The legacy Synapse patch and smoke are not an end-to-end check of this service.

Run `rhizome migrate` against a fresh database before `rhizome serve`. Both commands take `RHIZOME_DATABASE_URL`, `RHIZOME_BACKEND`, and the client network variables below. `RHIZOME_BACKEND` is a JSON object with `ChainID` (canonical decimal string), `Genesis`, `RPCURL`, `FWSS`, `Verifier`, `FilecoinPay`, `Payer`, and `CreationDepth`. Installation pins both deployments and selects the shared backend. Serving fails if a configured deployment or RPC network differs from the pin.

For the proof transport cutover, use a fresh disposable database with a fresh chain/sender scope, or resolve outstanding sends on the old baseline before retiring it. Do not copy pending proofs into the new database as new requests.

For `serve`:

- Set `RHIZOME_CHAIN_ID`, `RHIZOME_CHAIN_GENESIS`, `RHIZOME_RPC_URL`, `RHIZOME_PDP_ADDRESS`, `RHIZOME_FWSS_ADDRESS`, and `RHIZOME_FILECOIN_PAY_ADDRESS` for the client-facing network. Serving additionally requires `RHIZOME_SENDER_ADDRESS`, `RHIZOME_PAYEE_ADDRESS`, `RHIZOME_CLIENT_ADDRESS`, and `RHIZOME_SIGNER_URL`. The signer endpoint is shared by the client and all backend providers and must authorize the configured client and backend chain, sender, contract, and provider payee scopes. Commit, status, and upload preflight are served under `/deployments/{chainId}/{fwssAddress}`.
- Set `RHIZOME_PROVIDERS` to a JSON array with `ID`, `Audience`, `Payee`, and HTTPS `PDPURL`, `RetrievalURL`, `RefreshURL`, `PullURL`, `PullStatusURL` for each SP. Enable `Approved` or `Endorsed` for placement eligibility; set `CreationURL` and `MaxSize` on an Endorsed provider or explicitly enable `AllowApprovedUpload` on an Approved provider. Keep a configured provider's endpoints available while it has issued work, even after removing eligibility for new placements.
- Set `RHIZOME_GRANT_ISSUER`, `RHIZOME_GRANT_KEY_ID`, and `RHIZOME_GRANT_SIGNING_SEED` (base64-encoded 32-byte Ed25519 seed); register the issuer and public key with each participating provider. The service does not use a HEAD-only acceptance fallback.

For the fast loop, run `go test ./cmd/... ./internal/...`. Durable-work tests start disposable PostgreSQL 17 automatically, without Docker. The first run downloads native binaries; later runs use the cache. Use `TEST_DATABASE_URL` with an existing scratch PostgreSQL database if running as root or if the [native runtime requirements](https://github.com/fergusstrange/embedded-postgres/blob/v2.0.1/docs/non-root.md) are not met (for example, glibc older than 2.36).

Run the same focused durable-work tests as CI with embedded PostgreSQL:

```sh
env -u TEST_DATABASE_URL go test -count=1 -run '^(TestPostgres|TestBaselineInstall$|TestUnsigned|TestReceiptOutcomeIDs$)' ./internal/platform/postgres ./internal/platform/evm/chainevidence ./internal/clientservice ./internal/txmanager ./internal/proving ./internal/storage
```

The Kubernetes manifests in [`deploy/`](deploy/) install the baseline separately from the service replicas. The private admin port exposes `/livez`, `/readyz`, and `/metrics`; set `OTEL_EXPORTER_OTLP_ENDPOINT` for traces.
The private `/storage/protection/{pieceCID}` endpoint reports planned and established providers separately from client inclusion.

After changing the schema or named SQL queries (which live with their owners), run `go generate ./internal/platform/postgres` and check in the generated Go files. The command runs a pinned sqlc version via Go.

The existing client-facing prover still derives proof witnesses locally from public test pieces of at most 64 KiB. It is not the production witness client. Full-size proving and measured deadline behavior remain separate deployment gates. Transaction management sends both client AddPieces and proof transactions; Proving still owns proof validity and deadlines. The private `/devnet/fulfillment` endpoint reports the prover's receipts only.

Use a dedicated MSP sender for each transaction lane. A backend receipt and Curio tracking are separate evidence: Rhizome reconciles the saved authorization and does not recreate provider-local tracking. Ordinary client AddPieces transactions do not yet have fee replacement.

## Refresh Ethereum bindings

Run `bash dev/gen-contract-abi.sh` (requires `curl`, `jq`, and Go) to fetch the published ABIs and rebuild the checked-in JSON input and Go bindings. The devnet and this command use the same [`dev/fwss.rev`](dev/fwss.rev) pin; to update, change that pin and rerun the command.

To use published files already on disk, run `bash dev/gen-contract-abi.sh /path/to/service_contracts/abi`. `go generate ./internal/protocol/contractevents` rebuilds just the Go bindings from the checked-in JSON.

## Design

- [Direct tus upload proposal](docs/proposals/tus-upload-proposal.md) — standalone proposal for resumable uploads to storage providers.
- [Curio inclusion proof proposal](docs/proposals/curio-inclusion-proof-proposal.md) — PieceCID-based Merkle witnesses for staged and committed data.
- [Architecture](docs/architecture.md) — service boundaries and responsibilities.
- [Design index](docs/design/README.md) — current contracts, open work, and review gates.
- [Engineering principles](docs/engineering/principles.md) and [glossary](GLOSSARY.md) — implementation guidance and domain vocabulary.
