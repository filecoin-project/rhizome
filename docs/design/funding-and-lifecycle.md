# Funding readiness and service lifecycle

Related: [architecture ownership/policy](../architecture.md#payments-lifecycle), [admission workflow](storage-workflows.md), and [execution/replay contract](execution-and-integrations.md).

## Ownership and accounting scope

Payments owns funding observations and readiness, and supplies them to Client service and Storage management. Client service applies admission policy; Storage management owns backend fulfillment. Transaction management executes their durable requests.

Observe Filecoin Pay v1 payer accounts at `(chain_id, token, payer)` and operator allowances at `(chain_id, token, payer, operator)`. Resolve the payment contract from the [chain record](storage-model.md#acceptance-records) and retain the chain reference with each observation. Datasets and rails that use the same account share its funds. Account for competing uses of shared funds and allowances when assessing each admission.

Client-side and SP-side storage terms are separate commercial relationships. Assess MSP backend funding on the pinned backend chain independently of client funding, even when both use that chain. Mixed client-side terms do not partition placement reuse; the [storage model's compatibility rules](storage-model.md#reuse-compatibility) apply without changing the client's signed memberships and contract-enforced charges.

A [coalesced wake](execution-and-integrations.md#durable-work-coordination) lets Payments discover current account/rail bindings from client dataset changes. Read chain evidence outside PostgreSQL transactions. Under the account or rail lock, check the captured observation revision, live claim, and chain applicability before publishing; on a conflict refresh or leave the key due unless the winning evidence satisfies the same obligation.

## Contract preflight

### Existing-dataset additions

FWSS `piecesAdded` validates authorization, updates payments from the resulting total leaf count, and may replenish lifecycle reserve. Payment failure reverts both the addition and nonce consumption. Simulate the exact intended operation at an identified chain view, with its sender, contracts, calldata, value, and authorization. This authoritative preflight covers rail/operator authority, settlement of current lockup, deposited funds for aggregate lockup, rate/lockup-allowance headroom, one-time-fee lockup, and applicable reserve replenishment.

The preflight result applies to that chain view and reserves no funds. Use it in place of a separate MSP balance calculation. The update path does not require a general operator-approval flag after rail creation.


### New dataset with initial pieces

Creation checks projected payer funds and operator approval/headroom, creates rails and initial lockup/reserve, then adds the initial pieces atomically. Preflight the combined operation. FWSS `352b614` selects immutable per-dataset storage terms (currency, precision, price); payment updates and scaled fees/reserves use those terms, and the pricing module supplies PDP lockup and lifecycle-reserve parameters. Terms-aware creation signing requires SDK/deployment integration.

Track ERC-20 deposit allowance, deposited Filecoin Pay funds and FWSS operator rate/lockup allowances separately. Clients maintain their own Filecoin Pay balances.

## Funding observations for ongoing policy

Use `getAccountInfoIfSettled(token, payer)` when a funding decision needs a projected account view. It returns:

| Field | Meaning / caution |
| --- | --- |
| `fundedUntilEpoch` | Epoch at which aggregate account lockup can no longer advance at the current rate, given current funds and lockup. |
| `currentFunds` | Funds held by the Filecoin Pay account. |
| `availableFunds` | Funds remaining after projected account lockup through the applicable epoch, shared across the account. |
| `currentLockupRate` | Current aggregate account rate; a proposed addition can increase it. |

These values describe the observed account rather than reserved capacity for a proposed addition. A zero-rate account returns the maximum-uint horizon sentinel even with no funds. `lockupLastSettledAt` can be stale because settlement is lazy. Payments retains observation scope, chain view/reference, time, and reason; choose freshness and polling from the decision budget. Exact preflight requires no separate account read unless another policy needs one.

## Admission gates and interruption semantics

| Condition | Before durable acceptance | After durable acceptance |
| --- | --- | --- |
| Exact preflight establishes a client funding/allowance failure | Reject through the normal API error path without creating admission entries, accepted nonce claims, or client-facing operation. | Reconcile issued attempts. Only that admission's applicable failure suppresses its [protection demand](storage-workflows.md#inclusion-and-reorgs). |
| Required client preflight is unavailable or cannot be interpreted reliably | Reject or defer for an unknown dependency result; do not classify it as confirmed client underfunding. | Preserve accepted intent and reconcile when the dependency returns. |
| Exact client preflight succeeds | Client funding eligibility passes. Apply the known-shortfall gates below using available information. | Reconcile actual execution and reorg outcomes under the durable request identity; preflight reserves no funding. |
| Original accepted request is replayed | Recover the admission before fresh-admission gates. | Return or recover its retained status and reuse its transaction and entries. |
| Available information shows insufficient MSP backend funding/allowances | Return a retryable admission failure, without extra reads or probes solely for this gate. | Preserve fulfillment and reconciliation until funding returns; the SP is not at fault. |
| Available information establishes fewer than three eligible SPs with compatible destinations for a required profile | Return a retryable admission failure, without discovery or probes solely for this gate. | Preserve accepted demand and continue placement planning and repair as eligibility changes. |
| Backend funding or three-SP compatible capacity is unknown from available information | Admit if required validation, parking, Upload-SP selection, and other agreed gates pass. Retain the uncertainty without fetching information solely for this gate. | Discover execution needs and obstacles through normal fulfillment, assessment, and funding work; keep obligations durable. |

Preflight concerns the admission attempt. Ongoing client underfunding requires the still-unselected grace/hold, re-evaluation, and operator-approved termination policy; it does not automatically delete backend data or establish SP fault. Concurrent activity can consume shared funds and allowances after preflight. Request uniqueness and protection planning do not reserve them.

## Agreed admission policies

### Client funding

Use exact contract preflight as the sole client-side admission funding test.

### Known-shortfall gates for backend funding and provider capacity

Evaluate backend funding and three-SP capacity solely from existing module views, ordinary observations and required-work evidence. Count distinct eligible SPs with compatible registered destinations for the admission's required [placement profile](storage-model.md#reuse-compatibility); multiple datasets at one SP count once. Configured eligibility alone is an upper bound, not proof of usable capacity or funding. Reject retryably when sufficiently complete evidence establishes a shortfall; treat missing or partial evidence as unknown unless what is known already establishes the shortfall. Retain scope, attribution, freshness and completeness with observations. Unknown capacity is distinct from a known unsupported profile, which fails required validation.

Exact client preflight, suitable Upload-SP selection, and the [parked-source checks](execution-and-integrations.md#parked-source-evidence) still apply. Continue normal assessment, monitoring, and backend-operation validation. Accepted obligations survive later shortfalls and uncertainty.

The current service checks eligible registered destinations for the required profile. A failed lookup is retryable without establishing a shortfall. No installed producer supplies backend funding evidence to admission.

## Incoming-rail settlement

The settlement workflow below is a design, not an implemented worker.

Reconcile each incoming Filecoin Pay v1 rail at `(chain_id, rail_id)`. Payments chooses the target epoch and owns settlement intent and actual progress; Transaction management owns the call's execution and revisable outcome.

1. Read applicable outcomes for the rail's outstanding or revised intents and refresh rail/proving evidence if needed. Apply matched receipt evidence idempotently under the rail lock. Retain actual progress and amounts by intent and receipt, not by the requested target.
2. Do not open another settlement while an earlier effect is unresolved. An unknown send is recovered through the same transaction request; an applicable no-op or revert is a known transaction outcome, not unresolved transport. Refresh evidence or defer rather than repeatedly issuing a call that cannot advance the rail.
3. If current evidence supports more settlement, record a new intent and enqueue the exact zero-value `FilecoinPayV1.settleRail(railId, untilEpoch)` call in one transaction. Recheck the current rail state, existing intents and evidence applicability at commit. Partial progress can justify a new intent even when its target epoch is unchanged. The caller wake is keyed to the rail, not the individual receipt.
4. After a fork, stop counting invalidated progress and amounts as current without deleting their evidence. Refresh the rail's canonical progress and reconcile reopened effects, including any later operation already issued. Only Payments can approve a new business target; Transaction management retains the original call and resolves any escaped sender nonce.

Decode logs from the expected payment contract for the expected rail:

| Receipt evidence | Payments interpretation |
| --- | --- |
| `RailSettled` | Record actual `settledUpTo`, gross amount, net payee credit, commission, and network fee. Compare actual progress with the target; successful settlement can be partial. Matching events suffice without an unconditional `getRail`. |
| `RailFinalized` | Record finalization. It can occur with or without `RailSettled` and does not establish historical payment amounts. |
| Success without `RailSettled` | A successful call may be a no-op. Use retained evidence or targeted state reads when needed; do not invent progress or amounts. |
| Revert/no progress | Another actor may have settled this permissionless rail, or the range may be unavailable. Payments decides whether to recheck or defer; Transaction management preserves the requested business target. |

Solidity return values are not receipt data. Read rail/proving state to choose a valid target or resolve ambiguous progress when existing evidence is insufficient; funding and termination decisions may independently require fresh state. Settlement cadence and gas trade-offs remain policy decisions.

Verification scenarios: lost submission response leaves one outstanding intent; duplicate receipt application does not double-count money; partial settlement can advance the rail without meeting the target; a no-op or finalization-only receipt does not invent progress; and a fork that revises an earlier receipt does not authorize another settlement while that effect is unresolved.

## Contract exercise evidence

An isolated Anvil exercise compiled and deployed unmodified Filecoin Pay and used local fixtures for native-token account and rail logic. A positive deposit did not permit an unaffordable rate/lockup increase, and exhausted rate and lockup allowances reverted distinctly. Lazy settlement left stored time unchanged while projected available funds fell; a second rail shortened the shared account horizon. A zero-balance, zero-rate account returned the horizon sentinel, and an active-rail update failed after projected horizon expiry despite a positive deposit.

## Sources

- [FWSS addition/payment callback](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/modules/FWSSAuthorizationModule.sol)
- [FWSS payment update boundary](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/lib/LibStoragePayments.sol)
- [FWSS creation, reserve, and rate operations](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/lib/LibRails.sol)
- [Snapshot-specific price and lockup parameters](https://github.com/FilOzone/filecoin-services/blob/352b6146723759bd565b8f0d3606541ea792bc83/service_contracts/src/lib/PriceListUSDFC.sol)
- [Filecoin Pay funding, allowances, projections, and lockup enforcement](https://github.com/FilOzone/fws-payments/blob/f0a40fe287ecb08c2c20b828bdbadd2437988bba/src/FilecoinPayV1.sol)
