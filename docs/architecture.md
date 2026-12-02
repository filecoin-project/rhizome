# Rhizome architecture

This document describes the MSP service's responsibilities, how its modules cooperate, and what the initial service delivers. See the [storage model](design/storage-model.md), [storage workflows](design/storage-workflows.md), [execution and integrations](design/execution-and-integrations.md), and [funding and lifecycle](design/funding-and-lifecycle.md) for the workflow contracts. The [design index](design/README.md) tracks remaining work and verification gates.

## Product objective

MSP improves the durability of the FOC offering. A client uploads data to one location and keeps the service funded. MSP verifies storage and restores protection as providers fail.

Durability depends on how many copies remain usable, how often and how closely failures coincide, and how long data stays below the protection target. Detection, scheduling, transfer, and commitment latency all contribute to that exposure. A quantitative guarantee requires explicit assumptions and targets.

## Agreed direction

- MSP is a Go modular monolith backed by PostgreSQL. Multiple instances are active at once: any instance can serve requests, and workers claim independent durable work without a system-wide leader.
- Key custody and signing audit are separate from the monolith. Transaction management retains the transaction lifecycle. Independent operation-level permission enforcement comes later.
- Rhizome is the client-facing MSP and proves its client-facing PDP datasets on-chain. Backend SPs independently prove their own datasets on-chain. See [ADR 0001](adr/0001-independent-client-and-backend-proving.md).
- Clients upload to and retrieve from storage providers (SPs) directly. Repair transfers also go directly between SPs. See [ADR 0003](adr/0003-direct-piece-transfers.md).
- Use scoped ownership for work such as a proof round or sending-account coordination. Short planning and batch-formation operations use atomic database transactions.

## Higher-level architecture

### Three cooperating responsibilities

1. **Client service and funding:** Client service handles client requests, service relationships, and termination/run-off policy. Payments handles incoming settlement and funding assessment. Together they establish which client requirements MSP is currently fulfilling.
2. **Storage fulfillment:** Storage management reconciles those requirements with existing placements and work in flight. Provider assessment supplies selection/health evidence. Planning, eager transfers, backend commitments, batching, and asynchronous removal form the central storage-maintenance loop.
3. **Client-facing proving:** Proving produces the proofs required for MSP's client-facing datasets, using storage-location information and provider witnesses. Its time-critical collection/submission workflow is distinct from placement repair.

### Major dependency paths

```mermaid
flowchart TB
    Client["Client / Synapse"]
    SP["Storage providers"]
    Chain["Filecoin contracts"]
    Catalogue["Public recovery catalogue - later"]
    subgraph MSP["MSP modular monolith"]
        API["Client API"]
        Clients["Client service + Payments"]
        Storage["Storage management + Provider assessment"]
        Proofs["Proving"]
        Execution["External integration and execution"]
        API --> Clients
        API -->|retrieval locations| Storage
        Clients -->|fulfillment requirements| Storage
        Proofs -->|client membership binding| Clients
        Proofs -->|staged and committed source lookup| Storage
        Clients --> Execution
        Storage --> Execution
        Proofs --> Execution
    end
    Client <-->|requests, status, routing| API
    Client <-->|piece bytes| SP
    Execution -->|provider API operations| SP
    Execution -->|transactions and justified reads| Chain
    Storage -->|versioned export| Catalogue
```

Transaction management, Chain access, provider HTTP adapters, and the signing interface carry out external interactions and report outcomes to the modules that requested them. Live retrieval queries Storage management's placement mapping.

### Two important ownership boundaries

- **Client requirements and backend work:** Client service owns demand on accepted entries. Storage management reads that demand and reconciles shared placements and in-flight work for the same piece and placement profile.
- **Domain decisions and external execution:** Domain modules create durable operations and interpret the results. Transaction management owns revisable outcomes and applicability for MSP-submitted calls. Adapters execute and reconcile provider effects. Modules own their records and expose interfaces to other modules.

PostgreSQL preserves accepted obligations and necessary results across instances. Use [keyed reconciliation](design/execution-and-integrations.md#durable-work-coordination): apply local changes together when possible, make remaining work due, and execute external mutations from durable intent. Retain recovery facts under the [recovery principle](engineering/principles.md#failure-must-not-create-an-unrecoverable-state).

### Working scope boundary

The initial service design covers client admission and deletion, pooled PDP placement and repair, asynchronous backend removal, sampled monitoring, client-facing proving, incoming settlement and funding, direct retrieval routing, and recoverable execution across instances. Client deletion is required for release; its records are not part of the initial admission sketch. Removal workflows and incoming rail settlement are designs, not implemented services.

Public catalogue publication, packing, repair-in-place, and PoRep integration are later capabilities.

## Provider sets

Endorsed providers are held to stronger cooperation requirements than Approved-only providers. Select a suitable, healthy Endorsed provider as the Upload SP. An operator may explicitly authorize a capable Approved-only provider as an exception. If no eligible Upload SP is available, return a retryable admission failure.

When a provider loses endorsement but remains Approved, stop selecting it for new uploads unless it is explicitly authorized as an exception. Assess its existing placements on their own evidence; loss of endorsement alone leaves them in place.

Provider assessment tracks approval and endorsement separately from observed health. Provider-wide suspicion pauses new uploads and replica placements while checks escalate. Responsive copies remain usable for retrieval or repair. An isolated failed probe need not escalate to provider-wide suspicion; replacement at dataset or provider scope requires sufficient evidence at that scope rather than a separate failure for each piece.


## Storage terms

Client-to-MSP and MSP-to-SP deals use separate storage terms, with their own price and currency. The side making the deal chooses the `StorageTermId` and the receiving side accepts it: the client chooses its terms with MSP, and MSP chooses its terms with SPs. Client-side term IDs do not partition shared placement reuse or planning.

Terms are immutable. To change the offering, introduce new terms and disable old terms for new datasets and files. Continue serving existing datasets on disabled terms.

FWSS `352b614` supports signed dataset creation with selected terms. The inspected Synapse helper signs the legacy variant, so SDK integration must provide selected-terms signing and encoding and verify deployment compatibility.

## Acceptance and initial protection

MSP aims to maintain three PDP copies at distinct eligible SPs. An **admission** is one accepted signed AddPieces request, which can also authorize dataset creation. At acceptance, the trusted Upload SP may hold the only copy, still awaiting commitment.

MSP selects the Upload SP at tus preflight. For a new admission, validate caller authority, run exact contract preflight, and establish [parked-source evidence](design/execution-and-integrations.md#parked-source-evidence) for the signed PieceCID. MSP does not verify which upload supplied the piece. Apply the [known-shortfall policy](design/funding-and-lifecycle.md#agreed-admission-policies) only to new admissions, after recovering an accepted replay.

After acceptance, start additional transfers eagerly and proceed with client-facing and Upload-SP AddPieces independently. Either commitment can finish first, while replication continues. Batch the backend AddPieces work. See [ADR 0004](adr/0004-independent-client-confirmation.md) for the trade-off.

### Staging retention

Curio must provide [retention protection](design/execution-and-integrations.md#parking-refresh-and-retention) by PieceCID for a direct-upload source and by exact staging reference for a pull. Establish enough remaining retention before acceptance, then refresh source and destination staging as needed during fulfillment and recovery.

Confirm parking with a HEAD to the selected Upload SP's piece URL. Require HTTP 200 and a Content-Length equal to the expected raw size. The check transfers no body, verifies neither content nor future availability, and creates no reference or lease.

Client-facing and backend AddPieces complete independently. The SDK waits on the returned transaction hash for client-facing inclusion. Storage management trusts [correlated terminal Curio success](design/execution-and-integrations.md#curio-backend-commitments) as evidence of storage and witness availability. Independent [monitoring](#monitoring) verifies those claims; routine fulfillment does not verify every commitment again.

Admission can commit before a transaction hash is available. Wait for the hash outside the acceptance transaction. A disconnect ends that wait; the [hash response and replay contract](design/execution-and-integrations.md#transaction-hash-response-contract) preserves the accepted operation and its status identity.

Each signed entry retains its own membership and interest, including repeated PieceCIDs. They can share backend protection. Backend batches respect Curio's duplicate-subpiece restriction; see [request and entry identities](design/execution-and-integrations.md#request-and-entry-identities). Before retiring staged or committed data, reconcile outstanding operations and any remaining shared interests.

## Storage-fulfillment state model

Client service derives protection demand from accepted ordered entries. Storage management tracks source evidence, placements, and external operations. A placement links one piece to one SP and, once committed, its backend dataset and piece ID. It is the unit of repair. Ordinary client confirmation changes membership, not protection demand.

Derive protection progress from usable sources, established placements, outstanding additions and removals, and desired protection. Staged data can supply bytes; established placements count toward the protection target. In-flight additions account for planned protection.

### Reconciliation contract

Plan each `(PieceCID, required profile)` against current Client demand, matching placements, and outstanding work. Count distinct SPs and publish bounded work for the deficit. Exclude outgoing removals from continuing protection; their bytes may still be a source.

Use the [storage model's protocol](design/storage-model.md#planning-consistency-protocol) for demand changes, planning, batch freezing, outcome application, and removal authorization. Planning locks the key in a short `READ COMMITTED` transaction, not a lease. Release database locks before provider calls, signing, or RPC.

### Interleavings that constrain the implementation

- **Concurrent planning:** If two planners see one copy against a target of three, the second accounts for the work the first published before deciding whether to add more.
- **Removal and re-addition:** The old placement's removal and the new placement's addition may finish in either order, including at the same SP. Apply each result to the placement it names.
- **Late completion and owner loss:** An issued request can finish after demand or ownership changes. Ownership checks reject stale local writes. Apply observed effects only to the original operation, under its integration's recovery contract.

## Dataset topology and AddPieces batching

One Rhizome service can serve client datasets on multiple chains through [deployment-scoped client routes](design/execution-and-integrations.md#deployment-scoped-client-api), with one FWSS binding per chain. Each database uses one pinned backend chain. Client chains share [compatible backend protection](design/storage-model.md#reuse-compatibility); see [ADR 0002](adr/0002-shared-backend-protection.md).

Pool pieces from many client datasets into fewer backend SP datasets. A client's pieces can span several backend datasets. Batch AddPieces by destination dataset and retain placement-level membership and outcomes.

### Batch concentration and destination rotation

Operators register pre-provisioned backend datasets. Use one pool for normal and repair work, without hot or spare designations. At each batch boundary, rotate among eligible compatible datasets at the selected SP. Making a dataset ineligible stops new work without invalidating existing memberships or retargeting issued batches. See the [destination and batch records](design/storage-model.md#initial-protection-records).

### Urgency-sensitive batching

Give work restoring a second copy a shorter batching window than work restoring a third. Persist readiness and deadlines across scans and failover. Flush when a size or transaction limit is reached or a member's deadline is due.

### Stalled pulls and overlapping attempts

Each [pull operation](design/execution-and-integrations.md#provider-pulls) transfers one piece; batch AddPieces commitments, not pulls. A stalled pull can justify a bounded alternative while its outcome is still unknown, especially for sole-copy data. Recheck demand before committing a late pull. Uncommitted staged data can expire; an issued AddPieces operation remains subject to reconciliation.

## Repair

Repair uses the same planning, eager transfer, and batched AddPieces as initial replication. Dataset or provider evidence can trigger reassessment of many placements at once, with each placement retaining its own urgency, source, destination, and outcome. Keep old copies available as sources until removal is warranted.

### Future pathway: repair-in-place

In a future repair-in-place flow, an SP would restore an existing placement from an alternative source supplied by MSP. This requires its own authorization and completion rules.

### Repair completion

Replacement completes when the [backend status contract](design/execution-and-integrations.md#curio-backend-commitments) confirms an addition at another eligible SP, before any later proving or monitoring. Positive invalidation returns the piece to reconciliation.

### Placement sharing

Reuse established and in-flight placements across interests for the same piece and [placement profile](design/storage-model.md#reuse-compatibility). A placement counts for only that profile. Unrelated metadata, client terms, and client chains do not partition coverage.

## Client piece removal and asynchronous backend removal

Scheduling a client-facing removal leaves the piece provable. The [deleting interest](design/storage-model.md#client-piece-deletion) retains backend copies until on-chain deletion meets the configured confidence threshold. Authorize backend removal separately; keep copies that other interests need. If the piece is added again after removal has been issued, reconcile both operations against their own placements.

The [removal design](design/storage-model.md#client-piece-deletion) is required for release but remains separate from the admission and initial protection records.

## Client termination and the funding buffer

Termination requires operator approval initially and leaves approximately 30 days of buffered funds for existing commitments. Run-off policy determines the duration of proving and protection as MSP continues service or rolls off storage. Retain shared placements for active clients. See the [lifecycle design](design/funding-and-lifecycle.md) for the preceding funding policy.

## Monitoring

Separate monitoring samples possession and escalates to targeted checks at placement, dataset, or provider scope. It supplies independent evidence for repair; it is not a gate on backend commitment confirmation.

## Proof witnesses and client-facing proving

### Shared Curio endpoint

Curio needs a piece-level Merkle-witness endpoint for both staged and committed data. A piece parked at the Upload SP must be eligible before any backend AddPieces inclusion; otherwise the client-facing dataset can need a proof before any provider can supply it. Staged witness availability does not count as established protection.

Use PieceCID and committed-tree leaf positions so requests do not require a backend dataset or piece ID. Authorize access to the provider's staged or committed data, including under Curio's private-data model. MSP verifies leaves and branches against the expected PieceCID and positions. Bound leaves, bytes, branch lengths, and total request time. Verify that staged data can serve witnesses within the first applicable proof deadline, including any cache preparation. Attribute failures to the provider even when another provider supplies the witness.

### Recoverable proof rounds

The [proving design](design/proving-and-assessment.md) owns the chain schedule, dataset work leases, witness collection, and exact proof actions. Client service owns the dataset registry. Proving owns the proof → scheduled deletion processing → next period sequence. Persist submission intent; add round and witness checkpoints only if measured takeover cannot meet the deadline by recollecting. Backend copy release follows its separate confidence gate.


## Chain inputs: receipt-first reconciliation

For MSP-submitted transactions, prefer receipts and targeted current-state reads. Use bounded event discovery where required for those operations or managed lifecycle state. Do not use it to discover unreported Curio commitments.

### Required recovery behavior

After an outage, reconcile known client and backend resources and interrupted operations, including lasting changes such as dataset termination. Discover managed resources only where the owning workflow requires it; inventory of unreported Curio effects is outside routine fulfillment. Chain-dependent decisions require an identified consistent view and reorg handling. Apply the [confidence gate for irreversible actions](design/execution-and-integrations.md#chain-confidence-for-irreversible-actions).

### Chain-access boundary

Chain access selects a view identified by chain, immutable block or tipset reference, height or epoch, observation time, and confidence. Related decision reads use one view; domain APIs retain its reference and freshness. Chain access owns RPC and canonicality. Domain modules interpret the observations.

Receipts resolve submissions, lifecycle reads recover managed resources, and funding observations support policy. Restart inexpensive reads from their stable resource or operation key; retain the resulting facts and work needed for decisions and recovery. Recheck canonicality for revisable outcomes.

### Read failures, freshness, and reorgs

A failed RPC leaves the observation unknown. Transaction management reconciles [client-facing reorgs](design/execution-and-integrations.md#addpieces-inclusion-and-reorgs) for MSP-submitted transactions; callers consume its applicable outcomes. Storage reassesses known backend commitments under the [Curio status contract](design/execution-and-integrations.md#curio-backend-commitments). Preserve accepted intent and physical transfers across forks.

### Recovery ordering

Refresh the relevant obligation and backend lifecycle before dependent repair, per resource. A terminated backend dataset prompts reassessment while its client obligation is active; client-facing termination enters run-off.


## HA implications to resolve

- Recover durable work after instance loss. Ownership generations fence stale local writes while the current owner reconciles requests that may already have taken effect.
- Coordinate signing, sending-account nonce allocation, submission, replacement, and receipts across instances.
- Retain the identity and confidence of chain observations so domains can reconcile revisions.

### Recoverable external operations

Persist stable intent before an external effect and retain the evidence the operation's recovery contract requires. Recover the accepted client obligation after any interruption; this does not require accounting for every unconfirmed provider-relayed effect. Resolve or safely replay direct submissions under the original identity. For Curio commitments, poll a saved handle, but do not replay a possibly issued POST or discover unreported effects; use [bounded replanning](design/execution-and-integrations.md#curio-backend-commitments) to recover protection instead.

Storage execution records cover placement work, eager transfers, batches with ordered signed payload and client nonce, and exact removal operations. A placement belongs to at most one frozen batch. Preserve the frozen payload once its authorization may have escaped; an alternative authorization requires a new placement, though it may reuse parked bytes. Apply outcomes to the exact memberships they name.

Transaction management coordinates sending-account nonces and retains exact signed bytes and hashes for direct submissions. It also owns [FWSS nonce claims](design/storage-model.md#acceptance-records) by chain, payer, and client nonce; the chain pins the FWSS contract. Curio retains the frozen backend authorization and separately controls its sending-account nonce.


## Transaction submission and completion

Transaction management accepts durable logical-operation requests, coordinates sender nonces and signing, and handles broadcast, rebroadcast, and replacement. It publishes the applicable outcome and revises it when evidence changes. Callers apply business consequences without maintaining a second chain-branch stamp.

### Local atomic enqueue and durable completion

Record the domain operation and Transaction management request together in a short transaction through their APIs. [Publish the outcome and wake its caller](design/execution-and-integrations.md#transaction-outcome-publication) atomically; the caller reads the current outcome and records its application. Fee replacements are attempts of the same logical operation. Provider-relayed AddPieces retains its FWSS client nonce while the SP controls its sending account.

## Wallet/keystore candidates

Review these candidates for the initial key-custody and signing-audit scope, including transaction and typed-data signatures:

- [Clef](https://geth.ethereum.org/docs/tools/clef/rules): attested approval rules can inspect transaction destination, value, and calldata. Evaluate unattended operation, typed-data signing, policy auditing, and HA behavior.
- [Web3Signer](https://docs.web3signer.consensys.com/reference/api/json-rpc): exposes transaction and typed-data signing APIs, with optional transaction submission.

Choose the tool and backend, integration protocol, account roles, audit integration, and availability and recovery arrangements during signer integration. Verify Filecoin compatibility, audit behavior, and failover behavior.

## Agreed ownership and client-addition walkthrough

Each module owns its records and exposes interfaces; other modules do not mutate its tables. The admission design describes its [records and constraints](design/storage-model.md#admission-persistence) and [transaction-aware APIs](design/storage-workflows.md#local-transactions-and-module-apis).

| Owner | Responsibility |
| --- | --- |
| Client service | Client authorization, add/remove requests and their results, client deals, termination/run-off, and service policy when funding changes. |
| Payments | Incoming rails and their settlement, client funding/allowance health, and readiness of MSP accounts funding backend commitments. |
| Storage management | Staged sources, backend placements and datasets, reconciliation, transfers, AddPieces batches, and asynchronous removals. |
| Provider assessment | Approved/Endorsed sets, capabilities, observations, and health/eligibility assessments. |
| Proving | Client-facing proof rounds, witness collection, assembly, and durable submission intent. |
| Transaction management | Durable transaction requests, sender nonce and signing coordination, broadcast/replacement, and revisable outcomes with caller wakes. |
| Shared chain/signing infrastructure | Chain reads/RPC and the signing interface; not the domain decision to continue or withdraw service. |

### Payments lifecycle

Payments tracks funding at payer/account and payment-asset scope, supplies readiness observations, and owns incoming-rail settlement intent and progress. Ongoing assessment considers account-wide funding, allowances, lockup, and projected horizon. Payment health informs Client service policy.

Clients maintain their Filecoin Pay balances. Settlement draws on deposited funds. MSP seeks operator approval before termination and evaluates funding from current account evidence. The [settlement contract](design/funding-and-lifecycle.md#incoming-rail-settlement) defines receipt interpretation and partial progress.

### Funding shortfall response policy

When available without significant overhead, anchor a grace condition to the contract-indicated unfunded epoch from `getAccountInfoIfSettled(token, payer)`. Re-evaluate current funding and applicable policy at grace or extension expiry and before approved termination. Replenishment clears the pending condition. The [funding and lifecycle design](design/funding-and-lifecycle.md) covers admission gates and post-acceptance policy.

### Addition walkthrough

1. Client service validates/correlates the signed request and its distinct ordered entries, recovers accepted replays, and runs new-admission preflight/source confirmation with Payments context.
2. One short transaction records admission and ordered entries, publishes current source facts, makes the planning keys due under their locks, and enqueues the client-facing transaction. There is no separate interest copy.
3. Storage management reads live demand from Client service and plans only the remaining protection deficit for that key. Transfers and backend commitments proceed alongside the client transaction.
4. Client service applies the Transaction management outcome and wakes affected planning keys when demand changes. Confirmation normally changes only the membership.
5. Payments continues funding and settlement independently. When an operator-approved termination takes effect, run-off begins while issued storage work is reconciled.

### Interest application and concurrency

Client service changes demand and wakes Storage under the same [planning-key locks](design/storage-model.md#interest-application-and-reconciliation). The [admission outcome worker](design/storage-workflows.md#durable-discovery) applies the current outcome and consumes its due marker in a short database transaction without a lease.


## Retrieval and placement publication

### Agreed external surfaces

Provide a PDP-compatible retrieval redirect and location-resolution API with preferred and alternative direct-download locations. Storage management owns the durable client-piece-to-representation/placement mapping that live retrieval queries.

The later public catalogue publishes versioned snapshots of that mapping independently of MSP. Each advertised version must be complete enough for a consumer to reconstruct the current mapping without the MSP database or internal event history. Placement changes trigger asynchronous publication. Publish a replacement before intentionally retiring the last published usable representation; publishing is not the backend commitment confirmation step.

Continuation of care when the original MSP stops operating means clients can transition to another MSP. This is a later catalogue and handoff concern, separate from Rhizome instances recovering their own durable work.

### Future packing

Future packing can map multiple client pieces into one provider-facing representation. Preserve the distinction between original identity, representation, and provider locations. The packing format, extraction descriptors, and publication details remain to be designed.


## Provider and SDK integration seams

- [Upload preflight](design/execution-and-integrations.md#upload-preflight-and-destination-handoff) gives Synapse an MSP upload ID and an authorized tus Creation URL. The SDK creates, uploads to, and reads results from the selected SP; signed AddPieces stays with MSP.
- Curio needs [parking refresh](design/execution-and-integrations.md#parking-refresh-and-retention), [MSP JWT authorization for direct pulls](design/execution-and-integrations.md#provider-pulls), and a [piece-witness endpoint](#shared-curio-endpoint) that supports staging.
- For [backend commitments](design/execution-and-integrations.md#curio-backend-commitments), verify Curio's `201 Location` and the correlated terminal result from its status endpoint.


## Open questions

### Q1: Curio witness API

**For the Curio team.** How will Curio authorize PieceCID-based witness requests for staged and committed pieces under its private-data model? What work must finish before a parked piece can serve a witness within the proof deadline?


