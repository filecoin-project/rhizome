# Rhizome design

The architecture records agreed direction. This index tracks the design contracts and remaining work.

[Architecture](../architecture.md) defines system boundaries and ownership; [engineering principles](../engineering/principles.md) guide implementation. This plan tracks the remaining schema, integration, deployment and operational decisions.

## Design documents

Keep each contract in one canonical document and link to it from consumers. Add planned documents as their design work starts.

| Document | Coverage and remaining work |
| --- | --- |
| [Storage model](storage-model.md) | Identities, protection accounting, invariants, locking and admission records/constraints. |
| [Storage workflows](storage-workflows.md) | Admission through initial protection, transaction-aware module APIs and recovery boundaries. Extend through repair, removal, and retrieval. |
| [Execution and integrations](execution-and-integrations.md) | Durable work coordination and outcome publication; signed request replay, transaction-hash response, upload preflight, and source confirmation. Complete external contracts and transaction/chain/signing integration. |
| [Funding and lifecycle](funding-and-lifecycle.md) | Funding scope, admission policy, and rail reconciliation. Complete settlement cadence, grace/holds, termination, and run-off. |
| [Proving and witness assessment](proving-and-assessment.md) | Client-facing schedule, durable action and worker ownership, witness collection, submission and reorg recovery. Verify deployment compatibility and timing; broader provider assessment remains open. |
| `docs/design/operations-and-verification.md` — planned | Workload/timing budgets, capacity, outages, rolling updates, observability, and verification. |

The standalone [direct tus upload proposal](../proposals/tus-upload-proposal.md) is intended for sharing. Use the [execution and integration contract](execution-and-integrations.md#upload-preflight-and-destination-handoff) for the current system design.

The [greenfield domain and data model review](greenfield-domain-and-data-model.md) proposes simpler persistence and operator-managed backend datasets without changing the client SDK flow.

## Remaining work

### 1. Establish workload and timing budgets

Record representative piece sizes, managed pieces/placements, dataset counts, upload rate, repair bursts, and concurrently due proof rounds. Budget sole-copy exposure, detection, repair, proof collection/failover/submission, observation freshness, and outage catch-up.

Separate product commitments, protocol deadlines, configurable policy and estimates. Include correlated SP failure, staging loss, process/database/RPC interruption, unknown outcomes and reorgs. Derive durability commitments from these assumptions and targets.

**Review gate:** observable success criteria and unvalidated numerical assumptions are explicit.

### 2. Close external contracts

- **Curio witnesses:** review the standalone [Curio inclusion proof proposal](../proposals/curio-inclusion-proof-proposal.md) to close the architecture's Q1 with the Curio team. Verify PieceCID-based witnesses for staged and committed data, including authorization, limits, and a first applicable proof before backend commitment.
- **Synapse:** carry the signing deployment through the [Rhizome client routes](execution-and-integrations.md#deployment-scoped-client-api), replay, and [transaction-hash waiting](execution-and-integrations.md#sdk-transaction-waiting). Integrate tus Creation, offset resume, SDK result recovery and per-entry upload routing IDs; verify terms-aware creation signing.
- **Curio upload, staging and pulls:** implement creation-only JWT grants, authenticated resource access and result recovery independent of grant expiry, PieceCID-based retention for direct-upload sources, and single-piece pull authorization and replay using MSP JWTs. Verify recovery after lost Creation and pull responses, retention against execution/recovery budgets, and cleanup races.
- **Curio backend commitments:** verify the [status contract](execution-and-integrations.md#curio-backend-commitments) for creation and AddPieces, including the required success evidence and the late-result polling cutoff. Verify bounded recovery of protection without replay or discovery after a lost `Location`. Inventory and cleanup of unreported effects are later work, not release gates.
- **FWSS / Filecoin Pay / chain access:** pin deployment versions and verify client nonce/outcome correlation and state reads. Verify the configured canonical creation depth for admitting backend batches and the separate confidence policy for destructive removals.
- **Signer:** select transaction/typed-data signing, custody/audit, Filecoin support and failover tooling.

For each integration decision, record the counterpart, affected workflow, exact question and closure evidence.

**Review gate:** every initial workflow has a supported execution and recovery path; unavailable capabilities remain explicit dependencies.

### 3. Make the admission slice implementable

The [admission records](storage-model.md#admission-persistence) and [transaction/API contracts](storage-workflows.md#local-transactions-and-module-apis) cover acceptance, atomic changes to demand, FWSS nonce claims, ordered entries, lease-free outcome application, and initial placements/batches. Preserve authority, preconditions, consistency scope, atomic writes, replay identity, outcome application and caller-visible result in the initial PostgreSQL schema and Go APIs.

Cover either ordering of client/backend commitments, definitive failure, lost responses, concurrent wake and outcome application, cancellation and owner loss. Exercise lost tus Creation and final PATCH responses, completion after grant expiry, lost parking refresh responses and refresh/GC races, pull credential renewal, and a first proof using staged data. Verify that a backend dataset below the configured creation depth cannot receive a batch. Follow the defined identity and locking contracts, with database-only transactions.

Exercise [deployment routing and replay](execution-and-integrations.md#deployment-routing-verification) and verify that processes sharing a database [agree on its backend binding](storage-model.md#reuse-compatibility).

**Review gate:** another engineer can implement the slice and recover it at every boundary; uncertain integration behavior has executable evidence.

### 4. Complete storage maintenance and retrieval

Specify ordinary repair, provider/dataset-wide replacement, urgency-sensitive batching, asynchronous removal, and location selection for staged/suspect/outgoing data. Verify competing planning/removal transactions and [bounded alternatives for unconfirmed commitments](execution-and-integrations.md#curio-backend-commitments), including a late result that belongs to the old attempt.

The [coverage deadline](storage-model.md#demand-and-protection-accounting) belongs to existing candidate work, not a coverage table. The installed [compact membership assignments](storage-model.md#execution-and-inclusion-records) resolve exact client and backend memberships from ordered entries and applicable results without an additional chain indexer.

**Review gate:** concurrent planners, remove/re-add with reversed outcomes, and takeover preserve the model's invariants. Exercise a reorg during the deletion confirmation window and confirm no backend copy is retired based on invalidated evidence. Representative cost estimates show urgent work is not starved.

### 5. Complete proving, assessment, and financial lifecycle

Exercise the [proving deployment gates](proving-and-assessment.md#budgets-and-verification-gates) against target chain contracts and Curio. Complete provider assessment beyond witness-failure attribution.

Exercise the [rail settlement reconciler](funding-and-lifecycle.md#incoming-rail-settlement), then select settlement cadence and payer/asset-scoped funding monitoring. Specify adjustable grace/holds, operator-approved termination with rechecks, and initial run-off behavior. Keep payment shortfall separate from provider failure or deletion.

**Review gate:** near-deadline owner loss, partial settlement, and funding recovery during pending termination have unambiguous outcomes.

### 6. Review operation and rollout

Specify backpressure, proving/urgent-repair priority, bounded shutdown, and recovery of durable work after instance loss or dependency outages. Exercise [leases and concurrent wakes](execution-and-integrations.md#claims-and-concurrent-wakes) under mixed versions. Preserve outstanding identities and authorized payloads across schema transitions. Client continuation of care under another MSP belongs to the [later catalogue and handoff design](../architecture.md#retrieval-and-placement-publication).

**Review gate:** accepted work remains discoverable after restart, routine recovery needs no operator replay/database edits, and every core invariant has a verification scenario.

## Implementation-review gate

The initial design is ready when ownership, schemas, transactions, interfaces, recovery paths, timing/capacity assumptions and verification scenarios are concrete. Catalogue publication, packing, PoRep and repair-in-place follow the initial release.
