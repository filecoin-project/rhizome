# Execution and integration contracts

This document defines shared worker coordination and external execution contracts. The [storage model](storage-model.md) and [admission workflow](storage-workflows.md) define the domain records and transactions that use them.

## Durable work coordination

Reconcile by a stable domain key. A wake means that the worker should read current facts, not replay the event that woke it. Use the same decision path for scheduled work, changed evidence, retries, and takeover.

| Work | Transaction boundary |
| --- | --- |
| Local domain change | Call the owning module's transaction-aware API directly when the changes belong in one commit. For SQL-only work, read current facts under the domain locks and commit the decision, follow-on work, and wake consumption or rescheduling together. If the due marker is separate, discover without locking it and take its lock last. No lease. |
| Reconciliation across I/O | Claim only when a worker slot is available. Read external evidence outside SQL, then recheck ownership and the applicable domain inputs before committing. Repeat cheap reads on takeover; checkpoint results needed for correctness or deadlines. Persist a next wake instead of holding a worker or lease while waiting for a receipt, retry time, or epoch. |
| External mutation | Record a stable intent and its exact parameters before issue. The executor advances that intent, records attributed outcomes, and makes the domain due. Resolve or safely replay the same operation where the integration supports it. For [Curio backend commitments](#curio-backend-commitments), an unconfirmed attempt can stop contributing to planned protection without being replayed or proving that nothing happened. |

Use an indexed due marker on the owning row when that row already identifies the work and its writers share the same lock. Use a separate coalescing inbox keyed by work kind and domain key when a producer should wake a consumer without taking its domain locks. Create the proof inbox row on the first wake during transaction outcome publication; later wakes update the inbox without taking a domain lock. A wake contains no business payload. Commit a changed fact and the wake it requires together. Keep individual, non-superseding effects discoverable by stable identity; when a consumer needs its own durable copy, hand off the exact effect evidence rather than treating the wake as evidence.

### Claims and concurrent wakes

For leased work, keep `due_at`, `lease_until`, and `generation` with the scheduling key. An indexed claim time is `coalesce(lease_until, due_at)`: an expired lease is claimable even if no wake is pending. Use bounded `FOR UPDATE SKIP LOCKED` scans in short transactions. This is not a fairness or deadline guarantee.

- **Wake:** set `due_at` to the earlier of the pending and requested times, without changing the lease.
- **Claim:** consume `due_at` if it is already due, preserving any future wake; increment `generation` and start a bounded lease.
- **Fence or renew:** lock the work row before comparing the generation and live expiry against `clock_timestamp()`. Roll back guarded writes on mismatch or expiry. Renew independently of blocked I/O when necessary.
- **Finish:** under the same fence, release the lease and retain the earlier of the pending wake and the next time requested by the worker. A wake received during a claim survives; a crash before finish recovers by lease expiry. No separate wake revision is needed.

For a separate inbox, claims and renewals touch only the work row. In a transaction that also changes domain state, take domain locks first and separate scheduling locks last, in stable key order if there is more than one. Commit the fence with the guarded writes. Retain the work row while an old claim might still refer to it; never reuse its generation for the same key. A lease fences local writes, not an issued external request or the freshness of the facts used to authorize it. Shutdown stops new claims and lets committed work recover normally.

### Transaction outcome publication

Enqueue the logical transaction with the domain intent and its reconciliation key. Each request retains its sender nonce, signed attempts, and one current correlated outcome. A receipt names its exact attempt and block; a successful client addition has a compact ordered assignment. An orphaned outcome is cleared without changing the saved attempts or reusing an escaped nonce. Record historical bindings on operations that depend on them, not as a second receipt log.

Use a sender account exclusive to Rhizome on each chain. Under the chain branch, sender, and claim locks, defer fresh nonce assignment while any assigned request has no receipt or an unfinalized receipt that needs revalidation. Otherwise assign the greater of the observed next chain nonce and the successor of the highest retained assignment. Reject exhaustion. Only stopping a request before any signed attempt is saved clears its assignment. A fork that reopens a lower nonce blocks signing, replacement, and rebroadcast at higher nonces until the lower nonce is resolved; receipt reconciliation can proceed out of order.

Client and Proving read the current outcome directly. Publish a changed outcome or restored applicability and [wake the proof dataset](proving-and-assessment.md#claiming-waking-and-fencing) atomically. A wake is not evidence that an outcome is applicable. On a known fork, revalidate stale receipts; do not authorize a witness from an inapplicable assignment. Reconcile an escaped append against its original dataset creation binding and route even if the same verifier ID has since been assigned elsewhere.

For an obsolete append or proof with a saved attempt, Transaction management may save a same-nonce cancellation before broadcasting it. The cancellation calls the same verifier's exact four-byte `getChallengeFinality()` selector with zero value and at most 1,000,000,000 gas. The [pinned verifier implementation](https://github.com/FilOzone/pdp/blob/cc3f5eaffee7df80471b671a4e35a42b000685b8/src/PDPVerifier.sol#L292-L294) only returns an immutable value. The original can still win. A canonical cancellation receipt without logs consumes the nonce whether it succeeds or reverts.

Transaction management stops routine rechecks after verifying the exact included block against a trusted EVM finality signal. Enable this only for client deployments whose RPC exposes consensus finality. Finalized outcomes remain applicable when later forks revise unfinalized outcomes. Confirmation depth is not finality. Without verified finality, continue ordinary rechecks without delaying initial status or proof work.

Check a tracked creation against the pinned chain view used to authorize or interpret a dependent action. Transaction management's recorded branch can lag a fork that the RPC already sees. Append and Proving use standard EVM block RPC to verify ancestry from the exact view. Finalized history can use an indexed height lookup; unfinalized history does not wait for finality. If ancestry is unknown, retry rather than treating the original creation as replaced.

## Deployment-scoped client API

Configure Synapse's MSP base URL with `/deployments/{chainId}/{fwssAddress}` already included. `chainId` is the EVM chain ID in canonical decimal, and `fwssAddress` is the FWSS EIP-712 verifying-contract address (`0x` and 40 hex digits; compare decoded bytes and emit lowercase). Use this base URL for `POST /uploads/preflight`, `POST /pdp/data-sets/{dataSetId}/pieces`, `POST /pdp/data-sets/create-and-add`, and the corresponding status URLs. Direct provider URLs are outside this namespace.

Resolve `chainId` against client-enabled chain configuration before any dataset lookup or provider selection and require the decoded `fwssAddress` to match that chain's single pinned FWSS. Reject missing, malformed, or unsupported selectors without a default. Use the configured network, RPCs, contracts, and MSP accounts. Verify each RPC's chain ID against configuration. The FWSS address remains part of the SDK selector and contract domain; it is not a second deployment key.

Use [exactly one pinned backend chain](storage-model.md#reuse-compatibility), which may also be client-enabled. The client selector chooses where to execute the client's contract operations, not where to select providers, commit backend datasets or account for backend funding.

Routing does not authorize a request. On create-and-add, the PDP `recordKeeper` must equal the selected FWSS address. Validate caller authority and the signed EIP-712 domain against the selected deployment. Use the retained binding to correlate accepted replays without rerunning new-admission checks. When resolving a status hash, verify that the admission belongs to the deployment in the URL.

Use the deployment selected by the configured MSP base URL for dataset lookup, signing, submission, receipt interpretation, and FWSS nonce recovery, including the configured FWSS view address. Save it with the prepared commit and ordered upload IDs. Direct-to-provider SDK calls remain unchanged.

Keep saved bindings usable for reconciliation, status, and supported [replay](#replay-behavior) across configuration changes. Reject replay or recovery with a mismatched client configuration.

Pin exactly one immutable FWSS, PDP verifier, and Filecoin Pay v1 binding per chain. The [PostgreSQL chain record](storage-model.md#acceptance-records) keys this binding by `chain_id`. Do not repoint a registered chain or add a second FWSS selector for it.

### Fresh append identity

Look up the assigned uint64 PDP dataset ID in PostgreSQL on the selected chain. Require one applicable published success for a Rhizome-managed creation matching the client, payer, FWSS, payee, verifier and sender. Verify that the exact creation block is an ancestor of the pinned preflight view. Verify the EOA signature locally with the retained client-chosen dataset ID and use the retained placement profile. Admission does not read on-chain identity getters or discover receipts on demand, even to authenticate a nonce collision. An exact authenticated replay instead uses its retained binding and bypasses these checks even after a reorg.

Published creation binds the route because the pinned PDP sets the [listener and provider at creation](https://github.com/FilOzone/pdp/blob/cc3f5eaffee7df80471b671a4e35a42b000685b8/src/PDPVerifier.sol#L667-L695) and FWSS [records the payer, payee, provider and client-chosen ID](https://github.com/FilOzone/filecoin-services/blob/305a44723c1f0e612e294f51f5fccfc5a4812a62/service_contracts/src/modules/FWSSDataSetModule.sol#L155-L182) and [rejects provider transfers](https://github.com/FilOzone/filecoin-services/blob/305a44723c1f0e612e294f51f5fccfc5a4812a62/service_contracts/src/modules/FWSSDataSetModule.sol#L362-L377).

Before provider effects, simulate the exact call from the configured sender at the pinned view. [PDP AddPieces](https://github.com/FilOzone/pdp/blob/cc3f5eaffee7df80471b671a4e35a42b000685b8/src/PDPVerifier.sol#L879-L915) checks liveness and the sender; the [FWSS callback](https://github.com/FilOzone/filecoin-services/blob/305a44723c1f0e612e294f51f5fccfc5a4812a62/service_contracts/src/modules/FWSSAuthorizationModule.sol#L86-L189) checks termination, nonce, authorization, metadata and payment. Recheck canonicality after preflight and fence the database branch and exact creation in the acceptance transaction.

A missing, unpublished, stale, ambiguous, unmanaged or mismatched route returns `404 Not Found` without acceptance, `Location` or retry hints. With a matching creation, invalid signed authorization returns `400` and an authenticated nonce conflict returns `409` before simulation. For a fresh nonce, simulation that finds the dataset is no longer live returns the same `404`; other contract simulation rejections return `422`. Infrastructure failures return `503`.

### Deployment routing verification

- Exercise colliding dataset IDs and payer nonces on client chains A and B, with both using the same backend on chain C. Admit the same PieceCID with compatible requirements on both: the admissions, proofs, and client funding stay on their respective chains, while demand can share one set of suitable backend placements. Removing or invalidating one entry must not release placements still needed by the other.
- Reject a second FWSS address on a registered chain, or an attempt to replace its pinned FWSS, verifier, or Filecoin Pay v1 binding. Verify that client and backend authorizations for the same payer on the same chain cannot claim the same nonce, including creation IDs.
- Reject an unknown selector before provider or chain I/O. Reject mismatched signing domains, record keepers and upload IDs. An append without a matching published creation must fail without reading identity getters. A status hash from a different deployment must not resolve through the requested prefix.
- Lose the commit response and restart. After upload expiry, resubmit under the saved prefix and recover the same admission and original hash. Wait for the receipt and exercise nonce fallback against the original deployment. A reorg on A must not invalidate B's evidence; an outage on C can affect both clients but must not retarget either client's backend work.

## Source-backed authorization boundary

The FWSS and PDP contracts define the following rules for admissions, meaning accepted signed AddPieces requests, including requests that also create a dataset.

| Fact | Consequence for MSP |
| --- | --- |
| FWSS stores `clientNonces[payer][nonce]` in contract state | Enforce nonce uniqueness by `(chain_id, payer, nonce)` with one pinned FWSS per chain; query and validate the pinned contract. |
| CreateDataSet consumes `clientDataSetId` in the same map | Creation and addition share one nonce namespace. A combined request uses different values for its creation ID and addition nonce. |
| AddPieces signs `clientDataSetId`, `nonce`, ordered `Cid[]`, and indexed piece metadata under an EIP-712 domain | Preserve the complete domain and signed payload, including order and metadata encoding. |
| Existing-dataset HTTP requests route by on-chain `dataSetId`; the signature names the client-chosen `clientDataSetId` | Resolve the payer and client-chosen ID through the [managed creation binding](#fresh-append-identity) before accepting the append. |
| Synapse generates a fresh nonce unless the signer supplies one | Each fresh nonce identifies a separate authorization. |
| PDP assigns consecutive piece IDs and invokes FWSS in the same transaction | On success, entry `i` gets piece ID `firstAdded + i`. A callback revert rolls back the entire addition. |
| FWSS records the dataset ID and next piece ID as the nonce outcome | Match nonce consumption to the signed request before recording success. |

Use the dataset's validated payer in the nonce key, including when a session key or dataset authorizer signs for that payer. The exact contract preflight determines contract authorization.

## Request and entry identities

### Logical request key

For an AddPieces authorization, use the logical key:

`(chain_id, payer, nonce)`

Persist one admission for that key. The [FWSS nonce claims](storage-model.md#acceptance-records) enforce one-shot uniqueness across operation kinds, datasets and client/backend use. Client service uses those claims to find the accepted admission, not to authenticate a replay.

Bind that key to:

- EIP-712 domain name/version, chain ID, and verifying contract.
- Exact ordered signed piece CID bytes, client-chosen dataset ID, nonce, and metadata keys/values with their signed representation and order.
- The routed/expected on-chain dataset and its validated payer/client-ID relationship, or the exact dataset-creation authorization when creating it in the same transaction.
- The configured PDP verifier, sender, and payee.

Compare an authenticated replay to the retained admission binding, not to a digest on the nonce claim. Authenticate before disclosing a collision. Recover only a Client add claim with matching signed semantics and admission route; equivalent encodings and separately valid signatures may match. Execute the retained call, including its original signature bytes and exact value, and keep the original append creation.

Validate identity, authority, payload correlation, and admission checks before claiming a nonce. Keep preflight and RPC outside the acceptance transaction. A duplicate insert conflicts even for the same owner. After rollback, the loser compares the committed binding and admission route, call target and value, and ordered pieces before recovering the winner; it does not reclaim the nonce.

### Per-entry admission and interest

Each accepted ordered entry is identified by:

`(logical request identity, zero-based entry index)`

Client service retains this identity before on-chain piece IDs exist. Storage management derives demand from the ordered Client entries and their applied outcome and retention decisions; it does not persist a second copy of their interests.

After confirmation, retain the entry's association with `(chain_id, on-chain client-facing dataset ID, assigned piece ID)` and the corresponding inclusion identity so membership removal can withdraw demand for the correct entry. The chain binding identifies the verifier; retain the exact observed target in receipt evidence.

A fresh nonce creates a distinct addition even for the same PieceCID and dataset. Repeated PieceCIDs within one request also stay distinct: `[P, P]` creates two ordered entries and, upon inclusion, two assigned piece IDs and independently removable memberships, each with its own metadata. Share compatible source evidence and backend placements; deduplicate content lookups and coordination-lock keys while preserving every signed entry and its ordered outcome.

Curio rejects duplicate subpieces in one HTTP addition. MSP submits the client-facing call through Transaction management and applies Curio's rule to backend batches. Reuse compatible placements, and put any required distinct placements of the same piece at one SP in separate compatible batches. Keep the signed client request, entry outcomes, memberships, and payment semantics intact.

### Interest application

Ordinary confirmation leaves protection unchanged. An applicable failure suppresses new demand only for that admission. If a reorg invalidates the failure, demand is visible again from the current outcome and Storage rediscovers it on a [scheduled pass](storage-model.md#interest-application-and-reconciliation). Releasing an exact live membership follows the separate [deletion contract](storage-model.md#client-piece-deletion).

## Replay behavior

After validating caller authority and correlating the submitted request, apply these rules:

| Situation | Behavior |
| --- | --- |
| Same logical key and same bound request already accepted | Recover the existing admission and its saved response/status identity, bypassing new-admission gates and reusing its transaction and interests. |
| Same logical key but different signed semantics, route, or creation envelope | Reject the conflict and leave the original unchanged. |
| Fresh key with the same PieceCID | Run [new-admission checks](funding-and-lifecycle.md#agreed-admission-policies); reuse compatible backend protection. |
| Original signed request was rejected before durable acceptance | Retry the checks; no accepted nonce claim exists. |
| Accepted operation has no known external result | Reconcile the same operation and return its actual unresolved status. |
| Accepted operation has a conclusive terminal result | Return its retained result. |

After an uncertain attempt, the client must resend the original signed `extraData` and ordered body under the original deployment prefix. Calling high-level `commit()` again can generate a fresh nonce, and if the original attempt created a dataset whose ID the client never learned, a later commit can create another dataset. Neither the transaction hash nor the PieceCID replaces the original request. Cancellation and HTTP timeouts end the wait; accepted obligations remain.

## Transaction-hash response contract

On both PDP-compatible commit routes, return `201` with a status `Location` under the same deployment prefix, ending in the first real transaction hash. Synapse extracts `txHash` from that header and retains the deployment, `extraData`, and the piece count for chain-based waiting and recovery.

After durable admission, wait outside the acceptance transaction for Transaction management to persist the signed transaction bytes, their hash, and durable submission work. Return that hash only once these records exist. If the deadline expires first, use the HTTP error path and leave the accepted work and interests intact. The concrete timeout/error mapping belongs to API integration.

Use the durable operation record to recover after a crash or lost response. Replay returns the saved first hash when available. Keep that hash as a stable status lookup alias for the logical operation, even after fee replacement. Retain attempt hashes and use the SDK's `confirmedTxHash` field when the actual confirmed hash differs.

The POST acknowledges accepted transaction work; SDK storage success uses the completion path below. Preserve operation-specific status schemas, including the ordered assigned piece IDs and distinct combined-creation result fields. Keep durable request records and aliases for unresolved work and the supported replay window.

## AddPieces inclusion and reorgs

Successful canonical inclusion of the exact client-facing AddPieces call is the SDK success boundary. The SDK waits on the returned transaction hash and derives the ordered result from chain evidence. This does not wait for Rhizome's receipt observer, backend replication, or additional chain depth.

MSP matches decoded `PiecesAddedV2` events from the expected verifier to the accepted call and its ordered entries without re-encoding the event payload. Legacy `PiecesAdded`, missing or undecodable required fields, or mismatched calldata do not establish success. When a fork invalidates inclusion, retain accepted demand, intent, and physical transfers. If the authorization is unconsumed on the new branch, reconcile submission of the original authorization under the same admission. Transaction management retains the signed attempts, coordinates sender nonces and replacements, and publishes revisable outcomes.

An append remains bound to its original creation even if the verifier reuses the numeric dataset ID. The transaction worker still checks creation ancestry and the live PDP listener, storage provider and FWSS route before signing and transmission, including rebroadcast. Receipt checks use the original creation lineage, not live identity getters. If Transaction management positively establishes that the binding is obsolete, it stops an unissued append and releases its sender nonce; an escaped append is reconciled first and may require an inert same-nonce cancellation. Retain the first hash as the status alias if one was published. If no hash was published, the POST returns a conflict rather than asking the client to replay indefinitely.

Continue reconciliation after SDK success. Client-facing inclusion does not satisfy the separate [confidence gate for irreversible actions](#chain-confidence-for-irreversible-actions). The independent backend completion rule is the [Curio status contract](#curio-backend-commitments).

### SDK transaction waiting

The SDK's `waitForAddPieces` and `waitForCreateDataSetAddPieces` wait on chain receipts and recover using FWSS nonce state. Preserve this completion path for MSP: return the real transaction hash, and let the SDK derive success and assigned IDs from chain evidence.

The pinned SDK's [nonce fallback](https://github.com/FilOzone/synapse-sdk/blob/82833c2257aec923857107c50a0850e59c2821da/packages/synapse-core/src/warm-storage/submission-result.ts#L75-L84) does not match the signed contents. If a different authorization consumes the same payer nonce, the fallback can report that operation's outcome for the original request. The SDK uses fresh nonces by default; MSP still applies the stricter correlation rule below.

Chain success can precede [publication for fresh append](#fresh-append-identity). The [pinned Synapse append transport](https://github.com/FilOzone/synapse-sdk/blob/82833c2257aec923857107c50a0850e59c2821da/packages/synapse-core/src/sp/add-pieces.ts#L69-L89) does not retry `404`, and Rhizome adds no automatic retry for this gap. See the [Synapse proposal](../proposals/synapse-append-after-creation.md) for upstream feedback.

If you just created the target dataset, poll `GET /pdp/data-sets/created/{txHash}` under the saved deployment base URL. Use the creation's first `txHash` from `SP.submitCommit`, not a replacement hash. Wait for `txStatus: "confirmed"`, `dataSetCreated: true`, and the matching dataset ID. Then resubmit the same prepared append with `SP.submitCommit`, using the same deployment URL and ordered upload IDs. Do not sign again, call high-level `commit()` again, or create another dataset. A fork can still make the append unavailable after the status check.

## Chain confidence for irreversible actions

Before authorizing an action whose effects a chain reorg cannot undo, require its authorizing chain evidence to be canonical and at least the configured confirmation depth for that chain deployment. Start with a tentative value of 50 epochs for Filecoin. Depth is the observed canonical head epoch minus the evidence epoch, after confirming ancestry; a reorged observation never qualifies. This is a confirmation policy, not a finality guarantee. An action with a stricter requirement retains it.

Retain the evidence reference and recheck applicability before issuing the action. A known fork or unavailable confidence evidence blocks new destructive work until reconciliation. If an action already escaped, reconcile that exact operation; do not assume the fork reversed its external effect.

## Correlating success and recovering an unknown outcome

For MSP-submitted client-facing work, verify the retained signed bytes against their hash and the accepted chain, sender, nonce, target, calldata and value. Match the receipt to that hash at its reported index in the canonical block; no separate transaction lookup is required. Validate the applicable authorization, dataset, entry count and ordered contents before applying success. Keep the chain reference and action-specific confidence. Provider-relayed backend commitments use a [separate status contract](#curio-backend-commitments).

FWSS encodes an AddPieces nonce outcome `v` as follows:

- `datasetId = v & ((1 << 128) - 1)`
- `nextPieceId = v >> 128`
- For an expected request of `N` entries: `firstAdded = nextPieceId - N`, and entry `i` maps to `firstAdded + i`.

Validate the encoding, range, and context before using the candidate mapping. Zero upper bits on a consumed creation-only nonce are not an AddPieces outcome. Use the historical nonce result or matching receipt rather than the current dataset piece count.

When a nonzero nonce outcome might belong to a different signed request, recover the matching transaction/receipt or other authoritative evidence of the expected contents. Use targeted discovery as needed; dataset and count alone do not establish the match. Retain unresolved or conflicting outcomes until the evidence supports a decision. Conflict recovery stays bound to the original authorization.

A zero outcome establishes only that the nonce has no successful consumption in that chain view; its transaction may still be pending. Reconcile the original authorization against refreshed observations after a reorg, keeping its accepted identity and physical transfers.

## Curio backend commitments

This live execution contract applies to provider-relayed backend AddPieces on operator-provisioned destinations. Operators verify the exact creation and configured SP on the pinned backend chain at the required canonical depth before registering the destination. The executor does not issue backend dataset creation. This contract does not replace client-facing submission, receipt, and nonce recovery or the applicability and confidence checks for destructive removals.

| Evidence | What MSP may conclude |
| --- | --- |
| POST returns `201 Created` with a valid operation-specific status `Location` | Curio acknowledged the request and supplied a status handle. Persist the original hash from that location; this is not success. Resolve status against the configured provider and expected operation route. |
| Status GET returns `200 OK` with `txStatus: "confirmed"` | This is success only if the AddPieces checks below pass. The reported `confirmedTxHash` must be a valid nonzero transaction hash and may differ from the original status hash. |
| Confirmed AddPieces | An explicit `confirmedTxHash` is required. `txHash` matches the saved original hash, `addMessageOk: true` and `piecesAdded: true`, `dataSetId` matches the frozen destination, and `pieceCount` and the length of `confirmedPieceIds` both equal the frozen entry count. The IDs must be non-null `uint64` values in entry order, consecutive from the first assigned ID without overflow; `[41, 43]` is not a valid two-piece result. |
| Any other result | No new confirmation. This includes absent or unusable `Location`, missing or unavailable status, malformed or mismatched results, `pending`, `failed`, and `reorged`. A `confirmed` response without both positive flags does not establish success. Do not treat stale applied flags on a `reorged` response as success. Nonconfirmation does not show that no effect occurred or that bytes can safely be removed. |

Freeze one exact intent before signing. After signing, recheck local issue preconditions and save the exact signed POST body together with the possibly-issued marker, then POST those bytes unchanged. A crash before this commit can repeat signing, not POST. Keep the issue identity, target, issue time, and status handle if available. A takeover polls the saved original hash using the frozen dataset and entry count, without reading the body. If the POST or `Location` is lost, or the process stops after marking the request possibly issued but before saving the handle, do not replay the POST or use chain nonce state to adopt an unreported effect.

Only a correlated positive result can establish a backend placement. Trust the ordered assignment as evidence of storage and witness availability; require no additional receipt decoding, chain depth, first PDP proof or committed-witness readiness gate. Independent monitoring verifies these claims and feeds repair. Apply exact memberships only to the frozen attempt that earned them. A positively invalidated result stops counting and triggers repair; a transient status error alone does not erase a historical binding.

Use the selected SP's [additions-eligible dataset](storage-workflows.md#backend-destination-registration-and-eligibility) for the required profile. Freeze the exact destination incarnation, nonce and entry order. Verify the registered creation before signing; recheck local destination eligibility and staging before the issue commit. Disabling a destination atomically abandons its unissued batches; re-enabling it cannot revive them. Continue reconciling possibly issued batches against their original incarnation.

**Background nonce audit.** On the first audit after Curio confirms a batch, compare the saved dataset and ordered assignment with the [FWSS nonce outcome](#correlating-success-and-recovering-an-unknown-outcome) for the batch’s exclusively claimed authorization. Use one pinned canonical view on the backend chain, deep enough and newer than the report being checked. If the assignment matches, do not schedule further nonce reads until a new signal (such as a conflicting or reorged Curio status) requests an audit. A verified mismatch retires the original assignment and wakes repair; a stale or unavailable view does not change coverage. Do not record or poll backend append receipt blocks. This audit checks assignment, not byte custody or current membership after deletion. Verify the exact live membership separately before destructive removal.

A correlated negative status can signal an audit even without a confirmed hash. The same unresolved disagreement does not keep triggering audits.

Unconfirmed work counts as planned protection only within its bounded coverage window. When it no longer covers the deficit, replan under the affected [planning-key locks](storage-model.md#planning-consistency-protocol) with fresh attempts and authorizations, bounded concurrency, and backoff. Preserve demand and reuse suitable staged bytes. For an unresolved attempt with a saved handle, derive its durable late-polling deadline from effective reservation release (currently 15 minutes after release), not from when a worker notices the release. Takeover honors that deadline. Do not start new polls for the unresolved attempt at or after the cutoff; confirmed memberships still need reconciliation. An observed late result belongs to the original attempt.

The SDK can succeed on the independent client transaction before backend confirmation and can remain successful even if usable Curio confirmation never arrives. Curio may commit a copy on-chain without reporting a usable result; Rhizome cannot count that copy as established protection and may commission a replacement. Bounded replanning avoids replaying a possibly issued mutation or discovering and adopting unreported effects. It can leave an extra commitment on-chain; finding and cleaning up such effects belongs to a future inventory process, not the fulfillment loop.

Verify lost POST responses, interruption before the status handle is saved, takeover with a handle, `200` pending, and malformed or mismatched `200` success, including incorrect flags, count, or nonconsecutive IDs. Verify that a late result inside the window applies only to its original attempt, that polling an unresolved attempt stops at the cutoff, and that positive invalidation stops a known confirmation from counting. The lost-response path must converge on protection without an event search or operator action.

## Combined dataset creation and addition

The SDK's first commit can create a dataset and add its first pieces through `POST /pdp/data-sets/create-and-add`. Persist both signed authorizations, the complete ordered body, both FWSS nonce claims, the transaction request, and the entries from which initial protection demand is derived atomically. Creation claims the `clientDataSetId`; addition claims the nonce. Both use the same `(chain_id, payer, nonce)` namespace and must be distinct.

Until the transaction succeeds, identify each entry by the accepted request and its index. On success, attach the on-chain dataset and piece IDs to those entries. The verifier creates the dataset and appends pieces in a single transaction; a revert rolls back both actions.

Compare the entire combined envelope on replay, including the creation payload and its dataset metadata and payee. Use the real-hash response and the SDK's combined-operation result and wait contract.

FWSS supports `CreateDataSetWithStorageTerms` and its terms-aware creation `extraData`. Bind the selected `StorageTermId` and complete creation variant so execution and replay use the same terms. Synapse's signing helper exposes the legacy creation shape; signing the terms-aware variant requires SDK integration.

## Upload preflight and destination handoff

For a standalone introduction to the approach, see the [direct tus upload proposal](../proposals/tus-upload-proposal.md). This section defines the current design.

The Synapse integration must call MSP `POST /uploads/preflight` under the [deployment prefix](#deployment-scoped-client-api) before sending bytes. Client authentication is not currently required. Preflight accepts an optional expected PieceCID or raw length, works before either is known, and checks staging limits. MSP selects an Upload SP from the shared backend's eligible providers and persists a new upload record bound to the deployment and, if authenticated, the client. Preflight does not allocate a resource at the SP, reserve funds, or accept a storage obligation. If a preflight response is lost, retry preflight for a fresh upload ID; bound and expire unused records.

Return an MSP `uploadId`, the provider's absolute HTTPS `creationUrl`, a scoped `uploadGrant`, `maxSize`, and `creationExpiresAt`. The grant is an MSP-signed bearer JWT verified by the SP using MSP's public keys. Bind issuer, provider audience, creation operation, expiry, upload ID, size limit, any known size or expected PieceCID, and the authenticated client if the record is bound to one. Use the CID's encoded raw size when present. The deadline limits initial allocation only. If the grant expires before any resource is created, request a new upload ID and grant through preflight; do not renew the original grant.

The SDK uses the returned absolute `creationUrl` unchanged and creates the resource at the provider with tus 1.0.0 Creation. It uploads directly with PATCH and uses resource HEAD to recover its durable accepted offset. Unknown lengths use `creation-defer-length`; the provider enforces the size limit throughout and enforces any known size exactly. Preserve the provider's full resource and result URLs without adding the MSP prefix. Expose browser CORS on the required routes and send credentials only to authorized provider origins. Resumption requires replayable input.

The SDK retains the preflight result before issuing tus Creation. If the Creation response is lost, retry Creation with the same upload ID and grant under the provider's recovery rules, not with a fresh preflight.

The provider persists at most one resource per MSP upload ID, bound to its grant, before returning `201 Location`. Equivalent creation retries recover the existing resource under its access rules; conflicting parameters fail and expired resources cannot be recreated under the same ID. The provider establishes authenticated resource access for HEAD, PATCH, and result lookup independent of the creation grant's lifetime. Persist acknowledged bytes and offsets. On completion, durably schedule restartable CommP computation, expected-CID validation, and retrieval publication. Capture and persist any required witness cache from the same CommP calculation rather than rereading the piece in the normal upload path.

The provider advertises a repeatable, authenticated result lookup for the SDK on creation and resource HEAD responses. The result reports `receiving`, `processing`, `parked`, `failed`, or `expired`; `parked` supplies the upload ID, resulting PieceCID, and staging retention deadline. The SDK uses the PieceCID to sign AddPieces. Completing transfer or processing does not consume the resource identity. No client finalize request is required. Creation With Upload, parallel partial uploads, migration during upload, and already-present deduplication are outside this flow.

The SDK sends signed AddPieces to MSP, with one `uploadId` per ordered entry alongside the signed body. IDs are transport metadata, not FWSS authorization fields. Require every upload record to match the deployment and authenticated client. Resolve the saved provider by its registry identity on the backend chain; derive provider endpoints from its current configured origin, never from a client-supplied URL. Check that the signed PieceCID is available there; MSP does not check which upload supplied the bytes. A batch may span SPs. Duplicate signed entries remain distinct and may share a source. Accepted replays do not require a live upload or provider route.

Provider support for grant enforcement, idempotent creation and the piece result is an application contract, not a feature of [tus 1.0.0](https://tus.io/protocols/resumable-upload).

## Parked-source evidence

For direct uploads, MSP checks the signed PieceCID at the selected provider, not the provenance or completion of a particular tus upload. Require retrieval HEAD, sufficient staging retention, and witness readiness before durable acceptance. Verify that the deployed retrieval route can read staged bytes before membership; publishing a reference alone does not guarantee open-pieces placement succeeded.

### Mandatory confirmation: retrieval HEAD

Before durable admission, MSP performs HEAD on the selected Upload SP's direct retrieval URL, currently `/public/<expected-v2-CID>` under the configured provider origin. Require HTTP 200 and a valid `Content-Length` that exactly matches the raw size encoded in the signed expected PieceCID. The response must come from the selected SP's direct source endpoint and confirm current access rather than reuse stale cached headers.

Bound end-to-end time and response-header size, send `Accept-Encoding: identity`, require compatible content encoding, and read only the headers. Timeout, an unattributed response, or a failed response check leaves the source unconfirmed. Use HEAD as the source check; neither reference lookup nor upload/indexing evidence substitutes for it, and there is no implicit fallback to GET or a reference-creating POST.

Confirm the selected Upload SP. Repeated entries for the same source and PieceCID may share one correlated observation. Accepted replay recovers the existing operation without repeating admission checks.

HEAD confirms current readable access and advertised length under the trusted Upload-SP model. It neither proves the content nor establishes retention or witness readiness. Destination pulls verify the full content.

If initial HEAD does not confirm the source, reject or defer before durable acceptance, leaving admission entries, transaction work, and nonce claims uncreated. Keep attribution and distinguish unavailable or unknown evidence from a confirmed length mismatch. Source loss after acceptance triggers fulfillment and reconciliation while demand remains in force.

### Parking refresh and retention

Curio must provide an authenticated MSP-to-SP retention guarantee that serializes with staging cleanup. For a direct-upload source, identify a readable copy by PieceCID at the selected provider, independent of any tus upload or result. For a pull, use the exact staging reference from the successful operation and its expected PieceCID. Send an absolute retention deadline; the provider returns its effective guaranteed deadline only after committing the protection. Replaying the same request must not allocate another copy or move the deadline further. If the source cannot be protected, report failure rather than a guarantee. This does not protect against SP or disk failure.

Before acceptance, establish enough remaining retention for each selected source to cover handoff, queueing, transfers, proving while relying on the staged copy, commitment, and recovery; refresh if needed. If there is not enough proven time after accounting for observation age and clock uncertainty, defer or reject rather than accepting on HEAD alone. Publish the attributed guarantee on the staged source in the acceptance transaction. Storage management schedules refreshes while accepted work relies on the source, including for pulled staging. A failed or uncertain refresh cannot advance the known deadline. If availability can no longer be relied on, replan from other sources without withdrawing demand.

The creation deadline does not limit an existing upload. Unfinished-resource expiry and parked-piece retention are separate from it and from each other. HEAD and polling do not extend parking. Curio currently makes unclaimed PDP references GC-eligible from creation after `max(2, PDPUnclaimedUploadKeepHours)` hours (default two), except where protected by qualifying pending AddPieces work. The retention contract must integrate with that cleanup; nominal retention is not a guarantee of time remaining at admission.

### Witness readiness

For each selected Upload SP and signed PieceCID, require positive `witnessReady` evidence on the authenticated parking retention response before accepting a new admission. Curio reports readiness only when MSP can obtain an authorized piece witness from the protected staged source without backend membership, and any required cache is durable and verified against the expected CommP. Missing or negative readiness defers admission even when HEAD and retention succeed. Readiness is an acceptance precondition, not a retained per-entry flag; accepted replays do not recheck it.

On acceptance, recheck the selected source's current readiness and retention under its source lock. A prior HEAD or attempted update is not enough if a newer source observation invalidates the guarantee.

The authenticated staged-witness and cleanup-safe retention contracts remain deployment dependencies. Exercise authorized witness retrieval from protected staging at the supported piece size before accepting real data; a synthetic readiness response or a confirmed backend placement cannot demonstrate this first-proof path.

## Provider pulls

One pull operation transfers one piece from one source to one destination SP. MSP authorizes it through the same JWT trust and verification contract as tus uploads. Issue a pull-scoped token for the destination, not a forwarded client upload grant. Bind the stable transfer ID and exact parameters, including the expected PieceCID, source URL, and any byte limit, directly or through a request digest. Retain the exact source URL in the durable pull request before it may be issued; reissue expired credentials without changing the transfer ID or parameters. A new read or a newly planned pull can resolve a route from current configuration. The pull stages bytes without an FWSS signature or frozen batch; subsequent AddPieces commitments are batched separately.

Curio must recover pull status by stable transfer ID scoped to the MSP issuer and destination service. Repeating the same parameters returns the existing operation; different parameters conflict. Success returns the matching PieceCID, exact staging reference, and retention deadline. Use a new transfer identity for materially changed work. The pinned Curio pull handler keys work by service, signed `extraData` hash, dataset ID, and record keeper, and simulates AddPieces before creating new work. MSP transfer identity and authorization independent of AddPieces remain Curio integration dependencies.

Destination SPs must be able to fetch and verify the piece from the configured HTTPS source within their network and URL policies. The pull JWT authorizes the operation, not the source GET; apply the [source access rules](storage-model.md#source-access) independently. Initially use the existing public retrieval GET. Curio supports forwarding a Keysmith FOC-Grant for a restricted source; MSP still needs a separate scoped read contract to use it.

## Source and SDK evidence

Contract and Curio findings come from source review of Curio `fea0f868`, Synapse `f57ff11`, FWSS `352b614`, and PDP. Local Synapse exercises showed:

- With fixture PieceCIDs, an explicit nonce reproduced the authorization. Changing nonce, client dataset ID, piece order, or the encoding of empty metadata invalidated the original signature. Default signing generated distinct nonces, and duplicate entries retained their positions.
- The legacy streaming SDK discarded the cross-origin upload host. The tus SDK must preserve and use the provider's URLs.

## Source references

- [Synapse signing and ABI extraData](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/typed-data/sign-add-pieces.ts)
- [Synapse EIP-712 types/domain](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/typed-data/type-definitions.ts)
- [Synapse compact metadata representation](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/utils/compact-piece-metadata.ts)
- [Synapse HTTP addition/status contract](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/sp/add-pieces.ts)
- [Synapse combined authorization](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/typed-data/sign-create-dataset-add-pieces.ts)
- [Synapse combined HTTP/wait contract](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/sp/create-dataset-add-pieces.ts)
- [Synapse high-level commit and cancellation](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-sdk/src/storage/context.ts)
- [FWSS shared nonce storage](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/storage/FWSSStorage.sol)
- [FWSS AddPieces authorization/outcome](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/modules/FWSSAuthorizationModule.sol)
- [FWSS dataset creation identity](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/modules/FWSSDataSetModule.sol)
- [FWSS signature hashing/authorizer boundary](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/lib/LibSignatureVerification.sol)
- [FWSS public nonce lookup](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/modules/FWSSViewModule.sol)
- [PDP atomic addition and ID assignment](https://github.com/FilOzone/pdp/blob/3d486ae9ef6a5040acd55a0430307aa2802103c5/src/PDPVerifier.sol)
- [Curio addition conversion, duplicate checks, and response](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/pdp/handlers_add.go)
- [Curio existing pull authorization, replay, and grant forwarding](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/pdp/handlers_pull.go)
- [Synapse chain-only wait and nonce recovery](https://github.com/FilOzone/synapse-sdk/blob/f57ff119966b483205263b513b1220dd869415b6/packages/synapse-core/src/sp/wait-for-receipt.ts)
- [Curio open-pieces placement](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/tasks/openpieces/task_place.go)
- [Curio retrieval resolution](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/lib/cachedreader/hashspace_stage.go)
- [Curio piece HTTP serving](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/market/retrieval/piecehandler.go)
- [Curio unclaimed-reference cleanup](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/tasks/pdpv0/task_piece_gc.go)
- [Curio retention defaults](https://github.com/filecoin-project/curio/blob/fea0f8680ede3a995c1c0c1073cc90a2a392e4a6/deps/config/types.go)
