# Greenfield domain and data model for Rhizome

Product scope is in [Rhizome product goals](../product-goals.md). This review records the rationale and compact model; the linked owning documents specify workflow contracts.

## What stays and what goes

| Keep | Simplify |
| --- | --- |
| Multiple client chains; one pinned backend chain | Pin one FWSS, PDP verifier, and Filecoin Pay binding per `chain_id`. Use `chain_id` as the deployment key; the FWSS address still participates in signatures and calls. Validate the existing SDK route against the pinned binding. Do not repoint a registered chain. |
| Client create-and-add, append to a dataset created through Rhizome, and synchronous SDK addition | Keep the [real-hash response and replay contract](execution-and-integrations.md#transaction-hash-response-contract). The client POST waits for the first real hash; the SDK waits for client-facing inclusion. Neither waits for backend AddPieces. |
| Backend batching, direct transfers, and independent proving | Operators pre-provision usable datasets at more SPs than the three-copy target requires. One additions-eligible dataset per SP and profile serves normal and repair work; no hot or spare designation. Remove automated dataset creation; defer sweeping lost datasets and surplus effects. |
| Three confirmed copies at distinct eligible SPs; shared protection | Derive demand from accepted client entries. Share compatible placements across client chains. All backend commitments use the pinned backend chain. No copied interest table, per-client placement graph, or replica counter. |
| Active-active PostgreSQL recovery | Key work by its owner. Keep a separate scheduling row where publishers must wake work without taking the domain lock. Retain the identity and evidence needed to recover an issued effect. |

The backend chain can also serve client datasets. Client and backend deals, payments, and proofs remain separate; a backend chain outage can delay commitments and repair even when a client chain is healthy. This retains [shared backend protection](../adr/0002-shared-backend-protection.md), [independent client confirmation](../adr/0004-independent-client-confirmation.md), [separate proving](../adr/0001-independent-client-and-backend-proving.md), and [direct transfers](../adr/0003-direct-piece-transfers.md).

## What the proof of concept showed

Keep its [atomic admission boundary](storage-workflows.md#acceptance-and-concurrent-replay), [piece-keyed planner](../../internal/storage/internal/storagesql/planning.sql#L1-L25), immutable batch order, and branch-aware membership lookup. They prevent duplicate planning, preserve shared demand, and keep late outcomes and reused on-chain IDs bound to the right records.

| Finding | Design response |
| --- | --- |
| Acceptance could treat a stale source observation as current even when the source update discarded it. | Lock the exact source and check its current guarantee. Neither a prior HEAD nor an upsert row count establishes readiness. |
| Automatic creation could give up before a known inclusion reached depth. Eligibility for new adds used to be conflated with validity of old copies. | Register verified destinations. Eligibility for new batches does not change established memberships. |
| A worker outage could extend polling for an abandoned batch. | Anchor the cutoff to effective reservation release, not takeover. |
| [Devnet proving](../../internal/proving/source.go#L16-L48) fetches whole pieces [up to 64 KiB](../../internal/platform/devnetwitness/witness.go#L16-L17); [native staging](../../internal/storage/curio/devnet.go#L155-L175) supplies synthetic retention and readiness. | The first proof can precede every backend append. Verify authorized staged witnesses and cleanup-safe retention at the supported piece size before accepting real data. |
| [Eligibility](../../internal/provider/policy.go#L26-L69) comes from configuration; [provider wiring](../../cmd/rhizome/providers.go#L20-L92) installs no backend funding observer. | Configured eligibility is an upper bound, not healthy, funded capacity. |
| The [transaction worker](../../internal/txmanager/worker.go#L141-L240) rebroadcasts and can cancel obsolete proofs; it does not generally fee-bump client sends. | Bound ordinary nonce allocation ahead of proofs. Verify same-nonce fee recovery and SDK status behavior against the proof submission budget. |

## Domain model

- **Client service owns datasets and ordered admission entries.** Create-and-add reserves a stable identity; `[P, P]` is two memberships, not two protection targets. Read membership and demand from the current transaction outcome, without an applied copy.
- **Storage owns protection work, staged sources, pulls and batches.** Staging supplies bytes and witnesses. Unexpired pulls and frozen batches reserve coverage. A batch groups staged sources for one backend dataset and assigns an exact placement identity to each entry.
- **Proving owns actions, not a second dataset registry.** An applicable client membership authorizes witness lookup. Proving reads the chain schedule and collects witnesses in memory, then saves the exact action before submission. A proof action, its sender nonce, and its signed attempts are different identities.

Use [correlated Curio confirmations](execution-and-integrations.md#curio-backend-commitments) as evidence that a compatible placement stores the piece and can supply witnesses. Separate monitoring verifies those claims and feeds repair; routine fulfillment does not independently verify each confirmation or keep a separate committed-witness readiness state. Proving still verifies the witnesses it uses. An admission may rely on protected staging before any backend confirmation.

Reconcile protection by `(PieceCID, required profile)`, the lock and wake key. Preserve signed metadata; derive a **placement profile** only from properties with explicit placement rules. A backend placement counts only for its verified profile. Different client terms or chains do not by themselves prevent reuse within that profile.

For example, Curio recognizes the [presence of `withIPFSIndexing`](https://github.com/filecoin-project/curio/blob/65a882ed16c5e1611ee2fe9a2a571d34b9664426/pdp/indexing.go#L17-L31) in dataset creation metadata. A non-indexed destination cannot satisfy indexing demand, and an unflagged client dataset does not opt into an indexed placement. One PieceCID can require both profiles. [Source access](storage-model.md#source-access) is checked separately: a restricted source cannot supply a public destination. Initially support only the standard profile; reject known unsupported requirements rather than treating them as standard.

## Relational sketch

| Relation (owner) | Key and durable facts |
| --- | --- |
| `chains` (chain access) | PK `chain_id`; immutable FWSS, verifier, and Filecoin Pay addresses; current branch generation on the same row. Client routing may be enabled on multiple rows. Pin the backend chain and payer once at database initialization; startup verifies all configured bindings. |
| `client_datasets` (Client) | Stable local PK; immutable payer, payee, FWSS client dataset ID, and required placement profile. Unique `(chain_id, payer, client_dataset_id)`. Create provisionally with create-and-add. Derive the verifier dataset ID from the applicable creation result. |
| `upload_grants` (Client) | PK upload ID; client chain, provider binding, requester binding where applicable, size/CID bounds, and creation/handoff expiry. No dataset FK: the client can upload before create-and-add. A grant locates a source; it does not prove custody or authorize the client call. |
| `admissions` (Client) | PK admission ID; dataset FK, operation kind, bound signed semantics, and exact transaction reference. Derive demand and assignments from the current outcome. |
| `admission_entries` (Client) | PK `(admission_id, ordinal)`; canonical PieceCID and FK to original upload grant. Freeze a nonempty dense order; index by PieceCID for demand. CIDs may repeat. |
| `piece_work` (Storage) | PK `(piece_cid, required_profile)`; indexed `plan_due_at`. Lock and wake one protection deficit without serializing other profiles. |
| `staged_sources` (Storage) | Provider binding, canonical CID, access mode/scope, and exact staging reference where available. Distinguish public and restricted copies; keep current readiness and retention, and one fenced refresh to an absolute deadline. |
| `backend_datasets` (Storage) | Exact creation on the pinned backend chain; stable registry SP, verifier and FWSS client IDs, payee and verified profile/access. Verify the payer against the backend pin at registration. Eligibility is unique per SP/profile and controls new work, not the validity of existing copies. |
| `transfers` (Storage) | Stable pull identity, planning key, destination SP, exact source and access, request and reservation deadline. On success publish the staged source. |
| `batch_entries` (Storage) | Immutable ordered entries with one exact source per piece. The entry is the placement identity; a later assignment cannot retarget it. |
| `backend_batches` (Storage) | PK batch ID; reference to the exact registered dataset, nonce claim, immutable ordered payload and signed request, issue marker, status handle, reservation and late-poll deadlines, and first assigned ID/count. Derive the verifier dataset ID and profile from the registration and member IDs from the frozen ordinals. |
| `fwss_nonce_claims` (submission) | One-shot PK `(chain_id, payer, nonce)` and unique module operation/role. Create-and-add claims both the client dataset ID and add nonce. Client and backend claims share the namespace for the same payer on the same chain. Provisioning must coordinate nonce allocation for any payer also used by live workers. |
| `proof_dataset_work` (Proving) | PK and FK to the Client dataset; due time, lease and generation. Publishers wake this row without taking the dataset write lock. No second dataset registry. |
| `proof_actions` (Proving) | PK action ID; Client dataset and exact creation, challenge or transition preconditions. Read unresolved or reopened actions through their transaction requests. |
| `senders` (submission) | PK `(chain_id, sender)`; lock key for the [sender nonce protocol](execution-and-integrations.md#transaction-outcome-publication). |
| `tx_requests` (submission) | Stable request ID; exact chain, sender, call, nonce, current outcome and leased schedule. The request owns the expected entry count and append target, and pins the original creation block and hash. On inclusion, store the resulting verifier dataset and first piece ID. |
| `tx_attempts` (submission) | PK `(request_id, attempt_number)`, unique `(chain_id, signed_hash)`; exact signed bytes for the original or cancellation. Treat every saved attempt as possibly broadcast. The first hash stays the SDK status alias. Reconcile both hashes after cancellation, but rebroadcast only the cancellation. Its confirmation does not mean the original action succeeded. |

The [outcome contract](execution-and-integrations.md#transaction-outcome-publication) owns applicability. Historical bindings belong to the exact operations that depend on them, not an outcome mirror.

## Durable boundaries

| Boundary | Required behavior |
| --- | --- |
| **Admission gates** | Keep the [current admission rules](funding-and-lifecycle.md#agreed-admission-policies). Reject retryably when existing evidence establishes insufficient backend funding or fewer than three eligible SPs with compatible destinations. Unknown backend readiness alone does not reject or trigger extra probes. Accepted replays bypass new-admission gates; existing obligations keep reconciling. |
| **Accept → client send and storage reconciliation** | Verify authority, exact client preflight and [parked-source evidence](execution-and-integrations.md#parked-source-evidence). Lock affected planning keys and exact sources in order. Recheck current guarantees and persist the provisional dataset if creating, admission, entries, nonce claims, source facts, planning wakes, and executable client call together. No backend hold state. Accepted replay bypasses fresh gates. Disconnect stops the HTTP wait, not either workflow. |
| **Client send → membership** | Save exact bytes before issue. Resolve membership from [the applicable outcome](execution-and-integrations.md#transaction-outcome-publication). Reconcile escaped appends against their original creation and route. |
| **Plan → pull and refresh** | Reserve only the distinct-SP deficit per planning key. Recheck exact source access and retention before first issue. Recover pulls by original ID and refreshes by source and absolute deadline. Other profiles observe source changes on their scheduled passes. |
| **Retained staging → batch** | Use the selected SP's additions-eligible dataset for the required profile. Recheck demand, exact staging, coverage and duplicate subpiece commitments before freeze. Check destination and source again at first issue; temporary surplus after freeze is allowed. |
| **Issued batch → backend membership** | Poll a saved handle; never replay a possibly-issued POST with no handle. Count Curio’s ordered assignments and [audit the batch nonce independently](execution-and-integrations.md#curio-backend-commitments); do not reconstruct assignments from chain logs. Derive the late-poll cutoff from reservation release, not takeover. A late result updates only its original batch. |
| **Client inclusion → first proof** | Resolve an applicable `(chain_id, dataset_id, piece_id)` to an authorized entry. Obtain a verified witness even if protected staging is the only source. Use a due lease per client dataset. Takeover before enqueue can recollect; after enqueue it recovers the exact action and escaped nonce. Follow the [proof issue checks](proving-and-assessment.md#transaction-handoff-and-recovery). |
| **Destination ineligibility or loss** | An ineligible dataset receives no new work. Release frozen but unissued reservations and replan; keep reconciling possibly-issued work against its original dataset. Eligibility alone does not invalidate existing memberships. Invalidate affected copies and wake repair on positive loss evidence, not on transient status failures. Use other eligible compatible destinations; if none remain, keep the deficit due and visible. |

Follow the [planning protocol](storage-model.md#planning-consistency-protocol) and [work lease rules](execution-and-integrations.md#durable-work-coordination). Admission makes the key immediately due; scheduled passes rediscover later source changes and restored demand.

## Acceptance tests for the model

- Lose the create-and-add response; replay after the upload grant expires. The same authorization returns the original hash and never creates another dataset or entry.
- Existing evidence establishes only two eligible SPs: reject new admissions even if one SP has several datasets. If backend readiness is unknown instead, proceed when mandatory checks pass. Neither case blocks replay of accepted work.
- Admit `[P, P]` on chain A and `P` on chain B. Failure on A cannot remove B's demand; orphaning A's failure restores its demand. Two destinations at one SP count once.
- Reassign a client dataset or piece ID on a fork. Old bindings cannot authorize witnesses. An unchanged outcome becomes usable again when Transaction management revalidates it. An escaped append remains bound to its original target.
- Race source loss against acceptance. Commit only if the selected source's current guarantee still qualifies. If it qualifies, demonstrate proving before any backend append has confirmed.
- Crash after a batch POST but before saving its handle. Replan without replay. With a saved handle, accept a valid late outcome only for that batch. An outage past its fixed cutoff does not reopen polling.
- Reject a second additions-eligible dataset for the same SP and profile without displacing the first. Distinct profiles are independent. If a piece has copies at A, B and C and C's dataset is lost, repair onto another qualifying destination, such as D or E, without operator intervention.
- When a non-standard profile is supported, reconcile indexing and non-indexing demand for the same CID separately. A placement counts for only one profile. An authorized source can supply both; both keys rediscover its loss.
- Make a dataset ineligible while two batches target it, one frozen and one possibly issued. Release and replan the first; reconcile the second against its exact dataset. Valid old memberships still count.

## Deferred model work

Client deletion is required for release but left out of this sketch. Extend the model using [membership-scoped deletion](storage-model.md#client-piece-deletion): retain protection while the entry remains provable, then release only that entry's demand after applicable removal evidence meets the confidence gate. Other entries sharing the piece keep their protection. A sweep of lost backend datasets is not a client deletion workflow.
