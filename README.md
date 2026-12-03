# Rhizome

Rhizome is a managed service provider (MSP) for **Filecoin Onchain Cloud**. Clients upload data once to a storage provider. Rhizome is designed to keep that data retrievable, prove the client-facing dataset on-chain, and restore protection when a provider fails. Clients fund their storage; they do not manage replicas or coordinate repairs.

## What Rhizome is built to deliver

- **Three committed copies at distinct storage providers.** Rhizome can share compatible copies across clients. If a copy is lost, Rhizome repairs from a surviving source without asking the client to upload again. Three copies is a protection target, not a durability guarantee.
- **Direct uploads, downloads, and repairs.** Clients use Synapse to add data and transfer bytes directly with storage providers. Repair transfers run directly between providers. A successful client addition means on-chain inclusion, not that all three copies are already established.
- **Independent proving and recoverable operation.** Rhizome proves client-facing datasets; backend providers prove their own datasets. Rhizome is designed to recover accepted work after process loss or chain reorgs without requiring clients to replay it.
- **A complete storage lifecycle.** The initial release also targets exact-membership deletion, independent monitoring, and funding and settlement. Deleting one entry must not remove data another entry still needs.

See the [product goals](docs/product-goals.md) for admission rules, release scope, and the timing and capacity targets still to be set.

## Development status

Rhizome is in early development, not ready for production. The current service and local harness exercise admission, initial protection, and small-piece proving. The production Curio upload, retention, pull, and witness integrations are not validated by the Skiff smoke test. Client deletion and incoming settlement are not implemented end to end. See the [design index](docs/design/README.md#remaining-work) for the remaining release gates.

I (Kubuxu) am personally not yet happy with quality of the system in here, but publishing as an outline for the others. If you have ideas on how to improve it, bring it to my attention.

## Get started

- [Develop and test](docs/development.md) — run the local integration smoke test, Go checks, and binding generation.
- [Run the current service](docs/operations.md) — configure the service and signer, register backend destinations, or run the development baseline on Kubernetes.
- [Architecture](docs/architecture.md), [design contracts](docs/design/README.md), and [glossary](GLOSSARY.md) — understand the system and its terminology.
- [Direct tus upload proposal](docs/proposals/tus-upload-proposal.md) and [Curio inclusion proof proposal](docs/proposals/curio-inclusion-proof-proposal.md) — proposed provider integrations.
