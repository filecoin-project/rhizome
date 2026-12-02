# Storage identity and invariants

An admission is one accepted signed AddPieces request, optionally combined with dataset creation. This model defines storage identities, protection accounting, consistency rules and [admission records](#admission-persistence). The [workflow](storage-workflows.md) defines transaction boundaries and module APIs; terms are in the [glossary](../../GLOSSARY.md).

## Protection policy

Storage management targets three suitable PDP placements at distinct SPs and shares compatible established placements and in-flight work across client interests. A piece may have several placements at one SP, including during removal/re-addition overlap.

[Execution contracts](execution-and-integrations.md) own admission identity, replay, upload routing, and source confirmation. [Funding policy](funding-and-lifecycle.md#agreed-admission-policies) owns client preflight and known-shortfall gates.

## Independent facts

| Fact | Meaning |
| --- | --- |
| Client interest | One client-facing relationship requires protection for a piece; demand starts at acceptance, before chain inclusion |
| Availability observation | An attributed, timed observation that a source serves the piece |
| Placement | An intended or established storage relationship at an SP, with its exact backend membership |
| External operation | A requested effect with stable identity, payload and observed outcome |

Compute protection per interest from these records using the accounting rules below.

## Logical identities and ownership

Each record has a defined identity and owner:

| Identity / record | Owner | Key and purpose |
| --- | --- | --- |
| PieceCID | Referenced by domain owners | Immutable content identity |
| Client-facing dataset and membership | Client service | Chain/contract context and assigned client-facing membership key |
| Admission | Client service | Chain + FWSS contract + payer + client nonce, bound to the accepted request; creation and addition share nonce constraints |
| Admission entry | Client service | Request identity + zero-based entry index, retained through confirmation, membership assignment and removal |
| Placement identity | Storage management | Exists independently of backend assigned IDs; distinguishes old/outgoing and new placements at the same SP |
| Backend membership | Fields of a committed placement, owned by Storage management | SP, chain/contract context, backend dataset ID and piece ID identify the exact relationship targeted by removal |
| Transfer identity | Storage management | Stable replay/status identity and exact request, retained through retry and takeover |
| Commit-batch identity | Storage management | Fixed destination, ordered placement/piece entries, payload and authorization; each placement's outcome maps to its corresponding entry |
| Removal identity | Storage management | Exact targeted membership and immutable issued request, independent of renewed demand |
| Logical transaction request | Transaction management | Stable caller operation key; distinct from transport nonce, signed transaction hash, and replacement attempts |
| Chain view | Shared chain access | Chain identity, immutable block/tipset reference, observation time and confidence |
| Availability / health observation | Assessment/storage interfaces | Source attribution and the evidence used for assessment and action |

Each ordered AddPieces entry retains its admission/interest identity when confirmation assigns a client-facing membership. Repeated PieceCIDs therefore produce separate, independently removable interests, even when they share protection. A fresh request nonce creates new additions. The [admission execution contract](execution-and-integrations.md#request-and-entry-identities) defines keys, shared create/add nonce constraints, replay, and correlation.

Storage management owns the durable original-piece-to-representation/placement mapping. Each initial placement stores the original piece directly. Location and proof APIs expose typed original-piece, direct-representation and placement references.

## Demand and protection accounting

For a particular interest, accounting must distinguish:

- **Established protection:** committed placements suitable for the interest, with usability assessed from current evidence.
- **Available sources:** observed usable data locations, including staging and outgoing placements, that can supply replication or repair.
- **Planned protection:** suitable outstanding work, including transfers and unconfirmed commitments, while it remains within its coverage window. Use it to calculate the remaining deficit, not to report established protection.
- **Outgoing protection:** placements with authorized removals, excluded from established protection.

Count distinct suitable SPs toward each active interest's three-SP target. Shared placements can satisfy several interests simultaneously.

Keep the coverage deadline on the candidate placement or operation, not in a separate coverage table. Under the piece lock, derive which additional SPs have live planned coverage, which SPs provide established protection, and which sources are usable. The deadline bounds how long a candidate suppresses an alternative; expiry changes neither the escaped intent nor what it did. An alternative needs current demand, a fresh identity, and a bounded retry budget. The [backend execution policy](execution-and-integrations.md#curio-backend-commitments) owns the effect of nonconfirmation.

Alice and Bob can share three suitable placements. Alice's withdrawal leaves the protection Bob requires in place. Coordinate this sharing [per piece](#planning-consistency-protocol).

### Client piece deletion

This section defines the intended removal workflow; client removal and backend copy release are not implemented end to end.

After canonical inclusion of [`PiecesScheduledForRemoval`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1029-L1040) for an exact membership, Client service changes the interest to `retain_for_proving` in the same transaction that records the scheduling outcome. The piece can still be challenged. Under the piece lock, Storage management retains all usable committed copies; do not intentionally downsize because an interest is deleting. If there is no continuing, authorized, witness-capable committed copy, plan to establish one. A staged copy can supply witnesses or repair bytes but does not satisfy this requirement. Other active interests still require their normal protection.

Proving processes scheduled deletions and supplies the exact [`PiecesRemoved`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1093-L1110) outcome to Client service. Transition to `released` only when that membership's removal meets the [irreversible-action confidence gate](execution-and-integrations.md#chain-confidence-for-irreversible-actions). Retain the release evidence on the interest and validate its branch before authorizing or issuing removals that depend on it. If a reorg invalidates the removal or its confidence, restore `retain_for_proving` if the schedule still applies, or `protect` if it no longer does and the membership remains live. Restore demand in the transaction that applies the correction. Preserve the removal intent for reconciliation. Never apply an old outcome to a re-added membership.

## Invariants and atomicity

1. **One entry, one continuing interest:** acceptance applies demand atomically; ordinary confirmation does not rewrite the interest.
2. **Relationship-scoped changes:** apply withdrawals and restorations only to the original entry, using the exact inclusion binding when membership evidence is involved.
3. **Shared retention:** a placement required by any continuing compatible interest cannot be authorized for removal as though unneeded.
4. **Serialized planning decisions:** each committed plan accounts for interests, placements, and outstanding work within its consistency scope. Two transactions cannot both publish additions based on the same stale deficit.
5. **Removal orders against demand:** removal authorization checks current locally applied demand and records outgoing state plus the exact removal operation atomically under the same consistency protocol as demand changes.
6. **Immutable escaped work:** a possibly issued request/authorization retains its identity and payload. Demand changes trigger reconciliation, not rewriting its history.
7. **One frozen batch per placement:** a placement appears in at most one frozen batch. Its entry is the assignment; alternate authorizations use new placement identities, though parked bytes may be reused. Signing/network I/O occurs after freezing.
8. **Specific outcome application:** record an operation result and its exact affected placements atomically, with chain reference where applicable. Reapplying the observation cannot create another placement or erase unrelated/newer work.
9. **Bounded uncertainty:** keep issued intent immutable. Reconcile exact operations when required, or retain minimal issue evidence and replan as allowed by the Curio backend contract. An unconfirmed attempt by itself cannot establish protection or authorize a removal.
10. **Recoverable follow-on work:** applying an interest or outcome atomically leaves its reconciliation discoverable.

Modules access records through their owners' interfaces. Planners use Storage management's applied interest view. A new admission commits its interest under the same piece lock as removal authorization. An authorized removal counts as outgoing until it is resolved or cancelled. Under the piece lock recheck demand before marking a removal as possibly issued; cancel an unissued removal if the placement is needed again.

## Reuse compatibility

Rhizome configuration supplies the backend deployment. Database initialization pins it in the [installed storage schema](../../internal/platform/postgres/storage.sql). Before serving requests or claiming work, each process checks that its configured backend resolves to that pin, including the chain's configured PDP verifier and Filecoin Pay v1 addresses. Missing or mismatched bindings prevent startup. Ordinary startup does not create or overwrite the pin; changing an existing database's backend is outside this design.

The shared backend supplies provider eligibility, funding and destination checks, and commitment targets. Persist the exact backend binding with issued work; never derive it from the client route.

PieceCID is deployment-independent. Interests across client chains can share suitable placements and work in flight despite different prices, currencies, or StorageTermIds. Keep client memberships, proving, and payment obligations separate. Do not retire a placement while another interest needs it.

Verify that two processes with the same backend configuration use the same PieceCID coordination row. On a missing pin or a configured chain, FWSS, PDP verifier, or Filecoin Pay v1 mismatch, verify that startup fails without changing the pin or claiming work.


## Planning consistency protocol

Use one stable coordination row per PieceCID. The database pins one backend deployment, so interests from all client deployments share this serialization point.

### Single-piece decisions

1. Start a short PostgreSQL transaction at `READ COMMITTED` and ensure the canonical coordination row exists through a uniqueness-protected creation path. Concurrent first admissions must converge on that same row.
2. Acquire its row lock before reading mutable decision inputs.
3. After acquiring the lock, read current interests, placements, and operation/batch state. After waiting, see the predecessor's committed changes rather than a stale pre-lock snapshot.
4. Apply the domain change and publish durable follow-on work atomically. Preserve stable external operation identities and the exact immutable payload of issued work.
5. Commit, releasing the lock. Execute external I/O only from durable intent after that transaction.

All planning-fact mutations follow this protocol: interest application, placement intent, transfer results, removal authorization, batch assignment and backend outcomes. A planning pass is SQL-only and uses the piece lock, not a worker lease. Leases fence the separate executors that span I/O.

When a fact change does not plan immediately, it leaves the piece's due marker set in the same transaction. The planner later acquires the same row and reads current inputs.

Retain coordination rows while interests, placements, unresolved operations or reconciliation refer to them. Creation and any later cleanup preserve one serialization point under concurrent access.

### Multi-piece batches and lock order

Batch discovery reads candidate ready placements. A bounded freezing transaction takes distinct piece locks in canonical order, rechecks need/readiness and absence of a prior frozen entry, then validates that the destination dataset is open and matches its creation result with the configured canonical depth. Persist the exact ordered entries atomically, preserving every signed entry and interest.

For paths that combine these locks, use this order:

1. Shared chain reconciliation basis (`FOR SHARE`) if validating chain applicability; then Client admission rows in ID order if the transaction changes Client records.
2. Distinct piece rows sorted by `piece_cid` bytes, then destination slots/datasets by ID.
3. FWSS nonce claims by `(chain_id, fwss_address, payer, nonce)`, then placement, batch and operation rows by ID. Take Transaction management request locks after the piece locks on paths that use both.
4. Separate scheduling rows last, under the [work coordination contract](execution-and-integrations.md#durable-work-coordination).

Acquire all affected piece locks before applying a multi-piece change. A caller that learns it needs another piece key after taking later locks rolls back and retries with the full key set. Storage paths do not acquire Client admission locks after taking piece locks.

Apply batch outcomes under the affected piece locks, recording the attributed result and exact placement changes together. Fetch provider status and any required chain evidence outside the transaction; recheck applicability in the transaction before committing.

Bound transaction work and lock acquisition. On contention, timeout or deadlock, roll back the attempt and retry the durable work.

### Assessment inputs

The protocol serializes local planning facts. Provider assessments and chain observations supply attributed decision evidence; changes trigger bounded reassessment of affected placements. Planning and batch-freezing budgets follow the workload envelope.

### Required concurrency scenarios

- Two initial admissions of the same piece create/find one coordination row. The second planner sees the first's published placement work, even if the clients use different StorageTermIds.
- Alice's withdrawal and Bob's acceptance order through the same piece row. If Bob accepts first, removal authorization sees his interest. If removal was authorized first, recheck Bob's demand before marking it as possibly issued. A possibly issued removal remains outgoing and is reconciled against its exact target.
- Two batch workers selecting overlapping placements cannot assign the same placement to different frozen batches.
- Applying A-old's removal and A-new's addition, in either order, changes only their specific placements.
- Process loss releases PostgreSQL locks without erasing committed intent. Recovery reacquires the row and re-evaluates; it does not depend on the former instance returning.

## Admission persistence

The installed PostgreSQL baseline is defined by [core](../../internal/platform/postgres/schema.sql), [network registry](../../internal/platform/postgres/networks.sql), and [storage](../../internal/platform/postgres/storage.sql) SQL, composed by the [installer](../../internal/platform/postgres/db.go). Those files are the executable schema; the contracts here describe ownership, durable facts, and invariants, not table layouts.

### Acceptance records

The network registry binds each EVM chain ID to one PDP verifier and one Filecoin Pay v1 address. An FWSS deployment is identified by its chain and FWSS address. A registry row does not enable a client route. Preserve stable bindings in accepted and escaped operations; register a new FWSS address rather than repointing the existing binding.

Client service owns the accepted request envelope, durable transaction reference, and ordered entry identities. It records those atomically in the [acceptance transaction](storage-workflows.md#acceptance-and-concurrent-replay) after validation, required preflight, and positive parked-source evidence.

Transaction management owns FWSS nonce claims. Each `(chain_id, fwss_address, payer, nonce)` maps to its logical operation and authorization digest. Creation and addition share this key space, including when one FWSS serves both client and backend roles. Owners claim through Transaction management's API in key order in the same commit as their operation.

Owner APIs validate authorization bindings, complete nonce claims, contiguous entry indexes and an applied interest per entry before commit.

Client service owns preflight upload records: MSP upload ID, deployment, immutable constraints, the chosen provider binding and creation deadline. The [preflight contract](execution-and-integrations.md#upload-preflight-and-destination-handoff) owns authenticated client binding. An upload record identifies the provider; it is not an admission, nonce claim, or evidence of uploaded bytes.

Retain the complete typed accepted envelope, including the original domain, digests, signed fields and array order, dataset route or creation variant/terms, and exact call. Equivalent encodings and separately valid equivalent signatures compare equal on replay; execution keeps the first accepted authorization and call.

Keep each ordered entry and its upload attribution; an upload ID is routing metadata, not proof of provenance. Readiness is an acceptance precondition, not a long-lived per-entry flag. Storage management owns the live parking guarantee for each source and PieceCID (exact staging reference for pulled data). Acceptance publishes that guarantee in the same transaction as demand, including for repeated entries. The guarantee and its refreshes are not copied onto interests or entries. A separate admission-time observation is useful only for a named audit or recovery consumer and does not advance the live guarantee.

An entry's continuing service intent is distinct from its current retention requirement. Acceptance establishes both; explicit withdrawal ends service intent. A chain-derived failure can release demand without cancelling service intent, so reorg reconciliation can restore it. On-chain removal follows the [deletion rules](#client-piece-deletion). Request cancellation preserves accepted intent.

### Execution and inclusion records

| Owner | Durable facts and invariants |
| --- | --- |
| Transaction management | One logical request per caller operation with its exact call and caller wake key. Reserve the transport nonce on the sending account. Preserve exact signed attempts and hashes; the original hash remains the SDK's status alias. Store applicable receipt evidence and revisable outcomes; wake the caller with changes. |
| Chain access | A branch token per chain changes on a known fork, not on ordinary head advance. Validate applicability under the shared basis lock before publishing or consuming a chain-dependent outcome. |
| Client service | A coalesced wake per admission, exact applicable inclusion evidence, and membership resolution to ordered entries. Keep the inclusion binding when another operation names it. Resolution must reject an inapplicable inclusion. |
| Client service (planned removal) | Keep the exact entry, inclusion, and external removal target and the evidence authorizing release. |
| Payments (planned rail reconciliation) | Keep a coalesced key for dataset discovery; resolve account and rail identities in their chain-wide Filecoin Pay namespaces. |

`client_inclusions` stores one validated `(dataset, first assigned piece ID, count)` per successful inclusion revision. Entry `i` maps to `first + i`; validate the exact count and contiguous order without `uint64` overflow before storing the range. Membership lookup uses the range only when the admission and its transaction outcome name the same inclusion revision and that outcome is validated on the current chain branch. Retain historical assignments while durable actions reference them, but do not use them to resolve current witnesses or authorize new removal work.

The **inclusion revision** is the outcome revision that established the current successful inclusion. Carry it through subsequent evidence updates. Invalidation clears it; restoration or a changed binding uses the new outcome revision. Revalidate inclusions against the current branch token before applying their mappings.

Use [transaction outcome publication](execution-and-integrations.md#transaction-outcome-publication). Callers record applied revisions in the same commit as their domain writes.

The SDK derives success and ordered IDs from transaction inclusion. Client service applies the corresponding inclusion and resolves it to ordered entries independently. Retain receipt evidence and removal targets needed by unresolved work and supported replay.

Transport allocation locks the sending account, checks attributed chain evidence and reservations, and reserves an available nonce. Sign outside the transaction and persist signed bytes under that assignment's live ownership generation. Resolve the old assignment and current operation intent before allocating a replacement transport nonce.

Before reconciliation reads, capture operation revision, ownership and branch token. Take the branch-row and operation locks and recheck those values before publishing. `ReadOutcome` returns `revalidation_required` until its saved branch is validated. Sender allocation takes the account lock before the request lock. These paths stay within Transaction management and Chain access.

Apply the [recovery principles](../engineering/principles.md#failure-must-not-create-an-unrecoverable-state) to durable records and restartable reads.

### Interest application and reconciliation

Client service owns admission entries and client-facing membership bindings. Apply initial demand and later retention changes through Storage's API in the transaction that records the corresponding Client decision. The caller holds the admission lock and validates the current outcome or exact removal evidence; Storage writes only its own interest records under the piece locks. There is no intermediate interest inbox or delivery revision.

Key an interest by the ordered admission entry and index it by canonical PieceCID. Keep only the retention requirement: normal protection, retention for proving during deletion, or no demand. Retain applicable release evidence and the exact membership it names when release depends on on-chain deletion. Source availability and retention guarantees belong to the staged source; Client service owns membership lookup. Routine client confirmation does not rewrite the interest.

If retention or the evidence Storage needs changes, make the piece due in the same transaction. Applying the same decision again leaves the interest unchanged. A stale outcome cannot change demand: check the current branch and outcome or exact removal binding before calling Storage, rather than ordering forwarded snapshots.

Under the piece lock, a planning-fact change makes the piece's indexed due marker ready, preserving any earlier time. A worker claims a due piece by taking that row lock, for example with `FOR UPDATE SKIP LOCKED`. It reads current facts, publishes only the remaining deficit, and clears or reschedules the marker in the same transaction. There is no separate job or lease. A later writer takes the same lock and makes the piece due again.

### Initial protection records

Storage management records placement work, transfers, fixed commitment batches and exact backend memberships:

| Storage-management record | Required fields and constraints |
| --- | --- |
| Destination dataset | A provider's open destination on the pinned backend. Persist standalone creation intent and nonce claim before signing. Open only on correlated Curio success and the configured canonical creation depth. |
| Placement | Stable identity scoped to piece and destination, independent of any assigned membership. Allow multiple placements at one SP; each frozen authorization names its own placements. |
| Transfer | One piece, exact destination/parameters and source, stable replay identity and due work. A renewed JWT does not change the request identity. Successful transfer publishes the staging reference and guarantee on the staged source. |
| Commitment batch | Fixed destination and exact ordered entries, nonce claim and signed request. Each entry assigns one placement; no repeated PieceCID in the same batch or multiple frozen assignments to one placement. Retain immutable issue evidence and the applicable result, not a submission ladder or raw response history. |
| Staged source | Provider and PieceCID for a direct upload or the exact provider staging reference for a pull. The source owns its current guarantee. Retain the requested deadline for a still-unresolved refresh; only a validated result can extend the guarantee. Do not retain a second effective deadline on the finished refresh. |
| Backend membership | A batch pins its exact destination and stores the validated first piece ID and count. Derive each piece ID from that range and its frozen entry index. Publish or clear the assignment and its confirmation together under the affected piece locks. Count only applicable confirmations for the exact parent creation, independent of which dataset is currently selected for new batches. Resolve new reads via the provider's configured origin; the batch stores no retrieval URL. Preserve exact historical bindings named by durable actions. |
| Backend removal (planned) | Keep the immutable target, exact placement, and applicable membership evidence. Revalidate before issue and apply outcomes to that binding even if demand has since changed. |

Direct transaction effects and replayable pulls and refreshes follow their own recovery rules. For create and append, use the [Curio status contract](execution-and-integrations.md#curio-backend-commitments); a lost handle is not an invitation to replay or start discovery. Lifecycle and funding observations follow their own freshness schedules.

