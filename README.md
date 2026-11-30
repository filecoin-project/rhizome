# Rhizome

Rhizome is a managed service provider (MSP) for Filecoin Onchain Cloud. Clients upload directly to a storage provider; Rhizome coordinates replication, verification, and repair across providers.

## Run the devnet spike

The starter service creates a client-facing dataset with its first piece and appends a second piece through Synapse. Curio receives the bytes directly. Rhizome signs through a separate process, persists transaction work in PostgreSQL, and submits to a disposable fvm-anvil chain.

```sh
python3 dev/start.py
# In another terminal, pass the run directory printed by start.py:
bash dev/smoke.sh /path/to/run-directory
```

The launcher provisions the pinned local chain, writable Skiff, and databases. First-time setup needs Docker Compose, Go, Rust, Foundry, and native build tools; the Synapse smoke uses Node 26 and pnpm. Stop the launcher with Ctrl-C to release the disposable stack. Its run directory contains development keys and signed requests; do not share it. Use `bash dev/smoke.sh RUN_DIR --replay EVIDENCE_DIR` to recover the original hashes without resubmitting new signed requests.

Use `bash dev/smoke.sh RUN_DIR --reorg` to exercise append recovery on a disposable chain. For the fast loop, run `go test ./cmd/... ./internal/...`; set `TEST_DATABASE_URL` to a scratch PostgreSQL database to include the durable-work tests.

The Kubernetes manifests in [`deploy/`](deploy/) run migrations separately from two service replicas. Supply an image, external PostgreSQL, the disposable stack's endpoint configuration, and an external signer implementing the [signer RPC](internal/signerwire/wire.go). The private admin port exposes `/livez`, `/readyz`, and `/metrics`; set `OTEL_EXPORTER_OTLP_ENDPOINT` for traces.

This profile is for public test fixtures only. It uses the legacy streaming protocol and creation authorization; a successful SDK call means client-facing inclusion, not a backend storage commitment or verified protection. The [production integration contracts](docs/design/execution-and-integrations.md) own those requirements.

Use a dedicated on-chain sender for this database. The spike retains and retries the first signed transaction; it does not replace fees. An unmineable transaction therefore holds the sender lane in this profile.

## Design

- [Direct tus upload proposal](docs/proposals/tus-upload-proposal.md) — standalone proposal for resumable uploads to storage providers.
- [Curio inclusion proof proposal](docs/proposals/curio-inclusion-proof-proposal.md) — PieceCID-based Merkle witnesses for staged and committed data.
- [Architecture](docs/architecture.md) — service boundaries and responsibilities.
- [Design index](docs/design/README.md) — current contracts, open work, and review gates.
- [Engineering principles](docs/engineering/principles.md) and [glossary](GLOSSARY.md) — implementation guidance and domain vocabulary.
