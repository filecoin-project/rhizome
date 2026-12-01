# Rhizome

Rhizome is a managed service provider (MSP) for Filecoin Onchain Cloud. Clients upload directly to a storage provider; Rhizome coordinates replication, verification, and repair across providers.

## Run the devnet spike

Synapse creates a client-facing dataset and appends a second piece. Curio receives the bytes directly. Rhizome submits the client-facing transactions, creates a separate backend dataset through Curio, waits for its configured confirmation depth, and commits the staged pieces. Rhizome and Curio submit real PDP proofs for their respective datasets.

```sh
python3 dev/start.py
# In another terminal, pass the run directory printed by start.py:
bash dev/smoke.sh /path/to/run-directory
```

The launcher provisions the pinned local chain, writable Skiff, and databases. First-time setup needs Docker Compose, Go, Rust, Foundry, and native build tools; the Synapse smoke uses Node 26 and pnpm. Stop the launcher with Ctrl-C to release the disposable stack. Its run directory contains development keys and signed requests; do not share it. Use `bash dev/smoke.sh RUN_DIR --replay EVIDENCE_DIR` to recover the original hashes without resubmitting new signed requests.

Run the normal smoke first. `bash dev/smoke.sh RUN_DIR --reorg` then rewinds the disposable chain to test Rhizome’s client-facing append and proof recovery. The rewind can orphan concurrent transactions from the pinned Curio sender and leave Curio with nonce gaps; this mode does not verify Curio-side reorg recovery.

For the fast loop, run `go test ./cmd/... ./internal/...`. Durable-work tests start disposable PostgreSQL 17 automatically, without Docker. The first run downloads native binaries; later runs use the cache. Use `TEST_DATABASE_URL` with an existing scratch PostgreSQL database if running as root or if the [native runtime requirements](https://github.com/fergusstrange/embedded-postgres/blob/v2.0.1/docs/non-root.md) are not met (for example, glibc older than 2.36).

Run the same focused durable-work tests as CI with embedded PostgreSQL:

```sh
env -u TEST_DATABASE_URL go test -count=1 -run '^(TestPostgres|TestBaselineInstall$|TestUnsigned|TestReceiptOutcomeIDs$)' ./internal/db ./internal/store ./internal/txmanager ./internal/fulfillmentstore ./internal/fulfillment
```

The Kubernetes manifests in [`deploy/`](deploy/) install the PostgreSQL baseline separately from the two service replicas. Supply an image, external PostgreSQL, the disposable stack's endpoint configuration, and an external signer implementing the [signer RPC](internal/signerwire/wire.go). The private admin port exposes `/livez`, `/readyz`, and `/metrics`; set `OTEL_EXPORTER_OTLP_ENDPOINT` for traces.

Rhizome installs one PostgreSQL baseline in the configured schema. If reusing an external PostgreSQL instance from an earlier spike revision, point Rhizome at a fresh dev database before running `rhizome migrate`; the spike does not upgrade existing databases in place.

After changing the schema or named SQL queries under `internal/db`, run `go generate ./internal/db` and check in the generated Go files. The command runs a pinned sqlc version via Go.

This profile is for public test fixtures of at most 64 KiB per piece. Rhizome fetches a full piece, verifies its PieceCID, and builds Merkle witnesses locally instead of using a Curio witness endpoint. The SDK still returns at client-facing inclusion; `/devnet/fulfillment` on the private admin port reports backend placements and Rhizome proof receipts separately. One Curio backend does not meet the production protection target. See the [production integration contracts](docs/design/execution-and-integrations.md).

The devnet API has no client bearer authentication. AddPieces still requires a valid signed request for the configured payer. Keep the devnet API on a trusted network; upload preflight and status do not authenticate the caller.

Use a dedicated MSP sender for this database. An ambiguous Curio submission is reconciled against the original FWSS authorization; a chain success without matching Curio tracking is not reported as a placement. An obsolete, possibly sent proof is resolved through its original nonce. Ordinary AddPieces transactions do not have fee replacement in this profile.

## Refresh Ethereum bindings

Run `bash dev/gen-contract-abi.sh` (requires `curl`, `jq`, and Go) to fetch the published ABIs and rebuild the checked-in JSON input and Go bindings. The devnet and this command use the same [`dev/fwss.rev`](dev/fwss.rev) pin; to update, change that pin and rerun the command.

To use published files already on disk, run `bash dev/gen-contract-abi.sh /path/to/service_contracts/abi`. `go generate ./internal/contractevents` rebuilds just the Go bindings from the checked-in JSON.

## Design

- [Direct tus upload proposal](docs/proposals/tus-upload-proposal.md) — standalone proposal for resumable uploads to storage providers.
- [Curio inclusion proof proposal](docs/proposals/curio-inclusion-proof-proposal.md) — PieceCID-based Merkle witnesses for staged and committed data.
- [Architecture](docs/architecture.md) — service boundaries and responsibilities.
- [Design index](docs/design/README.md) — current contracts, open work, and review gates.
- [Engineering principles](docs/engineering/principles.md) and [glossary](GLOSSARY.md) — implementation guidance and domain vocabulary.
