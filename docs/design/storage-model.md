# Storage identity and invariants

An admission is one accepted signed AddPieces request, optionally combined with dataset creation. This model defines storage identities, protection accounting, consistency rules and [admission records](#admission-persistence). The [workflow](storage-workflows.md) defines transaction boundaries and module APIs; terms are in the [glossary](../../GLOSSARY.md).

## Protection policy

Storage management targets three suitable PDP placements at distinct SPs and shares compatible established placements and in-flight work across client interests. A piece may have several placements at one SP, including during removal/re-addition overlap.

[Execution contracts](execution-and-integrations.md) own admission identity, replay, upload routing, and source confirmation. [Funding policy](funding-and-lifecycle.md#agreed-admission-policies) owns client preflight and known-shortfall gates.

## Independent facts

| Fact | Meaning |
| --- | --- |
| Client demand | Retention derived from an accepted Client entry and its applied decisions; starts at acceptance |
| Availability observation | An attributed, timed observation that a source serves the piece |
| Placement | An intended or established storage relationship at an SP, with its exact backend membership |
| External operation | A requested effect with stable identity, payload and observed outcome |

Compute protection per interest from these records using the accounting rules below.

## Logical identities and ownership

Each record has a defined identity and owner:

| Identity / record | Owner | Key and purpose |
| --- | --- | --- |
| Planning key | Storage management | `(PieceCID, required profile)`; one `piece_work` row for locking and scheduling |
| Client dataset | Client service | Stable local identity; unique `(chain_id, payer, client_dataset_id)`. Bind the verifier ID to the applicable creation result. |
| Admission | Client service | Stable local ID; logical AddPieces identity `(chain_id, payer, nonce)`, bound to the exact accepted request and dataset |
| Admission entry | Client service | Admission ID + zero-based ordinal. Indexed by PieceCID for demand; retained through membership assignment and removal. |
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
- **Available sources:** staged or committed copies that can supply bytes for replication or repair, subject to [source access rules](#source-access). Outgoing placements can still be sources.
- **Planned protection:** suitable outstanding work, including transfers and unconfirmed commitments, while it remains within its coverage window. Use it to calculate the remaining deficit, not to report established protection.
- **Outgoing protection:** placements with authorized removals, excluded from established protection.

Count distinct suitable SPs toward each required profile's three-SP target. A placement counts for exactly one profile, but serves any number of entries with that same profile. Two destinations at one SP count once. Use correlated Curio confirmations and their ordered assignments as storage and witness-source evidence under the [backend commitment contract](execution-and-integrations.md#curio-backend-commitments). Independent monitoring verifies those claims and feeds repair. Do not add a per-confirmation receipt-decoding or committed-witness readiness gate; [Proving](proving-and-assessment.md) still verifies the witnesses it uses.

Keep the coverage deadline on the candidate placement or operation, not in a separate coverage table. Under the planning-key lock, derive established and planned coverage for that key. The deadline bounds how long a candidate suppresses an alternative; expiry changes neither the escaped intent nor what it did. An alternative needs current demand, a fresh identity, and a bounded retry budget. The [backend execution policy](execution-and-integrations.md#curio-backend-commitments) owns the effect of nonconfirmation.

Alice and Bob can share the same three placements if they request the same piece and profile. Alice's withdrawal leaves the protection Bob requires in place.

### Client piece deletion

Client deletion is required for release of a live membership. These are retention rules for the existing deletion design, not a new lifecycle or schema; client removal and backend release are not implemented end to end.

After canonical inclusion of [`PiecesScheduledForRemoval`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1029-L1040) for an exact membership, Client applies `retain_for_proving` with the scheduling outcome under the affected planning-key lock. Do not intentionally downsize usable committed copies for that key while the entry can be challenged. If no continuing, authorized, witness-capable committed copy remains for the key, plan to establish one. Staging may supply witnesses or repair bytes but does not satisfy this requirement. Other entries still require their normal protection.

Proving supplies the exact [`PiecesRemoved`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1093-L1110) outcome to Client. Release only that entry's demand when removal meets the [irreversible-action confidence gate](execution-and-integrations.md#chain-confidence-for-irreversible-actions). Preserve the exact membership and release evidence; revalidate before authorizing or issuing dependent removal. If a reorg invalidates removal or its confidence, restore `retain_for_proving` if the schedule still applies, or normal protection if the schedule is gone and the membership remains live. Correct the Client decision and wake its planning key in one transaction. Preserve escaped removal intent for reconciliation; never apply an old outcome to a re-added membership. Loss or surplus of backend copies is not client deletion.

## Invariants and atomicity

1. **One entry, one continuing intent:** acceptance establishes demand atomically; routine confirmation does not change it.
2. **Relationship-scoped changes:** apply withdrawals and restorations only to the original entry, using the exact inclusion binding when membership evidence is involved.
3. **Shared retention:** a placement required by any continuing compatible interest cannot be authorized for removal as though unneeded.
4. **Serialized planning decisions:** each committed plan accounts for interests, placements, and outstanding work within its consistency scope. Two transactions cannot both publish additions based on the same stale deficit.
5. **Removal orders against demand:** removal authorization checks current locally applied demand and records outgoing state plus the exact removal operation atomically under the same consistency protocol as demand changes.
6. **Immutable escaped work:** a possibly issued request/authorization retains its identity and payload. Demand changes trigger reconciliation, not rewriting its history.
7. **One frozen batch per placement:** a placement appears in at most one frozen batch. Its entry is the assignment; alternate authorizations use new placement identities, though parked bytes may be reused. Signing/network I/O occurs after freezing.
8. **Specific outcome application:** record an operation result and its exact affected placements atomically, with chain reference where applicable. Reapplying the observation cannot create another placement or erase unrelated/newer work.
9. **Bounded uncertainty:** keep issued intent immutable. Reconcile exact operations when required, or retain minimal issue evidence and replan as allowed by the Curio backend contract. An unconfirmed attempt by itself cannot establish protection or authorize a removal.
10. **Recoverable follow-on work:** applying a demand change or operation outcome atomically leaves reconciliation discoverable.

Planners query Client's applied demand in their local transaction after locking the planning key; they do not lock Client rows. An authorized removal counts as outgoing until resolved or cancelled. Under the same key lock, recheck demand before marking a removal possibly issued; cancel an unissued removal if the placement is needed again.

## Reuse compatibility

The registry binds each `chain_id` to one immutable FWSS, PDP verifier, and Filecoin Pay v1 address set. Multiple chains may enable client routing; exactly one chain is pinned as the backend at database initialization and may also serve clients. The existing SDK route still validates against the chain's pinned binding. Startup requires exactly one backend pin and matching configured bindings before serving or claiming work. It does not create, overwrite, or repoint the pin.

The pinned backend supplies provider eligibility, funding and commitment destinations. Persist the exact backend binding with issued work; never derive it from a client route.

PieceCID is independent of deployment and profile. Preserve signed dataset metadata and derive a placement profile only from properties with explicitly modeled placement rules. Start with standard only; reject known unsupported requirements. The destination's verified profile must exactly match the required profile. For future `withIPFSIndexing` support, an indexed and a non-indexed dataset have different profiles: neither counts toward the other's protection. The same PieceCID can have demand and placements in both.

Compatible placements and live work can serve entries across chains and across prices, currencies, or `StorageTermId`s. Client memberships, proving, and payment obligations remain separate.

### Source access

A source is a staged or committed copy usable for a particular transfer. Source selection is separate from coverage: a non-indexed source can supply bytes for an indexed placement when the transfer is allowed, but it does not count as indexed protection. Indexing and read access are separate properties.

The destination SP must be authorized to read the selected source, and the destination must preserve the applicable access restrictions. A restricted copy must never supply a public destination, including public staging. Matching PieceCIDs do not grant permission to read or transfer. Check these rules when choosing the source and before issuing the pull; if no permitted source exists, leave the deficit outstanding.

Record staged-source access on the exact source copy; public and restricted copies at one SP must not collapse into one source record. A committed copy inherits access from its exact dataset. Freeze the exact source and destination staging access with the pull intent; matching the final dataset's profile is not a substitute for checking where the bytes will first land.

## Planning consistency protocol

Use one stable `piece_work` row per `(PieceCID, required profile)`. Its primary key is the planning key; its indexed due time is the wake. There is no CID-only coordination row. Client chains share a key only when both the CID and required profile match.

### Single-piece decisions

1. Start a short PostgreSQL transaction at `READ COMMITTED`. Create or find the work row by its composite key so concurrent first admissions for the same key converge.
2. Acquire its row lock before reading mutable decision inputs.
3. After acquiring the lock, query Client's applied demand and read placements and outstanding work for that key. Read usable sources for the CID subject to the transfer's access rules. After waiting, read the predecessor's committed changes rather than a stale pre-lock snapshot.
4. Apply the domain change and publish durable follow-on work atomically. Preserve stable external operation identities and the exact immutable payload of issued work.
5. Commit, releasing the lock. Execute external I/O only from durable intent after that transaction.

Serialize demand and coverage changes under their planning keys and wake those keys in the same commit when follow-on work is needed. A planning pass is SQL-only, without a lease. Leases fence executors that span I/O.

Serialize availability, retention, and access changes on the exact source. If a change can affect other profiles, mark source wake work due on the source's owning record in the same commit. Discover potentially affected keys by CID after commit, lock them before the source record, and consume the marker with their wakes. Keys created after discovery start due and read the committed source state. Recheck the selected source's current state under its lock during acceptance and before first pull issue. A source wake does not itself grant access.

Retain coordination rows while interests, placements, unresolved operations or reconciliation refer to them. Creation and any later cleanup preserve one serialization point under concurrent access.

### Multi-piece batches and lock order

Before freeze, a reservation targets a provider and one profile. It counts only while an eligible destination with that profile exists and the coverage window is live. A batch groups ready placements at one provider for one profile, independently of client request boundaries. Rotate across eligible destinations with that profile at batch boundaries. Flush at the size/gas limit or earliest member deadline; sole-copy exposure gets the shortest wait.

In the bounded freeze transaction, take distinct planning-key locks in order, then lock the exact destination incarnation. Recheck demand, profile and provider match, source retention/readiness, destination eligibility and applicability, Curio's duplicate-subpiece rule, and the absence of a prior frozen entry for each placement. Atomically freeze that destination, nonce claim and exact ordered payload/assignments. A replacement uses a fresh placement identity and may reuse staged bytes. Recheck mutable issue conditions before marking the exact signed request possibly issued. If the destination becomes ineligible before issue, release the reservation and wake the keys; otherwise reconcile possibly-issued work against that exact incarnation.

For paths that combine these locks, use this order:

1. Shared chain reconciliation basis (`FOR SHARE`) on the effect's chain if validating applicability; then Client dataset and admission locks if changing Client records. Lock multiple rows of each kind in ID order.
2. Distinct planning keys sorted by canonical CID bytes then profile, followed by destination incarnations and any selected source rows, each in stable ID order.
3. FWSS nonce claims by `(chain_id, payer, nonce)`, then placement, batch and operation rows by ID. Take Transaction management request locks after the planning-key locks on paths that use both.
4. Separate scheduling rows last, under the [work coordination contract](execution-and-integrations.md#durable-work-coordination).

Acquire all affected planning-key locks before applying a multi-key change. If a path discovers another key after taking later locks, roll back and retry with the full set. Do not acquire Client locks after taking planning-key locks.

Apply batch outcomes under the affected planning-key locks, recording the result and placement changes together. Fetch provider status and required chain observations outside the transaction; recheck applicability in the transaction before committing.

Bound transaction work and lock acquisition. On contention, timeout or deadlock, roll back the attempt and retry the durable work.

### Assessment inputs

The protocol serializes local planning facts. Provider assessments and chain observations supply attributed decision evidence; changes trigger bounded reassessment of affected placements. Planning and batch-freezing budgets follow the workload envelope.

### Required concurrency scenarios

- Two admissions for the same CID and profile converge on one work row; the second planner sees published work even when storage terms differ. Admissions with different profiles reconcile independently.
- Alice's withdrawal and Bob's acceptance for the same key serialize with removal authorization. A possibly issued removal remains outgoing and is reconciled against its exact target.
- Lose a source used by two profiles, then interrupt wake processing. Recovery wakes the affected keys; neither planner can issue a new pull against the source's obsolete state.
- Two batch workers selecting overlapping placements cannot assign the same placement to different frozen batches.
- Applying A-old's removal and A-new's addition, in either order, changes only their specific placements.
- Process loss releases PostgreSQL locks without erasing committed intent. Recovery reacquires the row and re-evaluates; it does not depend on the former instance returning.

## Admission persistence

These records describe the approved [target model](greenfield-domain-and-data-model.md#relational-sketch), not the installed PoC. The PoC's executable schema is [core](../../internal/platform/postgres/schema.sql), [network registry](../../internal/platform/postgres/networks.sql), and [storage](../../internal/platform/postgres/storage.sql), composed by the [installer](../../internal/platform/postgres/db.go). Those files do not establish that the target contracts are implemented.

### Acceptance records

The target `chains` registry implements the immutable bindings and unique backend designation in [reuse compatibility](#reuse-compatibility). Client route enablement is separate from chain registration.

Client owns `client_datasets`, with stable local identity and unique `(chain_id, payer, client_dataset_id)`. Create-and-add reserves it provisionally at acceptance, with the placement profile derived from signed creation metadata. Client binds the verifier dataset ID to the applicable creation result. An append preserves the exact expected route and creation binding; escaped appends are never retargeted.

Client owns `admissions` (dataset reference, operation kind, accepted request, durable transaction reference, applied outcome revision/verdict) and `admission_entries` (dense ordered identities, PieceCID references and original grant attribution). Record these atomically in the [acceptance transaction](storage-workflows.md#acceptance-and-concurrent-replay).

Transaction management owns `fwss_nonce_claims`: each `(chain_id, payer, nonce)` maps to its logical operation, authorization digest and role. Create-and-add claims both the client dataset ID and the add nonce. Client and backend claims share the namespace for the same payer on the same chain. Still verify the pinned FWSS address in calls and signatures. Owners claim through Transaction management in key order in the same commit as their operation.

Owner APIs validate authorization bindings, complete nonce claims and contiguous entry indexes before commit.

Client owns `upload_grants`: upload ID, client chain, provider and requester bindings where applicable, size/CID bounds, and creation/handoff expiry. There is no dataset reference: upload can precede create-and-add. The [preflight contract](execution-and-integrations.md#upload-preflight-and-destination-handoff) owns authenticated binding. A grant locates a source; it is not an admission, nonce claim, or evidence of uploaded bytes.

Retain the complete typed accepted envelope, including the original domain, digests, signed fields and array order, dataset route or creation variant/terms, and exact call. Equivalent encodings and separately valid equivalent signatures compare equal on replay; execution keeps the first accepted authorization and call.

Keep each ordered entry and its upload attribution; an upload ID is routing metadata, not proof of provenance. Storage owns live readiness and retention for each staged source, with an exact staging reference for pulled data. Acceptance publishes and rechecks the selected source's current guarantee under its lock in the same transaction as the entries. Neither a prior HEAD nor a successful write establishes that the current guarantee qualifies. Do not copy readiness or retention onto entries.

Acceptance establishes service intent and demand. An applied definitive chain-derived failure can release demand without cancelling service intent, so reconciliation can restore it if the failure is orphaned. Unknown outcomes, source loss, and cancellation of the HTTP wait do not withdraw accepted demand. Release of a live membership follows [membership-scoped deletion](#client-piece-deletion).

### Execution and inclusion records

| Owner | Durable facts and invariants |
| --- | --- |
| Transaction management | Owns current applicable outcomes, revisions and signed attempts. The original hash remains the SDK's status alias. Publish outcome and application due work together under the [transaction outcome contract](execution-and-integrations.md#transaction-outcome-publication). |
| Chain access | Owns branch generation, which changes on a known fork, not on ordinary head advance. Validate applicability under the shared basis lock for chain-dependent writes. |
| Client service | Owns applied revision and verdict and exact ordered membership assignment. No second branch stamp; current membership resolution requires a matching applicable Transaction management outcome. |
| Client service (planned removal) | Keep the exact entry, inclusion, and external removal target and the evidence authorizing release. |
| Payments (planned rail reconciliation) | Keep a coalesced key for dataset discovery; resolve account and rail identities in their chain-wide Filecoin Pay namespaces. |

The target admission retains the inclusion revision and compact assignment `(verifier_dataset_id, first_piece_id, count)` tied to the applicable transaction result. Entry `i` maps to `first_piece_id + i`; validate exact count, contiguous order and absence of overflow. Membership lookup uses the range only when the applied binding matches the currently applicable result. Stale projections neither authorize witnesses nor block new assignments. Preserve exact historical assignments while durable actions name them, without using them for current lookup.

The **inclusion revision** is the outcome revision that established the successful binding. Transaction management retains it through evidence updates and changes it when the binding is restored after invalidation or replaced. Apply revisions atomically with Client writes; unchanged outcomes revalidated by Transaction management do not require a separate Client branch update.

SDK success and ordered IDs come from transaction inclusion, independently of Client application. Retain receipt evidence and exact bindings needed by unresolved work and supported replay.

Apply the [recovery principles](../engineering/principles.md#failure-must-not-create-an-unrecoverable-state) to durable records and restartable reads.

### Interest application and reconciliation

Client owns ordered entries and decisions that affect their retention. With affected planning keys locked, Client writes its decisions and makes those keys due in the same transaction. There is no copied interest table, write API, inbox, or delivery revision. Mere assignment of a membership does not rewrite demand.

Storage calls Client's local-transaction demand query for the locked key. It reads indexed ordered entries, dataset profiles, and applied outcome/retention decisions without locking Client rows. Distinguish normal protection, retention for proving, and no demand. Where removal depends on release evidence, retain its exact historical binding and validate current applicability and required confidence before authorization or issue.

A worker locks a due `piece_work` row (for example with `FOR UPDATE SKIP LOCKED`), reads current facts for that key, publishes only the remaining deficit, and clears or reschedules the marker in the same transaction. A later wake takes the same lock and advances the due time to now if it was later or unset.

### Initial protection records

Storage management records placement work, transfers, fixed commitment batches and exact backend memberships:

| Storage-management record | Required fields and constraints |
| --- | --- |
| Backend dataset | Immutable local incarnation on the pinned backend chain; exact creation anchor, SP and provider binding, verifier dataset ID, FWSS client ID, payer/payee and verified placement profile. See [operator registration](storage-workflows.md#backend-destination-registration-and-eligibility). |
| Placement | Stable identity scoped to piece, SP, provider binding and target profile, independent of assigned membership. Keep coverage deadline and staged source. A nullable batch ID and ordinal are assigned at most once; multiple placements at one SP are allowed. |
| Transfer | One piece; exact source and destination staging access, request parameters, stable replay identity and due work. Credential renewal does not change the request identity. Success publishes the exact staging reference and guarantee on the staged source. |
| Commitment batch | Exact destination incarnation, nonce claim, frozen ordered payload and signed request, issue marker, status handle, reservation and late-poll deadlines, and applicable effect anchor. Each entry assigns one placement; no repeated PieceCID in a batch or multiple frozen assignments to a placement. |
| Staged source | Provider binding, PieceCID, and access mode/scope; use the exact provider reference where one exists. The source owns its current guarantee. Retain the requested deadline for a still-unresolved refresh; only a validated result extends the guarantee. |
| Backend membership | A correlated batch result stores the validated first piece ID and count. Derive each ID from the frozen ordinal. Publish or clear assignment and confirmation under the affected planning-key locks. Membership depends on the applicable effect and exact parent creation, not eligibility for new batches. Preserve historical bindings while durable actions name them. |
| Backend removal (planned) | Keep the immutable target, exact placement, and applicable membership evidence. Revalidate before issue and apply outcomes to that binding even if demand has since changed. |

Direct transaction effects and replayable pulls and refreshes follow their own recovery rules. For backend appends use the [Curio status contract](execution-and-integrations.md#curio-backend-commitments); a lost handle is not an invitation to replay or start discovery. Lifecycle and funding observations follow their own freshness schedules.

