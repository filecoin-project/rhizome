-- name: ClientAdmissionBound :one
SELECT EXISTS (
    SELECT 1
    FROM client_admissions a
    WHERE a.id = sqlc.arg(admission_id) AND a.transaction_request_id = sqlc.arg(request_id)
        AND a.chain_id = sqlc.arg(chain_id)::bigint AND a.fwss = sqlc.arg(fwss)
        AND a.client_dataset_ref = sqlc.arg(wake_key)
)::boolean;

-- name: ProofActionBound :one
SELECT EXISTS (
    SELECT 1 FROM proof_actions a
    JOIN proof_dataset_work w ON w.dataset_id = a.dataset_id
    JOIN client_datasets d ON d.id = a.dataset_id
    WHERE a.id = sqlc.arg(id) AND a.dataset_id = sqlc.arg(wake_key)
        AND a.chain_id = sqlc.arg(chain_id)::bigint AND d.fwss = sqlc.arg(fwss)::text
)::boolean;

-- name: Enqueue :one
INSERT INTO tx_requests (id, caller_module, caller_scope, caller_operation_id, wake_key, chain_id, fwss, sender, target,
    value, gas_limit, calldata, expected_entry_count, expected_dataset_id,
    append_creation_request_id, append_creation_block, append_creation_hash, append_client_dataset_id, append_payer, append_payee)
VALUES (sqlc.arg(id), sqlc.arg(caller_module), sqlc.arg(caller_scope), sqlc.arg(caller_operation_id), sqlc.arg(wake_key),
    sqlc.arg(chain_id)::bigint, sqlc.arg(fwss), sqlc.arg(sender), sqlc.arg(target), sqlc.arg(value)::"numeric",
    sqlc.arg(gas_limit)::numeric, sqlc.arg(calldata), sqlc.arg(expected_entry_count), sqlc.narg(expected_dataset_id)::numeric,
    sqlc.narg(append_creation_request_id)::uuid, sqlc.narg(append_creation_block)::numeric, sqlc.narg(append_creation_hash)::text,
    sqlc.narg(append_client_dataset_id)::"numeric", sqlc.narg(append_payer)::text, sqlc.narg(append_payee)::text)
ON CONFLICT (caller_module, caller_operation_id) DO NOTHING RETURNING id;

-- name: MatchEnqueue :one
SELECT id FROM tx_requests
WHERE id = sqlc.arg(id) AND caller_module = sqlc.arg(caller_module)
    AND caller_scope = sqlc.arg(caller_scope)
    AND caller_operation_id = sqlc.arg(caller_operation_id) AND wake_key = sqlc.arg(wake_key)
    AND chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)
    AND sender = sqlc.arg(sender) AND target = sqlc.arg(target) AND value = sqlc.arg(value)::"numeric"
    AND gas_limit = sqlc.arg(gas_limit)::numeric AND calldata = sqlc.arg(calldata)
    AND expected_entry_count = sqlc.arg(expected_entry_count)
    AND expected_dataset_id IS NOT DISTINCT FROM sqlc.narg(expected_dataset_id)::numeric
    AND append_creation_request_id IS NOT DISTINCT FROM sqlc.narg(append_creation_request_id)::uuid
    AND append_creation_block IS NOT DISTINCT FROM sqlc.narg(append_creation_block)::numeric
    AND append_creation_hash IS NOT DISTINCT FROM sqlc.narg(append_creation_hash)::text
    AND append_client_dataset_id IS NOT DISTINCT FROM sqlc.narg(append_client_dataset_id)::"numeric"
    AND append_payer IS NOT DISTINCT FROM sqlc.narg(append_payer)::text
    AND append_payee IS NOT DISTINCT FROM sqlc.narg(append_payee)::text;

-- name: ClaimFWSS :execrows
INSERT INTO tx_fwss_nonce_claims (chain_id, payer, nonce, owner_module, operation_id, role, authorization_digest)
VALUES (sqlc.arg(chain_id)::bigint, sqlc.arg(payer), sqlc.arg(nonce)::"numeric",
    sqlc.arg(owner_module), sqlc.arg(operation_id), sqlc.arg(role), sqlc.arg(authorization_digest))
ON CONFLICT DO NOTHING;

-- name: FWSSOwner :one
SELECT owner_module, operation_id, role, authorization_digest FROM tx_fwss_nonce_claims
WHERE chain_id = sqlc.arg(chain_id)::bigint AND payer = sqlc.arg(payer) AND nonce = sqlc.arg(nonce)::"numeric";

-- name: RequiredScopes :many
SELECT DISTINCT chain_id, sender, target, fwss FROM tx_requests;
