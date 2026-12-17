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
        TM-->>CS: Publish current outcome
        C->>Chain: Wait for returned transaction hash
        alt Client-facing inclusion
            Chain-->>C: Successful receipt and assigned IDs
            Note over C: SDK storage success
            Note over CS: Read exact membership; normal protection is unchanged
        else Applicable failure
            Note over SM: Future plans skip only this admission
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

On a due `(PieceCID, required profile)` key, lock the key and read [current demand, coverage, and sources](storage-model.md#planning-consistency-protocol). Plan only the remaining deficit at eligible SPs and reschedule the key in the same SQL transaction.

In the running scenario, A needs backend commitment while B and C need transfers and later commitments. This work may run concurrently with the client-facing transaction.

### 5. Run transfers and form commitments

Persist each pull's stable identity, exact source and destination, and reservation deadline before issue. Recover the same [pull](execution-and-integrations.md#provider-pulls) after a lost response. Its result names a staged source and retention deadline, not a placement.

Build a batch from retained staging at one SP with current compatible demand. Follow the [batch rules](storage-model.md#multi-piece-batches-and-lock-order); no ready-placement record is required.

After signing, save the exact request and mark it possibly issued in the same commit, then POST once. Save the original status hash from Curio’s `201 Location`; takeover with a hash polls it. Follow the [backend status and recovery contract](execution-and-integrations.md#curio-backend-commitments) if the response or handle is lost.

### 6. Read client-facing outcomes

The SDK succeeds at canonical client inclusion, independently of local tracking. Rhizome reads ordered membership and demand directly from [Transaction management's applicable outcome](#inclusion-and-reorgs).

### 7. Apply backend outcomes and expose progress

Record a correlated result on its original batch. Positive invalidation removes coverage without rewriting escaped intent. Replan when unconfirmed work releases its reservation and anchor late polling to effective release, not takeover. An unknown result neither releases client demand nor authorizes removal. See the [backend status contract](execution-and-integrations.md#curio-backend-commitments).

Protection status reads Storage management's views. Clients retrieve directly from SPs; [maintenance and retrieval design](README.md#4-complete-storage-maintenance-and-retrieval) covers location selection.

## Local transactions and module APIs

`LocalTx` methods use the caller's PostgreSQL connection and `READ COMMITTED` transaction. The caller commits; signing, RPC and HTTP run outside the transaction.

An admission and its transaction request share one ID. The admission gets it at insert; enqueue the exact call under the same ID before committing.

| API | Contract |
| --- | --- |
| `Transactions.ClaimFWSS(tx, owner, claims)` | Insert sorted one-shot [FWSS nonce claims](storage-model.md#acceptance-records). Any duplicate conflicts. Roll back; Client may resolve a committed admission in a fresh snapshot. |
| `Transactions.EnqueueClient(tx, admissionID, datasetKey, exactCall, …)` | Insert the exact call once, in the same commit as the admission. The Client replay path recovers the existing admission and hash rather than enqueuing again. |
| `Transactions.GetRequest(requestID)` | Read the exact call, original hash and applicable outcome. An outcome awaiting revalidation cannot authorize a membership. |
| `Storage.ScheduleProtection(tx, keys)` | Create or wake `(PieceCID, required profile)` work rows in canonical order, holding their locks until commit. No inline planning or copied demand. |
| `Client.ReadDemand(tx, key)` | Query ordered entries with the key's CID and profile and their current protection demand without locking Client rows. |
| `Payments.RequestReconcile(tx, datasetKey)` (planned) | Make the coalesced dataset key due for Payments to discover and refresh its account/rail observations. |
| `Client.ReadProgress(chainID, originalHash or admissionID)` | Recover current chain facts and ordered results through owner APIs. Return only admissions belonging to the chain selected by the validated SDK route. |

Follow the [shared lock order](storage-model.md#multi-piece-batches-and-lock-order). Acceptance takes any required chain and Client locks before planning keys, then checks source guarantees, claims nonces, and enqueues the request. Take separate scheduling locks last.

### Acceptance and concurrent replay

1. Look up the nonce claim to recover the route and client dataset ID needed to verify the signature. Authenticate before disclosing a collision or returning a saved hash. Recover an equivalent accepted request before admission checks using the [replay contract](execution-and-integrations.md#replay-behavior).
2. For a new request, run mandatory contract preflight, validate the dataset binding and supported profile, and bind each signed PieceCID to the provider selected in its upload record. A fresh append requires [published creation evidence](execution-and-integrations.md#deployment-scoped-client-api). Apply the parked-source and other admission gates. Before returning a gate failure, recheck whether a concurrent attempt accepted the request.
3. In one transaction, reserve the provisional dataset if creating, insert the admission and ordered entries, verify current source guarantees, and make the planning keys due. Claim nonces and enqueue the exact call with the dataset wake key. Retain each entry's upload attribution.
4. On uniqueness conflict, roll back the complete transaction. In a fresh snapshot, recover the winning operation only if its [bound request and ordered entries match](execution-and-integrations.md#logical-request-key).
5. After commit, wait for persisted signed bytes/hash and submission work, then return `201` with the original hash in `Location`. Workers discover accepted work independently of the HTTP connection.

Before commit, verify ordered indexes `0..N-1` (nonempty, one entry per signed occurrence), the source binding and qualifying current guarantee for each entry, nonce claims for the required roles, and the returned transaction ID. An earlier HEAD or an evidence merge that discarded a stale observation does not establish current source readiness.

### Interest application and placement planning

Acceptance makes the planning key due. Later changes to the current transaction outcome are discovered by the [scheduled pass](storage-model.md#interest-application-and-reconciliation), without copying demand or waking each entry.

Use the [batch rules](storage-model.md#multi-piece-batches-and-lock-order) to select a target, freeze and recheck it before issue.

### Backend destination registration and eligibility

Operators pre-provision usable datasets at more distinct SPs than the three-copy target requires. Rhizome does not automate dataset creation or maintain slots or hot, spare, or drain roles. Client-facing create-and-add remains supported; backend batches only append to registered destinations. Coordinate provisioning nonces with live workers if the same payer is used on the pinned backend chain.

Before registration, verify the exact canonical creation at configured depth: its block and transaction, verifier dataset ID, FWSS client ID, payer/payee, registry SP, and the placement profile from metadata. Recheck the chain basis on publication. Registration is idempotent for the same verified creation, not for a fork that reuses its numeric ID.

At most one dataset per SP and placement profile is eligible for additions. Initial replication and repair both use that dataset. Assign new work only while the matching destination is applicable and eligible. Configured eligibility alone is not evidence of healthy, funded capacity; follow [funding policy](funding-and-lifecycle.md) for admission and fulfillment constraints. If no eligible compatible destination remains, leave the deficit due and visible. Staging can proceed independently, but it does not count as established protection.

Making a destination ineligible abandons its unissued batches in the same transaction. Continue reconciling possibly-issued batches against their original incarnation; existing applicable memberships remain usable and count toward protection. Positive loss stops counting the affected copies. Transient status failures alone do not prove loss. See the [operator switch procedure](../operations.md#register-backend-destinations).

### Inclusion and reorgs

Client derives ordered membership from the currently applicable result and exact dataset creation. On a fork, hide stale assignments until Txmanager revalidates or replaces them. If a fork swaps two assigned IDs, expose only applicable assignments and fail closed on ambiguity. A valid unchanged result becomes visible on revalidation without a Client write.

An applicable revert or cancellation pauses only that admission's future protection work. An orphaned failure restores demand, and the scheduled planner rediscovers it. A frozen batch can finish with temporary surplus. No failed addition authorizes the release of a live membership; follow the [deletion rules](storage-model.md#client-piece-deletion).

In the planned removal workflow, resolve removals to entry/placement, inclusion and exact external target at the authorization/observation view. Persist this binding before handoff, revalidate applicability and confidence before issue/retry, and apply later results to the recorded relationship. Reconcile escaped effects against their actual chain context.

### Durable discovery

Discover accepted work through its durable transaction request and planning key. Neither depends on an HTTP waiter. Transaction management wakes the dataset for changed or newly applicable outcomes; lifecycle and funding checks follow their own schedules.


## Interruption and race obligations

| Event | Required result |
| --- | --- |
| Known backend-funding or three-compatible-SP shortfall before new acceptance | Retryable failure; no accepted demand or client transaction |
| Backend readiness unknown, after required validation and parking | Do not probe solely for readiness or reject solely for missing information |
| Required contract preflight or parked-source evidence cannot be established | Do not accept or issue the client transaction |
| Admission commits, then the process dies or the response is lost | Recover dataset, admission, entries and transaction request; placement planning is already due |
| A new admission races removal of a shared placement | Serialize acceptance and removal under the same CID/profile key; recheck Client demand before first issue |
| A reorg invalidates an admission failure | Demand is visible from the current outcome; the scheduled planner rediscovers it. |
| A reorg invalidates deletion evidence or its confidence | Restore full demand and wake the planning key atomically under the [deletion contract](storage-model.md#client-piece-deletion). A superseded binding cannot release a new membership. |
| Receipt publication is interrupted or data is read during a fork | The correlated result and proof wake commit together; readers never see stale assignments as current. |
| Transfer response is lost, or owner dies after issuing work | Reconcile the stable operation; retain unknown outcome and fence stale local writes |
| A parking refresh response is lost or the owner dies | Recover against the same source key and requested deadline; do not assume the refresh took effect |
| Batch formation is interrupted | Batch and placement assignments exist together or neither does |
| Backend destination was not registered with applicable creation evidence at canonical depth | Do not freeze or issue against it; staging may proceed independently |
| Backend POST or handle is lost, or owner stops before saving `Location` | Keep minimal issue evidence; do not replay the POST or search events/nonces. Replan within the retry budget when the old work ceases to cover the deficit |
| Takeover has a saved handle; GET is pending, malformed, mismatched, or unavailable | Poll under the backend status contract; no new membership without positive, correlated terminal success |
| A known backend confirmation is positively invalidated | Stop counting it and reconcile demand; preserve its historical binding where referenced |
| Client confirmation precedes replication, or a later outcome fails | Report progress separately; pause only future work for the failed admission while its receipt applies. |
| Destination becomes ineligible | Preserve demand and applicable old memberships; release unissued frozen reservations, reconcile issued batches against their exact incarnation and replan |
| One of repeated `[P, P]` entries or a shared membership is deleted | Release only that entry after applicable removal reaches required confidence; retain protection needed by other entries |
| A-old removal completes after A-new at the same SP | Apply only to A-old and reassess protection |

