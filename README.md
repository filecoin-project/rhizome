# Rhizome

Rhizome is a managed service provider (MSP) for Filecoin Onchain Cloud. Clients upload directly to a storage provider; Rhizome coordinates replication, verification, and repair across providers.

## Run admission and initial protection

The service needs PostgreSQL, a client-facing chain deployment, a pinned backend deployment, and Curio providers implementing the [upload, retention, witness-readiness and pull contracts](docs/design/execution-and-integrations.md). Before admitting work, register compatible backend destinations at three or more distinct eligible providers. For a disposable integration run against upstream Skiff without those contracts, use the [local smoke test](#run-the-local-integration-smoke-test).

Run `rhizome migrate` against a fresh database before `rhizome serve`. Both read the same strictly decoded YAML file, selected by `RHIZOME_CONFIG` (default `/etc/rhizome/config.yaml`). Chain IDs must be quoted decimal strings. Installation pins the deployments and selects the shared backend; serving fails if a configured deployment or RPC chain ID differs from the pin.

For example, replace the illustrative endpoints, addresses, chain identities, and provider policies below with your deployment's values:

```yaml
deployments:
  calibration:
    id: "314159"
    rpc_url: https://rpc.example.com
    pdp: "0x0000000000000000000000000000000000000001"
    fwss: "0x0000000000000000000000000000000000000002"
    filecoin_pay: "0x0000000000000000000000000000000000000003"
clients:
  - deployment: calibration
    sender: "0x0000000000000000000000000000000000000004"
    payee: "0x0000000000000000000000000000000000000005"
    client: "0x0000000000000000000000000000000000000006"
backend:
  deployment: calibration
  payer: "0x0000000000000000000000000000000000000004"
  creation_depth: 2
signer_url: https://signer.example.com
providers:
  - id: provider-a
    registry_id: 1
    base_url: https://provider-a.example.com
    audience: provider-a
    payee: "0x0000000000000000000000000000000000000007"
    max_size: 65536
    approved: true
    endorsed: true
    allow_approved_upload: false
  - id: provider-b
    registry_id: 2
    base_url: https://provider-b.example.com
    audience: provider-b
    payee: "0x0000000000000000000000000000000000000008"
    max_size: 65536
    approved: true
    endorsed: true
    allow_approved_upload: false
  - id: provider-c
    registry_id: 3
    base_url: https://provider-c.example.com
    audience: provider-c
    payee: "0x0000000000000000000000000000000000000009"
    max_size: 65536
    approved: true
    endorsed: true
    allow_approved_upload: false
grant:
  issuer: https://rhizome.example.com
  key_id: grant-key-1
  signing_seed_file: /var/run/rhizome/grant/seed
database:
  url_file: /var/run/rhizome/database/url
http_addr: ":8080"
admin_addr: ":9090"
```

The database URL file contains the PostgreSQL connection URL. The grant seed file contains a base64-encoded 32-byte Ed25519 seed; register its issuer and public key with each participating provider. The shared signer must authorize the configured client and backend chain, sender, contract, and provider payee scopes. Commit, status, and upload preflight are served under `/deployments/{chainId}/{fwssAddress}`.

Keep the same client deployment configuration on every instance sharing the database. Retain old deployments and their account bindings while uploads, admissions, proving or transactions still refer to them; configuration changes must not strand their recovery.

Enable `trust_finalized_tag: true` on a client deployment only if its EVM RPC implements consensus finality for `eth_getBlockByNumber("finalized")`. Otherwise Rhizome keeps rechecking receipts. Leave it off for the pinned fvm-anvil, which treats `finalized` as `latest`.

Use SDK create-and-add to create a Client dataset through Rhizome, then append through the same deployment route. Rhizome does not adopt datasets created outside the service.

Provider `base_url` must be an HTTPS origin. Rhizome derives PDP at the origin, retrieval at `/public/`, upload at `/tus`, refresh at `/pdp/staging/refresh`, pull at `/pdp/pulls`, and pull status at `/pdp/pulls/status`. These integration paths are a proposed contract, **not verified upstream Curio behavior**; the pinned Curio does not implement the required integration. The service does not use a HEAD-only acceptance fallback. Set `registry_id` to the provider's numeric ID in the backend chain's Service Provider Registry; `id` is Rhizome's local provider name. Enable `approved` or `endorsed` for placement eligibility; every provider requires `max_size` between 127 and 65536 bytes, and approved upload requires explicit `allow_approved_upload`.

Keep provider configuration consistent across instances. Changing a provider's binding makes outstanding upload IDs on that binding unusable for new admissions and can prevent recovery of already-issued provider work. Keep the original binding reachable until that work drains. Reads and newly planned pulls resolve committed locations from the current provider configuration; an issued pull retains its exact source URL.

### Register backend destinations

After migration and before serving traffic, provision datasets through the providers on the pinned backend chain. Authorize creation with the configured backend payer and the provider's configured payee, and make sure the provider tracks the resulting dataset so it can append and prove. The initial placement profile is `standard`; empty dataset metadata selects it. Wait until the creation is canonical and at least `backend.creation_depth` blocks deep, then use the exact verifier dataset ID and the transaction hash that was included, not a replaced submission hash:

```sh
rhizome register-backend-dataset "$PROVIDER_ID" "$VERIFIER_DATASET_ID" "$CREATION_TX_HASH"
```

Use the same `RHIZOME_CONFIG` and database as the service. `PROVIDER_ID` is the configured local `id`, not `registry_id`. Registration verifies the creation and provider binding and can be repeated for the same destination. Register multiple destinations at a provider to rotate backend batches. They still count as only one provider toward the three-provider target. Operate more than three eligible providers with compatible registered destinations so repair can use a different provider when one is lost. Rhizome does not create backend datasets while serving.

Use unique FWSS creation nonces for the backend payer in the upper half of `uint64` (from `2^63` through `2^64-1`) to avoid colliding with Rhizome's backend batch nonces. Do not share the backend payer with externally managed client provisioning on the same chain unless you coordinate FWSS nonce allocation. Keep the local UUID printed by registration for subsequent eligibility changes:

```sh
rhizome set-backend-dataset-eligible "$BACKEND_DATASET_UUID" false  # or true
```

Ineligibility stops new batches on that destination without invalidating existing memberships. Re-registering the same creation does not re-enable it. Use `rhizome mark-backend-dataset-lost "$BACKEND_DATASET_UUID"` only after confirming loss; it is permanent and the dataset's memberships no longer count toward protection.

This schema requires a fresh disposable database. Do not copy pending operations to a new database as new requests.

### Run the local integration smoke test

The harness uses pinned fvm-anvil, FWSS contracts, four writable Curio Skiff processes, and Synapse. It runs only on loopback. Each new checkpoint generates random test accounts; restoring it re-derives their signing keys from the saved mnemonic. Never use these keys outside the disposable chain. Install Go, Rust, Foundry (`forge` and `cast`), Docker Compose, Node 26, and pnpm; `dev/prepare.sh` checks the other build tools.

```sh
python3 dev/start.py --chain-only --work-dir /tmp/rhizome-chain
python3 dev/start.py --state-dir /tmp/rhizome-chain --work-dir "$HOME/rhizome-smoke"
```

In another terminal:

```sh
bash dev/smoke.sh "$HOME/rhizome-smoke"
```

`--chain-only` deploys the contracts, registers and funds the test accounts, and exports the resulting fvm-anvil state. Each `--state-dir` run restores that baseline into a new stack with fresh databases and piece storage, provisions two datasets through each running Skiff provider, and registers them before starting Rhizome. Recreate a checkpoint from the old three-provider harness with `--chain-only`.

The normal smoke checks three distinct providers per piece, registered-dataset rotation on shared providers, backend FWSS nonce audits, direct retrieval, and proofs. Run `bash dev/smoke.sh RUN_DIR --reorg` against a fresh run for append recovery; use `--replay EVIDENCE_DIR` against the original running stack for replay checks.

Use a filesystem with at least 64 GiB free for the run directory: Skiff's allocator checks capacity for a full sector even though the fixture writes only small pieces.

The smoke uses Synapse's native PDP streaming upload directly to Skiff, not tus. Rhizome checks native pull completion and public retrieval by PieceCID over HTTP, without connecting to Skiff's databases. The smoke assumes staging lasts through the run; it does not extend or verify retention. The Rhizome prover uses bounded public test pieces, not Curio witness responses. This path does not validate the proposed production tus, refresh, or witness contracts.

For the fast loop, run `go test ./cmd/... ./internal/...`. Durable-work tests start disposable PostgreSQL 17 automatically, without Docker. The first run downloads native binaries; later runs use the cache. Use `TEST_DATABASE_URL` with an existing scratch PostgreSQL database if running as root or if the [native runtime requirements](https://github.com/fergusstrange/embedded-postgres/blob/v2.0.1/docs/non-root.md) are not met (for example, glibc older than 2.36).

Run the same focused durable-work tests as CI with embedded PostgreSQL:

```sh
env -u TEST_DATABASE_URL go test -count=1 -run '^(TestPostgres|TestBaselineInstall$|TestUnsigned)' ./internal/platform/postgres ./internal/platform/evm/chainevidence ./internal/clientservice ./internal/txmanager ./internal/proving ./internal/storage
```

The Kubernetes manifests in [`deploy/`](deploy/) install the baseline separately from the service replicas. Create ConfigMap `rhizome-config` with the non-secret `config.yaml` above, Secret `rhizome-runtime` with key `database-url` for the runtime role, Secret `rhizome-migration` with the same key for the migration role, and Secret `rhizome-grant` with key `signing-seed`. Supply secrets from protected files (for example, `kubectl create secret generic rhizome-runtime --from-file=database-url=runtime-db-url`); never put credentials or seed material in the ConfigMap. Both database roles must use the same database and schema/search path; the migration role needs DDL privileges and the runtime role needs schema usage, SELECT on `schema_version`, and application table privileges. Both workloads mount the same configuration and database path, but only the service mounts the grant seed. Restart the Deployment after changing configuration or secrets.

Set the same image digest in both manifests. Run a new migration Job successfully, then run [backend registration](#register-backend-destinations) against that database before rolling out the Deployment. Registration can be run as one-off Jobs with the same image, configuration and a database role allowed to register destinations. The private admin port exposes `/livez`, `/readyz`, and `/metrics`; optionally add `OTEL_EXPORTER_OTLP_ENDPOINT` to the ConfigMap for traces, or configure other standard `OTEL_*` environment variables on the workload. The private `/storage/protection/{pieceCID}` endpoint reports planned and established providers separately from client inclusion.

After changing the schema or named SQL queries (which live with their owners), run `go generate ./internal/platform/postgres` and check in the generated Go files. The command runs a pinned sqlc version via Go.

The existing client-facing prover still derives proof witnesses locally from public test pieces of at most 64 KiB. It is not the production witness client. Full-size proving and measured deadline behavior remain separate deployment gates. Transaction management sends both client AddPieces and proof transactions; Proving still owns proof validity and deadlines. The private `/devnet/fulfillment` endpoint reports the prover's receipts only.

Use a dedicated MSP sender for each transaction lane. Curio reports backend assignments; Rhizome checks their FWSS nonces separately and never reconstructs a missing provider status handle. Ordinary client AddPieces transactions do not yet have fee replacement.

## Refresh Ethereum bindings

Run `bash dev/gen-contract-abi.sh` (requires `curl`, `jq`, and Go) to fetch the published ABIs and rebuild the checked-in JSON input and Go bindings. The devnet and this command use the same [`dev/fwss.rev`](dev/fwss.rev) pin; to update, change that pin and rerun the command.

To use published files already on disk, run `bash dev/gen-contract-abi.sh /path/to/service_contracts/abi`. `go generate ./internal/protocol/contractevents` rebuilds just the Go bindings from the checked-in JSON.

## Design

- [Product goals](docs/product-goals.md) — client experience, protection target, and release scope.
- [Direct tus upload proposal](docs/proposals/tus-upload-proposal.md) — standalone proposal for resumable uploads to storage providers.
- [Curio inclusion proof proposal](docs/proposals/curio-inclusion-proof-proposal.md) — PieceCID-based Merkle witnesses for staged and committed data.
- [Architecture](docs/architecture.md) — service boundaries and responsibilities.
- [Design index](docs/design/README.md) — current contracts, open work, and review gates.
- [Engineering principles](docs/engineering/principles.md) and [glossary](GLOSSARY.md) — implementation guidance and domain vocabulary.
