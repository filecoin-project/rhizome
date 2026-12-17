# Synapse: appending immediately after dataset creation

Status: proposal for Synapse review.

When Synapse confirms on-chain that a dataset was created, it knows the assigned dataset ID. If Synapse appends immediately, the provider may not yet see that creation and can reject the append even though creation succeeded. [Rhizome's SDK transaction-waiting contract](../design/execution-and-integrations.md#sdk-transaction-waiting) describes this gap.

Synapse should handle this brief window when it has just confirmed creation of the target dataset. Leave the recovery approach to Synapse: it could retry the same prepared append for a short, bounded period, or, where the provider already exposes creation status, check the transaction status at the original `Location` returned for creation and retry once the provider sees the matching dataset.

An arbitrary missing-dataset error is not grounds for retry. Reuse the prepared append without signing it again or submitting another creation. This feedback does not ask providers to add a status endpoint.
