# Develop and test Rhizome

Run the commands below from the repository root. Use the Go version in [`go.mod`](../go.mod).

## Run the local integration smoke test

The loopback harness uses pinned fvm-anvil, FWSS contracts, four writable Curio Skiff processes, and Synapse. Install Go, Rust, Foundry (`forge` and `cast`), Docker Compose, Node 26 or later, and pnpm; [`dev/prepare.sh`](../dev/prepare.sh) checks the other build tools. Use a filesystem with at least 64 GiB free for the run directory: Skiff's allocator checks capacity for a full sector even though the fixture writes only small pieces.

```sh
python3 dev/start.py --chain-only --work-dir /tmp/rhizome-chain
python3 dev/start.py --state-dir /tmp/rhizome-chain --work-dir "$HOME/rhizome-smoke"
```

In another terminal:

```sh
bash dev/smoke.sh "$HOME/rhizome-smoke"
```

`--chain-only` deploys the contracts, registers and funds test accounts, and exports the resulting chain state. Each new checkpoint generates random test accounts; restoring it re-derives their signing keys from its saved mnemonic. Never use these keys outside the disposable chain. Each `--state-dir` run restores that baseline into a new stack with fresh databases and piece storage, provisions one standard dataset through each running Skiff provider, and registers it before starting Rhizome.

The smoke checks protection at three distinct providers per piece, FWSS nonce audits, direct retrieval, and independent proofs. Run `bash dev/smoke.sh RUN_DIR --reorg` against a fresh run for append recovery; use `--replay EVIDENCE_DIR` against the original running stack for replay checks.

The harness builds the [pinned Synapse revision](../dev/prepare.sh) with the [local Rhizome patch](../dev/synapse-rhizome.patch). The patched transport, not upstream Synapse, handles [same-prepared-append retry during creation publication lag](design/execution-and-integrations.md#sdk-transaction-waiting).

The smoke uses Synapse's native PDP streaming upload directly to Skiff, not tus. Rhizome checks native pull completion and public retrieval by PieceCID over HTTP without connecting to Skiff's databases. The smoke assumes staging lasts through the run; it does not extend or verify retention. The prover derives witnesses from public test pieces, not Curio witness responses. This path does not validate the proposed production tus, refresh, pull authorization, or witness contracts.

## Run Go tests

For the fast loop, run focused packages for the code you changed. `go test ./cmd/... ./internal/...` runs the service tests. Durable-work tests start disposable PostgreSQL 17 automatically without Docker. The first run downloads native binaries; later runs use the cache. Use `TEST_DATABASE_URL` with an existing scratch PostgreSQL database if running as root or if the [native runtime requirements](https://github.com/fergusstrange/embedded-postgres/blob/v2.0.1/docs/non-root.md) are not met.

The [durable-work workflow](../.github/workflows/durable-work.yml) lists the exact CI checks, including the focused run with `TEST_DATABASE_URL` unset to exercise embedded PostgreSQL.

## Regenerate SQL bindings

After changing the schema or named SQL queries, run `go generate ./internal/platform/postgres` and check in the generated Go files. The command runs a pinned sqlc version via Go.

## Refresh Ethereum bindings

Run `bash dev/gen-contract-abi.sh` (requires `curl`, `jq`, and Go) to fetch the published ABIs and rebuild the checked-in JSON input and Go bindings. The devnet and this command use the same [`dev/fwss.rev`](../dev/fwss.rev) pin; to update, change that pin and rerun the command.

To use published files already on disk, run `bash dev/gen-contract-abi.sh /path/to/service_contracts/abi`. `go generate ./internal/protocol/contractevents` rebuilds just the Go bindings from the checked-in JSON.
