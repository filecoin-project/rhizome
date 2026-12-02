-- name: ClientAdmissionBound :one
SELECT EXISTS (
    SELECT 1
    FROM client_admissions a JOIN client_admission_work w ON w.admission_id = a.id
    WHERE a.id = sqlc.arg(admission_id) AND a.transaction_request_id = sqlc.arg(request_id)
        AND a.chain_id = sqlc.arg(chain_id)::bigint AND a.fwss = sqlc.arg(fwss)
        AND w.admission_id = sqlc.arg(wake_key)
)::boolean;

-- name: Enqueue :one
INSERT INTO tx_requests (id, caller_module, caller_scope, caller_operation_id, wake_key, chain_id, fwss, sender, target,
    value, gas_limit, calldata, expected_entry_count, expected_dataset_id)
VALUES (sqlc.arg(id), sqlc.arg(caller_module), sqlc.arg(caller_scope), sqlc.arg(caller_operation_id), sqlc.arg(wake_key),
    sqlc.arg(chain_id)::bigint, sqlc.arg(fwss), sqlc.arg(sender), sqlc.arg(target), sqlc.arg(value)::"numeric",
    sqlc.arg(gas_limit)::numeric, sqlc.arg(calldata), sqlc.arg(expected_entry_count), sqlc.narg(expected_dataset_id)::numeric)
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
    AND expected_dataset_id IS NOT DISTINCT FROM sqlc.narg(expected_dataset_id)::numeric;

-- name: ClaimFWSS :execrows
INSERT INTO tx_fwss_nonce_claims (chain_id, fwss, payer, nonce, owner_module, operation_id, role, authorization_digest)
VALUES (sqlc.arg(chain_id)::bigint, sqlc.arg(fwss), sqlc.arg(payer), sqlc.arg(nonce)::"numeric",
    sqlc.arg(owner_module), sqlc.arg(operation_id), sqlc.arg(role), sqlc.arg(authorization_digest))
ON CONFLICT DO NOTHING;

-- name: FWSSOwner :one
SELECT owner_module, operation_id, role, authorization_digest FROM tx_fwss_nonce_claims
WHERE chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)
    AND payer = sqlc.arg(payer) AND nonce = sqlc.arg(nonce)::"numeric";

-- name: RequiredScopes :many
SELECT DISTINCT chain_id, sender, target, fwss FROM tx_requests;
