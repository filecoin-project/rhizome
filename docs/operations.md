# Run the current Rhizome service

This guide covers the development baseline for admission and initial protection, not a production deployment. To exercise upstream Curio Skiff without the proposed integrations, use the [local integration smoke test](development.md#run-the-local-integration-smoke-test).

## Configure Rhizome

The service needs PostgreSQL, a client-facing chain deployment, a pinned backend deployment, and a shared signer. The non-devnet provider path expects the proposed [Curio upload, retention, witness-readiness, and pull contracts](design/execution-and-integrations.md). The pinned Curio does not implement these contracts; retrieval HEAD alone does not qualify a source for admission. The current prover derives witnesses locally from public test pieces up to 64 KiB. Full-size proving and measured deadline behavior remain [deployment gates](design/proving-and-assessment.md#budgets-and-verification-gates).

Run `rhizome migrate` against a fresh disposable database, then [register backend destinations](#register-backend-destinations) before admitting work with `rhizome serve`. Do not copy pending operations to a new database as new requests. All commands read the same strictly decoded YAML file, selected by `RHIZOME_CONFIG` (default `/etc/rhizome/config.yaml`). Chain IDs must be quoted canonical positive decimal `int64` strings. Migration checks each client and backend chain ID before pinning the deployments. Serving checks the same identities and fails if a configured deployment differs from its pin. A chain used in both roles is checked once per startup.

Replace these illustrative endpoints, addresses, chain identities, and provider policies with values for your environment:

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
  payer: "0x000000000000000000000000000000000000000a"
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

- `database.url_file` contains the PostgreSQL connection URL. `grant.signing_seed_file` contains a base64-encoded 32-byte Ed25519 seed; register the issuer and public key with participating providers.
- `signer_url` is an absolute HTTP(S) URL for an out-of-process signer implementing the [Rhizome JSON-RPC signing interface](../internal/platform/signer/signerwire/wire.go), not the chain RPC. Startup checks the configured client and backend chain, sender, contract, and backend provider payee scopes. Use a dedicated MSP sender for each transaction lane. Ordinary client AddPieces transactions do not yet have fee replacement. The harness signer is for the disposable chain; [production signer selection](design/README.md#2-close-external-contracts) remains open.
- Before enabling service, verify that each configured client verifier's actual active implementation executes `getChallengeFinality()` as a transaction without changing contract state or emitting logs. This also applies when reusing local chain checkpoints; the source pin alone does not establish which implementation is active.
- Roll out all daemon replicas and the signer together. Confirm that the signer authorizes only the [exact `getChallengeFinality()` cancellation call](design/execution-and-integrations.md#transaction-outcome-publication) for the configured scopes, not the old `getDataSetLeafCount(uint256)` cancellation. Use a fresh disposable schema v25 database; `rhizome migrate` does not upgrade v24, and mixed daemon or signer versions are unsupported.
- Keep client deployment configuration consistent across instances sharing a database. Keep old deployments and account bindings configured while uploads, admissions, proving, or transactions still refer to them. Commit, status, and upload preflight are served under `/deployments/{chainId}/{fwssAddress}`. Use create-and-add through Rhizome, then append through the same deployment route once the creation is published. Rhizome does not adopt external datasets. See [how to retry a prepared append](design/execution-and-integrations.md#sdk-transaction-waiting) if chain inclusion precedes publication.
- Enable `trust_finalized_tag: true` only if the client deployment's EVM RPC implements consensus finality for `eth_getBlockByNumber("finalized")`. Otherwise Rhizome keeps rechecking receipts. Leave it off for the pinned fvm-anvil, which treats `finalized` as `latest`.
- `registry_id` is the provider's numeric ID in the backend chain's Service Provider Registry; `id` is a local operator alias. Set `approved` or `endorsed` for placement eligibility; Approved-only upload requires explicit `allow_approved_upload`. `max_size` must be between 127 and 65536 bytes, inclusive.
- In non-devnet mode, `base_url` must be an HTTPS origin. Rhizome derives PDP at the origin, retrieval at `/public/`, upload at `/tus`, refresh at `/pdp/staging/refresh`, pull at `/pdp/pulls`, and pull status at `/pdp/pulls/status`. These paths reflect Rhizome's proposed integration, not verified upstream Curio support.
- Keep provider configuration consistent across instances. Renaming a local alias or changing the origin while preserving access to the same provider resources does not change the durable registry identity or invalidate upload IDs. Reads and newly planned pulls resolve committed locations from current configuration; keep old URLs reachable for issued pulls that name them.

## Register backend destinations

Provision datasets through providers on the pinned backend chain after migration. Use the configured backend payer and provider payee, and make sure the provider tracks the resulting dataset so it can append and prove. The initial placement profile is `standard`; empty dataset metadata selects it. Wait until creation is canonical and at least `backend.creation_depth` blocks deep, then pass the exact verifier dataset ID and the transaction hash that was included, not a replaced submission hash:

```sh
rhizome register-backend-dataset "$PROVIDER_ID" "$VERIFIER_DATASET_ID" "$CREATION_TX_HASH"
```

Use the same `RHIZOME_CONFIG` and database as the service. `PROVIDER_ID` is the local `id`, not `registry_id`. Registration verifies the creation and provider binding and can be repeated for the same destination. A new registration is eligible for additions and conflicts if the SP already has an additions-eligible dataset for that profile. Admission requires at least three eligible providers with compatible destinations. Operate more than three for repair headroom. Rhizome does not create backend datasets while serving.

Use unique FWSS creation nonces for the backend payer in the upper half of `uint64` (from `2^63` through `2^64-1`) to avoid colliding with Rhizome's backend batch nonces. Do not share that payer with externally managed client provisioning on the same chain unless you coordinate FWSS nonce allocation. Keep the local UUID printed by registration for subsequent eligibility changes:

```sh
rhizome set-backend-dataset-eligible "$OLD_BACKEND_DATASET_UUID" false
```

To switch, provision the successor and wait for the required depth first. Disable the old registration, then register the successor with the command above or run `rhizome set-backend-dataset-eligible "$NEW_BACKEND_DATASET_UUID" true` if the successor is already registered. There is no eligible destination at that SP for the profile between those steps. Re-registering the same creation does not re-enable it.

Disabling abandons unissued batches; already-issued work stays tied to the old dataset and existing applicable memberships remain usable. Do not mark the old dataset lost to switch destinations. Use `rhizome mark-backend-dataset-lost "$BACKEND_DATASET_UUID"` only after confirming loss; it is permanent and the dataset's memberships no longer count toward protection. Registration checks the backend chain; changing eligibility or marking a dataset lost requires only PostgreSQL, not a chain RPC. See the [registration and eligibility contract](design/storage-workflows.md#backend-destination-registration-and-eligibility).

## Kubernetes

The [Kubernetes manifests](../deploy/) install the baseline separately from the service replicas. In the workload namespace, create ConfigMap `rhizome-config` with the non-secret `config.yaml` above, Secret `rhizome-runtime` with key `database-url` for the runtime role, Secret `rhizome-migration` with the same key for the migration role, and Secret `rhizome-grant` with key `signing-seed`. Supply secrets from protected files (for example, `kubectl create secret generic rhizome-runtime --from-file=database-url=runtime-db-url`); never put credentials or seed material in the ConfigMap.

Both database roles must use the same database and schema/search path. The migration role needs DDL privileges; the runtime role needs schema usage, SELECT on `schema_version`, and application table privileges. Both workloads mount the same configuration and database path, but only the service mounts the grant seed. Restart the Deployment after changing configuration or secrets.

Set the same image digest in both manifests. Run a new migration Job successfully, then [register backend destinations](#register-backend-destinations) against that database before rolling out the Deployment. Registration can run as one-off Jobs with the same image, configuration, and a database role allowed to register destinations. Use a namespace with NetworkPolicy enforcement and keep the admin port private.

## Observe the service

The private admin port exposes `/livez`, `/readyz`, and `/metrics`. To export traces, add `OTEL_EXPORTER_OTLP_ENDPOINT` to the Kubernetes ConfigMap or configure the standard OTLP environment variables on the workload. `/storage/protection/{pieceCID}` reports planned and established providers by registry ID separately from client inclusion. `/devnet/fulfillment` reports prover receipts, not storage protection. Curio reports backend assignments; Rhizome checks each batch's FWSS nonce separately and does not reconstruct missing provider status handles.
