# Admission to initial protection

An admission is one accepted signed AddPieces request, optionally combined with dataset creation. This workflow covers upload, acceptance, client-facing inclusion and initial backend protection. The [storage model](storage-model.md#admission-persistence) defines records and consistency rules; [execution](execution-and-integrations.md) and [funding](funding-and-lifecycle.md) define external contracts and admission policy.

## Observable contract

- The client uses tus directly at an Upload SP. Required parked-source checks, request validation, and preflight precede provisional responsibility.
- The SDK waits on the returned transaction hash and succeeds at successful client-to-MSP AddPieces inclusion.
- Backend work begins after acceptance and parking confirmation; only [positive, correlated Curio status](execution-and-integrations.md#curio-backend-commitments) establishes a backend placement.
- Reuse compatible protection and in-flight work while retaining each ordered entry's membership and interest.
- A timeout or unknown outcome does not withdraw accepted demand; recover required work or replan under its execution contract.

## Running scenario

One signed request adds P after it is parked at Upload SP A. If all three placements are needed, A, B and C are selected: A needs commitment, while B and C need transfers followed by commitment. Reused placements reduce that work.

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
    CS->>SM: Record interests and mark pieces due
    Note over CS,SM: Same transaction as admission and client-facing transaction intent
    Note over SM: Plan the remaining deficit under the piece lock
    par Client-facing commitment
        TM->>TM: Sign, submit, reconcile client-facing transaction
        TM-->>CS: Publish current outcome and wake admission
        C->>Chain: Wait for returned transaction hash
        alt Client-facing inclusion
            Chain-->>C: Successful receipt and assigned IDs
            Note over C: SDK storage success
            Note over CS: Install membership; normal protection is unchanged
        else Definitive admission failure
            CS->>SM: Release affected demand in the outcome transaction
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

Evaluate backend-funding and three-SP shortfalls using only already-available evidence. Unknown backend readiness is admissible after mandatory checks pass. A later shortfall leaves accepted work pending for fulfillment and replanning.

An accepted replay bypasses new-admission gates. A fresh nonce is a new admission even for identical PieceCIDs.

### 3. Accept provisional responsibility

In one short PostgreSQL transaction, Client service:

1. Records the validated request, exact authorization/call, and stable ordered entry identities.
2. Records normal protection demand for each entry through Storage management's API under the ordered piece locks. Marks each affected piece due without planning.
3. Claims the FWSS nonces and enqueues the client-facing transaction with the admission's outcome wake key.

Each module writes its own records through an API using the shared local transaction. Commit before signing, RPC or provider calls.

Commit accepts the obligation. Cancellation or disconnection then stops the HTTP wait while durable transaction and fulfillment work continue.

### 4. Plan backend work

Storage management discovers a due piece on its coordination row. In one [short transaction](storage-model.md#planning-consistency-protocol), take the row lock, read current interests, suitable placements and outstanding work, then publish only the remaining deficit and clear or reschedule the due marker. There is no separate planning job or lease.

In the running scenario, A needs backend commitment while B and C need transfers and later commitments. This work may run concurrently with the client-facing transaction.

### 5. Run transfers and form commitments

Persist each transfer's stable identity, exact request, and destination placement before issue. Authorize staging with the [MSP pull JWT](execution-and-integrations.md#provider-pulls) and recover the same operation after a lost response. The pull transfers one piece, and success supplies its staging reference and retention deadline for commitment and refresh scheduling. A staged source can also supply witnesses without counting as a committed placement.

Batch independently ready placements by destination and urgency. Before freezing a batch, acquire affected piece locks in canonical order, recheck need and readiness, and require the destination dataset's creation to satisfy configured canonical depth. Atomically persist destination, ordered entries, exact payload, stable FWSS client nonce, and placement assignments. Sign and issue after committing. Once authorization may have escaped, its payload and assignments remain immutable.

Before POST, persist the exact signed request and mark it possibly issued. Save the original status hash from Curio's `201 Location`, if received; takeover with a hash polls it. Follow the [backend status and nonconfirmation rules](execution-and-integrations.md#curio-backend-commitments) if the response or handle is lost.

### 6. Apply client-facing outcomes

Client service reads the current applicable outcome and correlates inclusion and membership assignments through the [application protocol](#inclusion-and-reorgs). Apply any change to retention demand or release evidence through Storage's API in the same transaction. Normal confirmation updates Client membership and can wake Proving without changing Storage demand.

The SDK succeeds when the client-facing transaction is included successfully. A definitive failure releases affected protection demand without cancelling service intent; if the failure is orphaned, restore demand where service remains requested. The [inclusion/reorg contract](execution-and-integrations.md#addpieces-inclusion-and-reorgs) defines confirmation and the [response contract](execution-and-integrations.md#transaction-hash-response-contract) defines hash waiting and replay.

### 7. Apply backend outcomes and expose progress

Apply only a correlated positive result to the original batch's exact ordered placements and make follow-on reconciliation due in the same transaction. Positive invalidation removes affected coverage without rewriting the escaped intent. When unconfirmed work exhausts its coverage window, replan under the piece lock with a fresh attempt and backoff, reusing suitable staged data. An unknown result neither releases client demand nor makes a placement safe to remove.

Protection status reads Storage management's views. Clients retrieve directly from SPs; [maintenance and retrieval design](README.md#4-complete-storage-maintenance-and-retrieval) covers location selection.

## Local transactions and module APIs

`LocalTx` methods use the caller's PostgreSQL connection and `READ COMMITTED` transaction. The caller commits; signing, RPC and HTTP run outside the transaction. Workers claim durable formats they support.

Allocate admission and transaction-request IDs before acceptance writes. This allows the admission's required transaction reference to be inserted before enqueue; verify the returned request ID before committing.

| API | Contract |
| --- | --- |
| `Transactions.ClaimFWSS(tx, owner, claims)` | Insert sorted [FWSS nonce claims](storage-model.md#acceptance-records) for the operation. Return the existing owner on collision; the caller compares the complete authorization. |
| `Transactions.Enqueue(tx, requestID, callerKey, exactCall, wakeKey)` | Persist or recover the request by caller module/operation. Verify request ID, sender, chain, target, value, calldata and caller wake key; return the retained request ID. |
| `Transactions.ReadOutcome(tx, requestID)` | Acquire shared reconciliation-basis and request locks in that order. Read the current outcome and validate its saved branch token; return the outcome or `revalidation_required`. |
| `Storage.LockPieces(tx, keys)` | Take distinct piece locks in canonical order, ensuring coordination rows exist. Call before taking nonce or transaction request locks on paths that use both. |
| `Storage.ApplyInterests(tx, changes)` | With the affected piece locks already held, apply validated entry-scoped retention changes and make changed pieces due. Acceptance also publishes source evidence to Storage in the same transaction, separate from interests. No inbox or inline planning. |
| `Payments.RequestReconcile(tx, datasetKey)` (planned) | Make the coalesced dataset key due for Payments to discover and refresh its account/rail observations. |
| `Client.ReadProgress(deployment, originalHash or admissionID)` | Recover the operation's current chain facts and ordered results through owner APIs. Return only admissions that belong to the selected deployment. |

Follow the [shared lock order](storage-model.md#multi-piece-batches-and-lock-order). Acceptance records the admission and entries, then takes piece locks before claiming FWSS nonces and enqueuing the request. Chain-derived application takes the shared branch lock and the Client admission lock first, determines the potentially affected piece keys from the locked admission and its entries, and takes their sorted locks before reading the locked request. Take separate scheduling locks last. Evaluate Client and Storage changes only from validated current facts.

### Acceptance and concurrent replay

1. Authenticate and correlate the request, then look up its logical key through FWSS nonce claims. Recover an equivalent accepted request before admission checks; compare the complete envelope, including any creation claim.
2. For a new request, run mandatory contract preflight, bind each signed PieceCID to the provider selected in its upload record, and apply the parked-source and other admission gates. Before returning a gate failure, recheck whether a concurrent attempt accepted the request.
3. In one transaction, insert the admission and ordered entries, publish the checked source's guarantee through Storage, apply initial interests and mark their pieces due, claim add/create keys, and enqueue the exact call with the admission's work key. Register that key before commit. Retain each entry's upload attribution.
4. On uniqueness conflict, roll back the complete transaction. Load the winning operation in a fresh transaction and compare its bound request. Recover an equivalent operation or return a conflict for different semantics/ownership.
5. After commit, wait for persisted signed bytes/hash and submission work, then return `201` with the original hash in `Location`. Workers discover accepted work independently of the HTTP connection.

Before commit, verify ordered indexes `0..N-1`, one interest with normal protection demand per signed occurrence, the source binding and valid parked-source evidence for each entry, nonce roles/digests, and the returned transaction ID.

### Interest application and placement planning

Apply initial demand and later changes through the [same piece-locked protocol](storage-model.md#interest-application-and-reconciliation). When demand changes, the Client decision, Storage interest, and piece due marker commit together. Membership-only changes do not rewrite the interest.

Freeze batches under the [ordered locks](storage-model.md#multi-piece-batches-and-lock-order). Recheck need, creation depth and accepting state, and placement assignment. Persist the immutable payload, nonce claims and ordered entries atomically. Sign after commit and persist the exact authorized provider request and possibly-issued marker before POST. Never replay a possibly issued POST. An alternative uses new placement identities and may reuse staged data.

Provision backend datasets separately from AddPieces. Under the destination lock, taking any affected piece locks first, persist standalone creation intent and its nonce claim before signing. Keep the dataset non-accepting until Curio confirms creation and the transaction identified by its known hash reaches configured canonical depth. Transfers may stage data independently. Combined creation and initial addition remain supported for client-facing requests, not backend batches.

### Inclusion and reorgs

| Transition | Atomic local changes and recovery |
| --- | --- |
| Publish transaction observation | Capture operation revision, ownership and branch token before external reads. Lock and recheck at publication. [Publish the current outcome and wake the admission](execution-and-integrations.md#transaction-outcome-publication); carry the established inclusion revision until its binding changes. |
| Apply a new or replacement inclusion | Validate the current outcome under the ordered locks. Insert its compact assignment and switch the admission's current inclusion pointer in the same transaction as any interest changes, the applied revision, and consumption of the wake. Keep the superseded assignment for any actions that name it. The same commit is the boundary for dependent Proving wakes and planned Payments discovery. |
| Apply non-inclusion or updated evidence | Clear the pointer for an applicable non-inclusion outcome; leave it unchanged for an evidence update to the same binding. Record any interest changes and the applied revision atomically. A definitive failure releases affected interests without ending service intent; if the failure is orphaned, restore demand where service remains requested. Reconcile under the retained client nonce. |
| Await revalidation | For `revalidation_required`, apply no revision. The current branch guard prevents membership lookup from using stale bindings even before the local pointer changes. Transaction management wakes the admission when an outcome is applicable again. |

The [inclusion revision](storage-model.md#execution-and-inclusion-records) identifies the successful inclusion being applied. It remains stable through evidence updates and changes after invalidation/restoration. Reconciliation continues after SDK success.

Verify a fork that swaps two admissions' assigned IDs in the same dataset. Apply their replacement outcomes in either order. The first replacement must install even while the other admission still points at its old assignment; lookup must never return that inapplicable assignment. After both outcomes are applied, each ID resolves only to the correct entry on the new branch.

For admission outcomes, explicitly withdrawn entries remain released. Otherwise, terminal failure releases demand; a successful inclusion or an applicable non-inclusion outcome without definitive failure requires normal protection unless the exact membership follows the [client piece deletion rules](storage-model.md#client-piece-deletion). Do not carry a deletion decision over to a new inclusion. Client service owns membership lookup and uses exact inclusion bindings when applying deletion or correcting a reorg.

In the planned removal workflow, resolve removals to entry/placement, inclusion and exact external target at the authorization/observation view. Persist this binding before handoff, revalidate applicability and confidence before issue/retry, and apply later results to the recorded relationship. Reconcile escaped effects against their actual chain context.

If creation was never confirmed at the configured depth, no batch can have been frozen against it. If that evidence is later invalidated, close the destination to new work and reconcile known batches under the backend status contract.

### Durable discovery

Transaction management scans unresolved requests and outcomes with stale branch tokens, including resolved success, revert, and conflict. Client service scans its indexed admission wakes in bounded batches **without locking them for discovery**. Application is SQL-only: no lease, heartbeat, or separate claim transaction.

1. In a short transaction, take the branch, admission, piece, and request locks in the order above. Read the current applicable outcome, then apply any Client and Storage changes.
2. Lock the wake row last in the same transaction and recheck that it is due. If it is no longer due, roll back the candidate's changes. Clear it when application completes; a failed application rolls back without consuming it. When applicability is unknown, consume the current wake without applying a revision and rely on Transaction management's revalidation wake.
3. A publisher must lock and update the transaction request before updating the wake. If publication wins, the consumer reads the newer outcome; if application wins, the publisher leaves a fresh wake after it commits. Other admission wake producers must serialize with the facts the consumer reads under those same locks. A crash before commit leaves the wake and the application unchanged.

Lifecycle and funding checks follow their own freshness schedules. Accepted work recovers independently of HTTP waiters.

The SDK follows [transaction inclusion](execution-and-integrations.md#sdk-transaction-waiting) independently of local outcome application.


## Interruption and race obligations

| Event | Required result |
| --- | --- |
| Known backend-funding or three-SP shortfall before acceptance | Retryable failure; no accepted demand or client transaction |
| Backend readiness unknown, after required validation and parking | Do not probe solely for readiness or reject solely for missing information |
| Required contract preflight or parked-source evidence cannot be established | Do not accept or issue the client transaction |
| Admission commits, then the process dies or the response is lost | Recover admission, transaction request, and applied interests; placement planning is already due |
| A new admission races removal of a shared piece | Its applied interest and removal authorization order through the same piece lock; recheck demand before first issue |
| A reorg restores demand or revises an exact deletion | Correct the Client decision and Storage demand together; a superseded binding cannot release an interest for the new one |
| Outcome publication races application, or either process dies | Publication commits with the caller wake; application and wake consumption commit together. A newer outcome is either read in that pass or leaves a fresh wake |
| Transfer response is lost, or owner dies after issuing work | Reconcile the stable operation; retain unknown outcome and fence stale local writes |
| A parking refresh response is lost or the owner dies | Recover against the same source key and requested deadline; do not assume the refresh took effect |
| Batch formation is interrupted | Batch and placement assignments exist together or neither does |
| Backend dataset creation is unconfirmed or below configured canonical depth | Do not freeze or issue AddPieces against that dataset; staging may proceed independently |
| Backend POST or handle is lost, or owner stops before saving `Location` | Keep minimal issue evidence; do not replay the POST or search events/nonces. Replan within the retry budget when the old work ceases to cover the deficit |
| Takeover has a saved handle; GET is pending, malformed, mismatched, or unavailable | Poll under the backend status contract; no new membership without positive, correlated terminal success |
| A known backend confirmation is positively invalidated | Stop counting it and reconcile demand; preserve its historical binding where referenced |
| Client confirmation precedes replication, or later definitively fails | Report actual progress separately; on failure withdraw only that interest and reconcile shared/issued work |
| Eligibility falls after acceptance | Preserve demand and replan; do not discard the obligation |
| One of repeated `[P, P]` entries or Alice's shared interest is removed | Withdraw only its entry/interest; retain protection needed by the other demand |
| A-old removal completes after A-new at the same SP | Apply only to A-old and reassess protection |

