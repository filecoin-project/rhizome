-- name: CreateUpload :one
INSERT INTO client_uploads (client, chain_id, fwss, provider_id, service_url, retrieval_url,
                            creation_url, creation_deadline, max_size, piece_cid, piece_size)
VALUES (sqlc.arg(client), sqlc.arg(chain_id)::text::bigint, sqlc.arg(fwss)::text,
        sqlc.arg(provider_id), sqlc.arg(service_url), sqlc.arg(retrieval_url),
        sqlc.arg(creation_url), sqlc.arg(creation_deadline), sqlc.arg(max_size)::numeric,
        nullif(sqlc.arg(piece_cid)::text, ''), sqlc.narg(piece_size))
RETURNING *;

-- name: UploadByID :one
SELECT * FROM client_uploads WHERE client = sqlc.arg(client) AND id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::text::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: AllocateAdmissionIDs :one
SELECT gen_random_uuid()::uuid AS admission_id, gen_random_uuid()::uuid AS transaction_request_id;

-- name: CreateAdmission :exec
INSERT INTO client_admissions
    (id, transaction_request_id, client, chain_id, fwss, payer, add_nonce, create_nonce, client_dataset_id, dataset_id,
     binding, entry_count, preflight_block_hash, preflight_block_number, backend_funding, backend_capacity, payee)
VALUES (sqlc.arg(id), sqlc.arg(transaction_request_id), sqlc.arg(client),
        sqlc.arg(chain_id)::text::bigint, sqlc.arg(fwss), sqlc.arg(payer),
        sqlc.arg(add_nonce)::text::numeric, nullif(sqlc.arg(create_nonce)::text, '')::numeric,
        sqlc.arg(client_dataset_id)::text::numeric, nullif(sqlc.arg(dataset_id)::text, '')::numeric,
        sqlc.arg(binding), sqlc.arg(entry_count), sqlc.arg(preflight_block_hash),
        sqlc.arg(preflight_block_number)::numeric, sqlc.arg(backend_funding), sqlc.arg(backend_capacity), sqlc.arg(payee));

-- name: CreateEntries :execrows
INSERT INTO client_entries (admission_id, client, chain_id, fwss, entry_index, upload_id, piece_cid, observed_at, retained_until, witness_ready)
SELECT a.id, a.client, a.chain_id, a.fwss, e.n - 1, e.upload_id, e.piece_cid, e.observed_at, e.retained_until, true
FROM client_admissions a
CROSS JOIN ROWS FROM (unnest(sqlc.arg(upload_ids)::uuid[]), unnest(sqlc.arg(piece_cids)::text[]),
                      unnest(sqlc.arg(observed_times)::timestamptz[]), unnest(sqlc.arg(retention_times)::timestamptz[]))
    WITH ORDINALITY AS e(upload_id, piece_cid, observed_at, retained_until, n)
JOIN client_uploads u ON u.id = e.upload_id
WHERE a.id = sqlc.arg(admission_id) AND u.client = a.client
  AND u.chain_id = a.chain_id AND u.fwss = a.fwss;

-- name: ReadAdmission :one
SELECT id, transaction_request_id, client, chain_id::text AS chain_id, fwss, payer, add_nonce::text AS add_nonce,
       coalesce(create_nonce::text, '')::text AS create_nonce, client_dataset_id::text AS client_dataset_id,
       coalesce(dataset_id::text, '')::text AS dataset_id, binding, preflight_block_hash, preflight_block_number,
       backend_funding, backend_capacity, payee
FROM client_admissions WHERE id = $1;

-- name: AdmissionRequestID :one
SELECT transaction_request_id FROM client_admissions WHERE id = $1;

-- name: StatusAdmission :one
SELECT client, (create_nonce IS NOT NULL)::boolean AS is_create, entry_count, coalesce(dataset_id::text, '')::text AS dataset_id
FROM client_admissions WHERE id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::text::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: AdmissionEntries :many
SELECT upload_id::text, piece_cid, observed_at, retained_until, witness_ready
FROM client_entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: AdmissionSources :many
SELECT e.entry_index, e.piece_cid, e.observed_at, e.retained_until, e.service_requested, u.provider_id, u.retrieval_url
FROM client_entries e JOIN client_uploads u ON u.id = e.upload_id
WHERE e.admission_id = $1 ORDER BY e.entry_index;

-- name: RegisterOutcomeWake :exec
INSERT INTO client_admission_work (admission_id) VALUES ($1);

-- name: WakeOutcome :execrows
UPDATE client_admission_work SET due_at = least(due_at, clock_timestamp()) WHERE admission_id = $1;

-- name: DueOutcomes :many
SELECT w.admission_id, w.due_at, a.chain_id::text AS chain_id
FROM client_admission_work w JOIN client_admissions a ON a.id = w.admission_id
WHERE w.due_at <= statement_timestamp()
    AND (w.due_at, w.admission_id) > (sqlc.arg(after_due)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY w.due_at, w.admission_id LIMIT 32;

-- name: ConsumeOutcomeWake :execrows
UPDATE client_admission_work SET due_at = NULL
WHERE admission_id = $1 AND due_at <= clock_timestamp();

-- name: CheckOutcomeWake :one
SELECT (due_at IS NOT NULL AND due_at <= clock_timestamp())::boolean
FROM client_admission_work WHERE admission_id = $1 FOR UPDATE;

-- name: LockAdmission :one
SELECT transaction_request_id, applied_outcome_revision, current_inclusion_revision, failed, entry_count,
       coalesce(dataset_id::text, '')::text AS dataset_id
FROM client_admissions WHERE id = $1 FOR UPDATE;

-- name: RemoveMemberships :exec
DELETE FROM client_memberships WHERE admission_id = $1;

-- name: ClearInclusion :exec
UPDATE client_admissions SET current_inclusion_revision = NULL WHERE id = $1;

-- name: InsertInclusion :exec
INSERT INTO client_inclusions (admission_id, inclusion_revision, dataset_id, block_hash)
VALUES (sqlc.arg(admission_id), sqlc.arg(inclusion_revision), sqlc.arg(dataset_id)::text::numeric, sqlc.arg(block_hash));

-- name: InstallMemberships :exec
INSERT INTO client_memberships (chain_id, dataset_id, piece_id, admission_id, entry_index, inclusion_revision)
SELECT a.chain_id, i.dataset_id, p.piece_id::numeric, a.id, p.n - 1, i.inclusion_revision
FROM client_admissions a JOIN client_inclusions i ON i.admission_id = a.id
CROSS JOIN unnest(sqlc.arg(piece_ids)::text[]) WITH ORDINALITY AS p(piece_id, n)
WHERE a.id = sqlc.arg(admission_id) AND i.inclusion_revision = sqlc.arg(inclusion_revision);

-- name: ApplyOutcome :exec
UPDATE client_admissions SET applied_outcome_revision = sqlc.arg(outcome_revision), failed = sqlc.arg(failed),
    current_inclusion_revision = sqlc.narg(inclusion_revision)
WHERE id = sqlc.arg(id);

-- name: Membership :one
SELECT e.piece_cid, u.provider_id, u.service_url, u.retrieval_url, u.creation_url
FROM client_memberships m
JOIN client_entries e ON e.admission_id = m.admission_id AND e.entry_index = m.entry_index
JOIN client_uploads u ON u.id = e.upload_id
WHERE m.chain_id = sqlc.arg(chain_id)::text::bigint
    AND m.dataset_id = sqlc.arg(dataset)::numeric AND m.piece_id = sqlc.arg(piece)::numeric;

-- name: NextProvingDataset :one
SELECT m.dataset_id FROM client_memberships m
JOIN client_admissions a ON a.id = m.admission_id
WHERE m.chain_id = sqlc.arg(chain_id)::text::bigint AND a.fwss = sqlc.arg(fwss)::text
  AND m.dataset_id > sqlc.arg(after_dataset)::numeric
ORDER BY m.dataset_id LIMIT 1;
