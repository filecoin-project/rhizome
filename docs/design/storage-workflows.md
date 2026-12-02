# Admission to initial protection

An admission is one accepted signed AddPieces request, optionally combined with dataset creation. This target workflow covers upload, acceptance, client-facing inclusion and initial backend protection. It is not a claim about the installed PoC. The [storage model](storage-model.md#admission-persistence) defines target records and consistency rules; [execution](execution-and-integrations.md) and [funding](funding-and-lifecycle.md) define external contracts and admission policy.

## Observable contract

- The client uses tus directly at an Upload SP. Required parked-source checks, request validation, and preflight precede provisional responsibility.
- The SDK waits on the returned transaction hash and succeeds at successful client-to-MSP AddPieces inclusion.
- Backend work begins after acceptance and parking confirmation; only [positive, correlated Curio status](execution-and-integrations.md#curio-backend-commitments) establishes a backend placement.
- Reuse compatible protection and in-flight work while retaining each ordered entry's independent membership and demand.
- A timeout or unknown outcome does not withdraw accepted demand; recover required work or replan under its execution contract.

## Running scenario

One signed request adds P after it is parked at Upload SP A. In this example A, B and C have eligible backend datasets matching the required profile. If all three placements are needed, A can commit its staged copy while B and C need transfers first. Without a matching destination at A, its staged copy can still supply transfers.

```mermaid
sequenceDiagram
    participant C as Client / Synapse
    participant A as Upload SP A
    participant CS as Client service
    participant TM as Transaction management
    participant SM as Storage management
    participant SP as Backend SPs A, B, C
    participant Chain as Chain RPC
    C->>CS: Request upload preflight
    CS-->>C: MSP upload ID, tus creation URL, JWT grant
    C->>A: Create tus resource and PATCH bytes
    C->>A: Read parked result
    C->>CS: Signed client-facing AddPieces with upload ID
    CS->>A: Check retrieval HEAD, retention, and witness readiness
    Note over CS: Validate request, funding context, admission eligibility
    Note over CS: Persist Client entries under sorted planning-key locks
    CS->>SM: Publish and recheck source guarantees; wake planning keys
    Note over CS,SM: Same transaction as admission and client-facing transaction intent
    Note over SM: Query demand and plan the deficit for the locked CID and profile
    par Client-facing commitment
        TM->>TM: Sign, submit, reconcile client-facing transaction
        TM-->>CS: Publish current outcome and wake admission
        C->>Chain: Wait for returned transaction hash
        alt Client-facing inclusion
            Chain-->>C: Successful receipt and assigned IDs
            Note over C: SDK storage success
            Note over CS: Install membership; normal protection is unchanged
        else Definitive admission failure
            Note over CS: Apply failure and wake affected planning keys
        else Outcome still unknown
            Note over CS,TM: Retain operation and reconcile without withdrawing interest
        end
    and Backend protection
        SM->>SP: Authorize eager pulls with MSP JWTs
        Note over SP: Piece bytes move directly SP to SP
        SM->>SP: POST ready AddPieces batches to eligible datasets
        SP-->>SM: 201 with status Location
        SM->>SP: GET saved status handle
        SP-->>SM: 200 with correlated terminal success, or no confirmation
        Note over SM: Apply exact assignments or replan within the retry budget
    end
```

Client-facing and backend operations proceed and reconcile independently.

## Step contracts

### 1. Upload routing and parking

The [upload-preflight response](execution-and-integrations.md#upload-preflight-and-destination-handoff) supplies the MSP upload ID and the selected Upload SP's tus Creation URL and grant. The SDK creates the resource there, uploads or resumes it, reads the parked result, and submits AddPieces to MSP with an upload ID for every ordered entry.

The upload ID identifies the selected provider, not proof of the upload result. Before acceptance, establish [parked-source evidence for the signed PieceCID](execution-and-integrations.md#parked-source-evidence) at that provider independently of the tus result.

### 2. Preflight and admission decision

Identify the request and ordered entries under the [execution contract](execution-and-integrations.md#request-and-entry-identities). Validate authority and correlation, then recover an accepted identical request before new-admission checks. For a new request, confirm parking and perform required client preflight; [funding policy](funding-and-lifecycle.md#agreed-admission-policies) defines contract-only client eligibility and known backend/provider shortfalls.

Evaluate backend funding and three-SP shortfalls using only already-available evidence. Known insufficient funding or fewer than three eligible SPs with destinations compatible with the dataset's [placement profile](storage-model.md#reuse-compatibility) rejects retryably. Count distinct SPs, not destinations. Unknown readiness alone does not reject or trigger probes. A later shortfall leaves accepted work pending for fulfillment and replanning.

An accepted replay bypasses new-admission gates. A fresh nonce is a new admission even for identical PieceCIDs.

### 3. Accept provisional responsibility

In one short PostgreSQL transaction, Client service:

1. Reserves the stable local dataset identity for create-and-add, or validates the existing [Rhizome-created dataset binding](execution-and-integrations.md#deployment-scoped-client-api) for an append. Records the validated request, exact authorization/call, and stable ordered entries that establish initial demand.
2. Locks the affected planning keys and exact sources, publishes and rechecks current source guarantees through Storage, and marks the keys due without planning.
3. Claims the FWSS nonces and enqueues the client-facing transaction with its caller application wake key.

Each module writes its own records through an API using the shared local transaction. Commit before signing, RPC or provider calls.

Commit accepts the obligation. Cancellation or disconnection then stops the HTTP wait while durable transaction and fulfillment work continue.

### 4. Plan backend work

Storage discovers a due `(PieceCID, required profile)` row. In one [short transaction](storage-model.md#planning-consistency-protocol), lock the row, query Client's applied demand and read placements and work for that key. Spread new work across eligible SPs and publish only the remaining deficit. Clear or reschedule the wake in the same transaction. There is no separate planning job or lease.

In the running scenario, A needs backend commitment while B and C need transfers and later commitments. This work may run concurrently with the client-facing transaction.

### 5. Run transfers and form commitments

Persist each transfer's stable identity, exact request, and destination placement before issue. Authorize staging with the [MSP pull JWT](execution-and-integrations.md#provider-pulls) and recover the same operation after a lost response. The pull transfers one piece, and success supplies its staging reference and retention deadline for commitment and refresh scheduling. A staged source can also supply witnesses without counting as a committed placement.

Batch ready placements at one provider by compatible destination and urgency, following the [target, freeze and issue rules](storage-model.md#multi-piece-batches-and-lock-order). A batch is independent of client request boundaries.

Before POST, persist the exact signed request and mark it possibly issued. Save the original status hash from Curio's `201 Location`, if received; takeover with a hash polls it. Follow the [backend status and nonconfirmation rules](execution-and-integrations.md#curio-backend-commitments) if the response or handle is lost; never replay a possibly-issued POST.

### 6. Apply client-facing outcomes

Client applies the current applicable outcome and correlates membership assignments through the [application protocol](#inclusion-and-reorgs). Record changes to demand or release evidence and wake the affected planning keys under their locks in the same transaction. Normal confirmation updates membership and can wake [Proving](proving-and-assessment.md) without changing demand.

The SDK succeeds when the client-facing transaction is included successfully. A definitive failure releases affected protection demand without cancelling service intent; if the failure is orphaned, restore demand where service remains requested. The [inclusion/reorg contract](execution-and-integrations.md#addpieces-inclusion-and-reorgs) defines confirmation and the [response contract](execution-and-integrations.md#transaction-hash-response-contract) defines hash waiting and replay.

### 7. Apply backend outcomes and expose progress

Apply a correlated result to the original batch's exact ordered placements and wake the affected planning keys in the same transaction. Positive invalidation removes coverage without rewriting escaped intent. When unconfirmed work releases its reservation, wake its keys and replan under their locks with fresh identities and backoff under the [backend status contract](execution-and-integrations.md#curio-backend-commitments). Anchor late polling to effective release, not takeover. An unknown result neither releases client demand nor makes a placement safe to remove.

Protection status reads Storage management's views. Clients retrieve directly from SPs; [maintenance and retrieval design](README.md#4-complete-storage-maintenance-and-retrieval) covers location selection.

## Local transactions and module APIs

`LocalTx` methods use the caller's PostgreSQL connection and `READ COMMITTED` transaction. The caller commits; signing, RPC and HTTP run outside the transaction. Workers claim durable formats they support.

Allocate admission and transaction-request IDs before acceptance writes. This allows the admission's required transaction reference to be inserted before enqueue; verify the returned request ID before committing.

| API | Contract |
| --- | --- |
| `Transactions.ClaimFWSS(tx, owner, claims)` | Insert sorted [FWSS nonce claims](storage-model.md#acceptance-records) for the operation. Return the existing owner on collision; the caller compares the complete authorization. |
| `Transactions.Enqueue(tx, requestID, callerKey, exactCall, wakeKey)` | Persist or recover the request by caller module/operation. Verify request ID, sender, chain, target, value, calldata and caller wake key; return the retained request ID. |
| `Transactions.ReadOutcome(tx, requestID)` | Read the current outcome under the shared reconciliation-basis and request locks as specified by [Transaction management](execution-and-integrations.md#transaction-outcome-publication); return the applicable result or `revalidation_required`. |
| `Storage.LockPlanningKeys(tx, keys)` | Ensure `(PieceCID, required profile)` work rows exist and lock them in canonical order. Take these locks before nonce or transaction request locks. |
| `Client.ReadAppliedDemand(tx, key)` | Query ordered entries with the key's CID and profile and their applied outcome/retention decisions without locking Client rows. |
| `Storage.MarkPlanningDue(tx, keys)` | Advance the due times of locked keys in the same local transaction. No inline planning or copied demand. |
| `Payments.RequestReconcile(tx, datasetKey)` (planned) | Make the coalesced dataset key due for Payments to discover and refresh its account/rail observations. |
| `Client.ReadProgress(chainID, originalHash or admissionID)` | Recover current chain facts and ordered results through owner APIs. Return only admissions belonging to the chain selected by the validated SDK route. |

Follow the [shared lock order](storage-model.md#multi-piece-batches-and-lock-order). Take any required chain and Client locks before the affected planning-key locks. Acceptance then rechecks selected sources before claiming FWSS nonces and enqueuing the request. Chain-derived application determines the affected keys under Client locks and takes their locks before locking the request. Take separate scheduling locks last.

### Acceptance and concurrent replay

1. Authenticate and correlate the request, then look up its logical key through FWSS nonce claims. Recover an equivalent accepted request before admission checks; compare the complete envelope, including any creation claim.
2. For a new request, run mandatory contract preflight, validate the dataset binding and supported profile, and bind each signed PieceCID to the provider selected in its upload record. Apply the parked-source and other admission gates. Before returning a gate failure, recheck whether a concurrent attempt accepted the request.
3. In one transaction, reserve the provisional dataset if creating, insert the admission and ordered entries, publish and verify the selected sources' current guarantees, and wake the affected planning keys. Take nonce claims and enqueue the exact call with the caller application key before commit. Retain each entry's upload attribution. Do not add a backend hold state.
4. On uniqueness conflict, roll back the complete transaction. Load the winning operation in a fresh transaction and compare its bound request. Recover an equivalent operation or return a conflict for different semantics/ownership.
5. After commit, wait for persisted signed bytes/hash and submission work, then return `201` with the original hash in `Location`. Workers discover accepted work independently of the HTTP connection.

Before commit, verify ordered indexes `0..N-1` (nonempty, one entry per signed occurrence), the source binding and qualifying current guarantee for each entry, nonce roles/digests, and the returned transaction ID. An earlier HEAD or an evidence merge that discarded a stale observation does not establish current source readiness.

### Interest application and placement planning

Apply initial demand and later changes through the [same planning-key protocol](storage-model.md#interest-application-and-reconciliation). Commit Client decisions and planning wakes together. Membership-only changes do not rewrite demand.

Use the [batch rules](storage-model.md#multi-piece-batches-and-lock-order) to select a target, freeze and recheck it before issue.

### Backend destination registration and eligibility

Operators pre-provision usable datasets at more distinct SPs than the three-copy target requires. Rhizome does not automate dataset creation or maintain slots or hot, spare, or drain roles. Client-facing create-and-add remains supported; backend batches only append to registered destinations. Coordinate provisioning nonces with live workers if the same payer is used on the pinned backend chain.

Before registration, verify on the pinned chain the exact canonical creation at configured depth: the creation anchor, verifier dataset ID, FWSS client ID, payer/payee, configured SP and its provider binding, and the placement profile from the dataset metadata. Recheck the chain view's applicability when publishing. Persist those facts as one immutable local incarnation; registering the same verified creation is idempotent. A different creation reusing an on-chain ID is not the same incarnation.

Assign new work only to applicable, eligible destinations matching the provider and required profile. Configured eligibility alone is not evidence of healthy, funded capacity; follow [funding policy](funding-and-lifecycle.md) for admission and fulfillment constraints. Rotate normal and repair batches across compatible eligible destinations. If none remain, leave the deficit due and visible. Staging can proceed independently, but it does not count as established protection.

Ineligibility stops new assignments and releases frozen but unissued reservations under the affected planning-key locks. Continue reconciling possibly-issued batches against their exact incarnation. Ineligibility alone does not invalidate existing memberships. On positive evidence invalidating the creation or existing copies, invalidate the affected protection and wake repair; transient status failures alone are not loss evidence.

### Inclusion and reorgs

| Transition | Atomic local changes and recovery |
| --- | --- |
| Publish transaction observation | Transaction management [publishes the applicable outcome and makes application due](execution-and-integrations.md#transaction-outcome-publication), preserving the inclusion revision until the binding changes. |
| Apply a new or replacement inclusion | Validate the current outcome under the ordered locks. Bind the provisional dataset for create-and-add and apply its compact assignment, or apply the append assignment for its exact creation binding and route. Commit the applied revision, any demand changes and planning wakes, and consumption of application work together. Keep superseded bindings named by durable actions. The same commit is the boundary for dependent Proving wakes and planned Payments discovery. |
| Apply non-inclusion or updated evidence | Clear the current assignment for applicable non-inclusion; retain it for an evidence update to the same binding. Record the applied verdict and revision and any planning wakes atomically. A definitive failure releases affected demand without ending service intent; restore demand if the failure is orphaned. Reconcile under the retained client nonce, never retargeting an escaped append. |
| Await revalidation | For `revalidation_required`, apply no revision. Membership lookup cannot use an assignment unless it matches the currently applicable result. Transaction management wakes application on restored applicability; no Client branch restamp is needed for an unchanged binding. |

The [inclusion revision](storage-model.md#execution-and-inclusion-records) identifies the successful inclusion being applied. It remains stable through evidence updates and changes after invalidation/restoration. Reconciliation continues after SDK success.

Verify a fork that swaps two admissions' assigned IDs in the same dataset. Apply their replacement outcomes in either order. The first replacement must install even while the other admission still points at its old assignment; lookup must never return that inapplicable assignment. After both outcomes are applied, each ID resolves only to the correct entry on the new branch.

For admission outcomes, terminal failure releases that admission's demand. A successful inclusion or applicable non-inclusion without definitive failure requires normal protection unless an exact membership follows the [client piece deletion rules](storage-model.md#client-piece-deletion). Do not carry a deletion decision over to a new inclusion. Client owns membership lookup and uses exact bindings when applying deletion or correcting a reorg.

In the planned removal workflow, resolve removals to entry/placement, inclusion and exact external target at the authorization/observation view. Persist this binding before handoff, revalidate applicability and confidence before issue/retry, and apply later results to the recorded relationship. Reconcile escaped effects against their actual chain context.

### Durable discovery

Discover Client application work from Transaction management's indexed due work in bounded batches without locking the requests for discovery. Application is SQL-only: no lease, heartbeat, or separate claim transaction.

In one short transaction take branch, Client domain, planning-key and request locks in the order above. Read the current due and applicable outcome under the request lock, then apply Client changes and any planning wakes and consume application work atomically. On `revalidation_required`, apply no revision; Transaction management makes application due on restored applicability. If publication wins, application reads the newer outcome; otherwise publication leaves fresh due work. Rollback or process loss before commit leaves both the application and its due work unchanged. See [outcome publication and recovery](execution-and-integrations.md#transaction-outcome-publication).

Lifecycle and funding checks follow their own freshness schedules. Accepted work recovers independently of HTTP waiters.

The SDK follows [transaction inclusion](execution-and-integrations.md#sdk-transaction-waiting) independently of local outcome application.


## Interruption and race obligations

| Event | Required result |
| --- | --- |
| Known backend-funding or three-compatible-SP shortfall before new acceptance | Retryable failure; no accepted demand or client transaction |
| Backend readiness unknown, after required validation and parking | Do not probe solely for readiness or reject solely for missing information |
| Required contract preflight or parked-source evidence cannot be established | Do not accept or issue the client transaction |
| Admission commits, then the process dies or the response is lost | Recover dataset, admission, entries and transaction request; placement planning is already due |
| A new admission races removal of a shared placement | Serialize acceptance and removal under the same CID/profile key; recheck Client demand before first issue |
| A reorg restores demand or revises an exact deletion | Correct the Client decision and wake its planning keys together; a superseded binding cannot release demand for the new one |
| Outcome publication races application, or either process dies | Outcome and application due work commit together; domain changes and consumption commit together. A newer outcome is either read in that pass or makes application due again |
| Transfer response is lost, or owner dies after issuing work | Reconcile the stable operation; retain unknown outcome and fence stale local writes |
| A parking refresh response is lost or the owner dies | Recover against the same source key and requested deadline; do not assume the refresh took effect |
| Batch formation is interrupted | Batch and placement assignments exist together or neither does |
| Backend destination was not registered with applicable creation evidence at canonical depth | Do not freeze or issue against it; staging may proceed independently |
| Backend POST or handle is lost, or owner stops before saving `Location` | Keep minimal issue evidence; do not replay the POST or search events/nonces. Replan within the retry budget when the old work ceases to cover the deficit |
| Takeover has a saved handle; GET is pending, malformed, mismatched, or unavailable | Poll under the backend status contract; no new membership without positive, correlated terminal success |
| A known backend confirmation is positively invalidated | Stop counting it and reconcile demand; preserve its historical binding where referenced |
| Client confirmation precedes replication, or a later outcome is definitively failed | Report progress separately; on applied definitive failure release only affected demand and reconcile shared/issued work |
| Destination becomes ineligible | Preserve demand and applicable old memberships; release unissued frozen reservations, reconcile issued batches against their exact incarnation and replan |
| One of repeated `[P, P]` entries or a shared membership is deleted | Release only that entry after applicable removal reaches required confidence; retain protection needed by other entries |
| A-old removal completes after A-new at the same SP | Apply only to A-old and reassess protection |

