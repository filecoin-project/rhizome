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
| Placement identity | Storage management | One immutable ordered batch entry; a later addition at the same SP has a different identity |
| Backend membership | Fields of a committed placement, owned by Storage management | SP, chain/contract context, backend dataset ID and piece ID identify the exact relationship targeted by removal |
| Transfer identity | Storage management | Stable replay/status identity and exact request, retained through retry and takeover |
| Commit-batch identity | Storage management | Fixed destination, ordered placement/piece entries, payload and authorization; each placement's outcome maps to its corresponding entry |
| Removal identity | Storage management | Exact targeted membership and immutable issued request, independent of renewed demand |
| Logical transaction request | Transaction management | Stable caller operation key; distinct from transport nonce, signed transaction hash, and replacement attempts |
| Chain view | Shared chain access | Chain identity, immutable block/tipset reference, observation time and confidence |
| Availability / health observation | Assessment/storage interfaces | Source attribution and the evidence used for assessment and action |

Each ordered AddPieces entry retains its admission/interest identity when confirmation assigns a client-facing membership. Repeated PieceCIDs therefore produce separate, independently removable interests, even when they share protection. A fresh request nonce creates new additions. The [admission execution contract](execution-and-integrations.md#request-and-entry-identities) defines keys, shared create/add nonce constraints, replay, and correlation.

Storage management owns the durable original-piece-to-representation/placement mapping. Each initial placement stores the original piece directly. Location and proof APIs should expose typed original-piece, direct-representation, and placement references.

## Demand and protection accounting

For a particular interest, accounting must distinguish:

- **Established protection:** committed placements suitable for the interest, with usability assessed from current evidence.
- **Available sources:** staged or committed copies that can supply bytes for replication or repair, subject to [source access rules](#source-access). Outgoing placements can still be sources.
- **Planned protection:** suitable outstanding work, including transfers and unconfirmed commitments, while it remains within its coverage window. Use it to calculate the remaining deficit, not to report established protection.
- **Outgoing protection:** placements with authorized removals, excluded from established protection.

Count distinct suitable SPs toward each required profile's three-SP target. A placement counts for exactly one profile, but serves any number of entries with that same profile. Two destinations at one SP count once. Use correlated Curio confirmations and their ordered assignments as storage and witness-source evidence under the [backend commitment contract](execution-and-integrations.md#curio-backend-commitments). Independent monitoring verifies those claims and feeds repair. Do not add a per-confirmation receipt-decoding or committed-witness readiness gate; [Proving](proving-and-assessment.md) still verifies the witnesses it uses.

Keep reservation deadlines on outstanding pulls and batches. Derive established and planned coverage under the planning-key lock. Expiry stops a reservation from suppressing an alternative; it does not change what an issued operation did. An alternative needs current demand, a fresh identity, and a bounded retry budget. See the [backend execution policy](execution-and-integrations.md#curio-backend-commitments).

Alice and Bob can share the same three placements if they request the same piece and profile. Alice's withdrawal leaves the protection Bob requires in place.

### Client piece deletion

Client deletion is required for release of a live membership. These are retention rules for the existing deletion design, not a new lifecycle or schema; client removal and backend release are not implemented end to end.

Canonical [`PiecesScheduledForRemoval`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1029-L1040) does not change demand. Maintain the normal three-SP target while the entry can be challenged and while removal is below the confidence gate. There is no separate one-copy retention mode.

Proving supplies the exact [`PiecesRemoved`](https://github.com/FilOzone/pdp/blob/4d6b30f95845ca5ef35f9430a3a3f435af54d291/src/PDPVerifier.sol#L1093-L1110) outcome to Client. Release only that entry’s demand when removal meets the [irreversible-action confidence gate](execution-and-integrations.md#chain-confidence-for-irreversible-actions). Preserve the exact membership and release evidence; revalidate before authorizing or issuing dependent removal. If a reorg invalidates the removal or its confidence, restore full demand and wake the planning key in the same transaction. Preserve escaped removal intent; never apply an old outcome to a re-added membership. Loss or surplus of backend copies is not client deletion.

## Invariants and atomicity

1. **One entry, one continuing intent:** acceptance establishes demand atomically; routine confirmation does not change it.
2. **Relationship-scoped changes:** apply withdrawals and restorations only to the original entry, using the exact inclusion binding when membership evidence is involved.
3. **Shared retention:** a placement required by any continuing compatible interest cannot be authorized for removal as though unneeded.
4. **Serialized planning decisions:** each committed plan accounts for interests, placements, and outstanding work within its consistency scope. Two transactions cannot both publish additions based on the same stale deficit.
5. **Removal orders against demand:** removal authorization checks current locally applied demand and records outgoing state plus the exact removal operation atomically under the same consistency protocol as demand changes.
6. **Immutable escaped work:** a possibly issued request/authorization retains its identity and payload. Demand changes trigger reconciliation, not rewriting its history.
7. **One identity per batch entry:** the frozen entry names the staged source, ordinal and eventual membership. Alternatives get new identities and can reuse staged bytes.
8. **Specific outcome application:** record an operation result and its exact affected placements atomically, with chain reference where applicable. Reapplying the observation cannot create another placement or erase unrelated/newer work.
9. **Bounded uncertainty:** keep issued intent immutable. Reconcile exact operations when required, or retain minimal issue evidence and replan as allowed by the Curio backend contract. An unconfirmed attempt by itself cannot establish protection or authorize a removal.
10. **Recoverable follow-on work:** accepted keys are due on commit and remain available to bounded reconciliation. Independent source or outcome changes do not need per-entry wake messages.

Planners query current Client demand after locking the planning key; they do not lock Client rows. An authorized removal counts as outgoing until resolved or cancelled. Before first issue, recheck current demand and exact applicable release evidence under the same key.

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
3. Read current Client demand, established placements, outstanding reservations and authorized sources for that key. After waiting, read the predecessor's committed changes rather than a stale pre-lock snapshot.
4. Apply the domain change and publish durable follow-on work atomically. Preserve stable external operation identities and the exact immutable payload of issued work.
5. Commit, releasing the lock. Execute external I/O only from durable intent after that transaction.

Serialize planning and batch formation under the planning key. The pass is SQL-only. Leases fence execution across I/O. Revisit accepted keys in due order when they have no work to issue, including keys temporarily without demand after a revert. Admission makes a key immediately due without relying on the sweep.

Serialize availability, retention, and access changes on the exact source. Other profiles observe the change on their scheduled passes. Recheck the selected source's current guarantee and access during acceptance and before first pull or batch issue; a delayed sweep cannot authorize stale or restricted data.

Retain coordination rows while interests, placements, unresolved operations or reconciliation refer to them. Creation and any later cleanup preserve one serialization point under concurrent access.

### Multi-piece batches and lock order

Batch retained staging at one SP for one compatible profile, independently of client request boundaries. Use that SP's additions-eligible dataset for the profile. Cap batch size and wait; prioritize restoring a second copy over a third. Staging needs no separate readiness record.

At freeze, lock the planning keys and exact destination. Recheck current demand, distinct-SP coverage, eligibility, profile, source retention/access and Curio's duplicate-subpiece rule. Freeze the nonce and exact ordered payload together. At first issue, check the exact destination and staged sources again. Do not cancel a whole frozen batch because one piece no longer needs it; a late completion can leave bounded surplus. Do not retarget an issued batch.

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

The chain registry owns the immutable contract bindings and the current branch generation, keyed by `chain_id`. Client rows resolve FWSS from that key. Client route enablement is separate from chain registration; the backend pin references its registered chain.

Client owns `client_datasets`, with stable local identity, immutable payer, payee, FWSS client dataset ID and placement profile, and unique `(chain_id, payer, client_dataset_id)`. Create-and-add reserves it provisionally at acceptance, with the placement profile derived from signed creation metadata. Client binds the verifier dataset ID to the applicable creation result. An append preserves the exact expected route and creation binding; escaped appends are never retargeted.

Client owns `admissions` (dataset reference, operation kind, accepted request, durable transaction reference) and `admission_entries` (ordered identities, PieceCID references and original grant attribution). Record these atomically in the [acceptance transaction](storage-workflows.md#acceptance-and-concurrent-replay).

Transaction management owns the accepted append target and expected entry count. It retains the original creation reference, height and hash; it derives the payer, payee and FWSS client dataset ID from the pinned Client dataset, never from a later creation result or live route.

Transaction management owns `fwss_nonce_claims`. Each `(chain_id, payer, nonce)` is reserved once, and each module operation has at most one claim per role. Create-and-add claims both the client dataset ID and the add nonce. Client and backend claims share the namespace for the same payer on the same chain. Still verify the pinned FWSS address in calls and signatures. Owners insert claims in key order in the same commit as their operation. Any duplicate insert conflicts; recovery reads the accepted admission or frozen batch without claiming again.

Owner APIs validate authorization bindings, complete nonce claims and contiguous entry indexes before commit.

Client owns `upload_grants`: upload ID, client chain, provider and requester bindings where applicable, size/CID bounds, and creation/handoff expiry. There is no dataset reference: upload can precede create-and-add. An entry can only reference a grant for the same requester and chain as its admission. The [preflight contract](execution-and-integrations.md#upload-preflight-and-destination-handoff) owns authenticated binding. A grant locates a source; it is not an admission, nonce claim, or evidence of uploaded bytes.

Retain the accepted authorization binding and exact call, including the original domain, signed fields and array order, dataset route or creation variant/terms. Equivalent encodings and separately valid equivalent signatures compare equal on replay; execution keeps the first accepted authorization and call.

Keep each ordered entry and its upload attribution; an upload ID is routing metadata, not proof of provenance. Storage owns live readiness and retention for each staged source, with an exact staging reference for pulled data. Acceptance publishes and rechecks the selected source's current guarantee under its lock in the same transaction as the entries. Neither a prior HEAD nor a successful write establishes that the current guarantee qualifies. Do not copy readiness or retention onto entries.

Acceptance establishes service intent and demand. An applicable revert or cancellation suppresses only that admission's new protection demand; an orphaned failure restores demand. A never-issued stopped request creates no further work. An unknown outcome, source loss, or cancellation of the HTTP wait does not withdraw demand. Release of a live membership follows [membership-scoped deletion](#client-piece-deletion).

### Execution and inclusion records

| Owner | Durable facts and invariants |
| --- | --- |
| Transaction management | Owns exact signed attempts and the current correlated outcome on the logical request. The original signed hash remains the SDK's status alias. See [outcome publication](execution-and-integrations.md#transaction-outcome-publication). |
| Chain access | Owns branch generation, which changes on a known fork, not on ordinary head advance. Validate applicability under the shared basis lock for chain-dependent writes. |
| Client service | Resolves ordered membership from the current applicable transaction result and exact dataset creation. |
| Client service (planned removal) | Keep the exact entry, inclusion, and external removal target and the evidence authorizing release. |
| Payments (planned rail reconciliation) | Keep a coalesced key for dataset discovery; resolve account and rail identities in their chain-wide Filecoin Pay namespaces. |

An applicable addition names the verifier dataset and first assigned piece ID; the request already records the count. Entry `i` maps to `first_piece_id + i`. Validate the count, contiguous order and absence of overflow before publishing. An inapplicable result cannot authorize witnesses. SDK success and ordered IDs come from chain inclusion, independently of local observation.

Apply the [recovery principles](../engineering/principles.md#failure-must-not-create-an-unrecoverable-state) to durable records and restartable reads.

### Interest application and reconciliation

Client owns ordered entries and independent retention decisions. Admission publishes its planning keys in the same commit. Storage reads demand from entries, profiles and the current applicable transaction outcome without locking Client rows. A SQL-only pass locks a due `piece_work` key, publishes any remaining work, and reschedules it. Removal must retain exact release evidence and revalidate it before issue.

### Initial protection records

Storage records durable effects and the exact facts used to select them:

| Storage-management record | Required fields and constraints |
| --- | --- |
| Backend dataset | Immutable local incarnation on the pinned backend chain; exact creation anchor, registry SP, verifier and FWSS client IDs, payee and verified placement profile. Validate the payer against the backend pin. At most one registration per SP and profile is eligible for additions; retain historical registrations. See [operator registration](storage-workflows.md#backend-destination-registration-and-eligibility). |
| Transfer | One planning key and destination SP, exact source and access, stable replay identity and reservation deadline. Success publishes the staged source. |
| Commitment batch | Reference to the exact registered dataset, which supplies the verifier dataset ID and placement profile; nonce claim, ordered payload, signed request and issue/status handles, with reservation and late-poll deadlines. Each ordered entry names a PieceCID and exact staged source. |
| Staged source | Stable SP, PieceCID, access scope, exact staging reference where available, and current retention. Keep the requested deadline for an unresolved refresh. |
| Backend membership | A correlated batch result stores the first piece ID and count. Derive each exact membership from its frozen entry. Applicability depends on the effect and exact parent creation, not eligibility for new batches. |
| Backend removal (planned) | Keep the immutable target, exact placement, and applicable membership evidence. Revalidate before issue and apply outcomes to that binding even if demand has since changed. |

Direct transaction effects and replayable pulls and refreshes follow their own recovery rules. For backend appends use the [Curio status contract](execution-and-integrations.md#curio-backend-commitments); a lost handle is not an invitation to replay or start discovery. Lifecycle and funding observations follow their own freshness schedules.

