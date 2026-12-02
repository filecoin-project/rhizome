-- name: RequiredDeployments :many
SELECT chain_id, fwss, client, payee FROM client_admissions
UNION SELECT chain_id, fwss, client, ''::text FROM client_uploads;

-- name: CreateUpload :one
INSERT INTO client_uploads
    (client, chain_id, fwss, provider_id, provider_scope, creation_deadline, max_size, piece_cid, piece_size)
VALUES (sqlc.arg(client), sqlc.arg(chain_id)::bigint, sqlc.arg(fwss)::text, sqlc.arg(provider_id),
        sqlc.arg(provider_scope), sqlc.arg(creation_deadline), sqlc.arg(max_size)::numeric,
        nullif(sqlc.arg(piece_cid)::text, ''), sqlc.narg(piece_size))
RETURNING *;

-- name: UploadByID :one
SELECT * FROM client_uploads
WHERE client = sqlc.arg(client) AND id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: AllocateAdmissionIDs :one
SELECT gen_random_uuid()::uuid AS admission_id, gen_random_uuid()::uuid AS transaction_request_id;

-- name: CreateAdmission :exec
INSERT INTO client_admissions
    (id, transaction_request_id, client, chain_id, fwss, payer, add_nonce, create_nonce, client_dataset_id, dataset_id,
     binding, entry_count, payee)
VALUES (sqlc.arg(id), sqlc.arg(transaction_request_id), sqlc.arg(client),
        sqlc.arg(chain_id)::bigint, sqlc.arg(fwss), sqlc.arg(payer),
        sqlc.arg(add_nonce)::"numeric", sqlc.narg(create_nonce)::"numeric",
        sqlc.arg(client_dataset_id)::"numeric", sqlc.narg(dataset_id)::numeric,
        sqlc.arg(binding), sqlc.arg(entry_count), sqlc.arg(payee));

-- name: CreateEntries :execrows
INSERT INTO client_entries (admission_id, client, chain_id, fwss, entry_index, upload_id, piece_cid)
SELECT a.id, a.client, a.chain_id, a.fwss, e.n - 1, e.upload_id, e.piece_cid
FROM client_admissions a
CROSS JOIN ROWS FROM (unnest(sqlc.arg(upload_ids)::uuid[]), unnest(sqlc.arg(piece_cids)::text[]),
                     unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(provider_scopes)::text[]))
    WITH ORDINALITY AS e(upload_id, piece_cid, provider_id, provider_scope, n)
JOIN client_uploads u ON u.id = e.upload_id
WHERE a.id = sqlc.arg(admission_id) AND u.client = a.client
  AND u.chain_id = a.chain_id AND u.fwss = a.fwss
  AND u.provider_id = e.provider_id AND u.provider_scope = e.provider_scope;

-- name: ReadAdmission :one
SELECT id, transaction_request_id, client, chain_id, fwss, payer, add_nonce,
       create_nonce, client_dataset_id, dataset_id, binding, payee
FROM client_admissions WHERE id = $1;

-- name: AdmissionRequestID :one
SELECT transaction_request_id FROM client_admissions WHERE id = $1;

-- name: StatusAdmission :one
SELECT client, (create_nonce IS NOT NULL)::boolean AS is_create, entry_count, dataset_id
FROM client_admissions WHERE id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: AdmissionEntries :many
SELECT upload_id::text, piece_cid
FROM client_entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: EntryPieces :many
SELECT piece_cid FROM client_entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: RegisterOutcomeWake :exec
INSERT INTO client_admission_work (admission_id) VALUES ($1);

-- name: WakeOutcome :execrows
UPDATE client_admission_work SET due_at = least(due_at, clock_timestamp()) WHERE admission_id = $1;

-- name: DueOutcomes :many
SELECT w.admission_id, w.due_at, a.chain_id
FROM client_admission_work w JOIN client_admissions a ON a.id = w.admission_id
WHERE w.due_at <= statement_timestamp()
    AND (w.due_at, w.admission_id) > (sqlc.arg(after_due)::timestamptz, sqlc.arg(after_id)::uuid)
ORDER BY w.due_at, w.admission_id LIMIT 32;

-- name: ConsumeOutcomeWake :execrows
UPDATE client_admission_work SET due_at = NULL
WHERE admission_id = $1 AND due_at <= clock_timestamp();

-- name: LockAdmission :one
SELECT transaction_request_id, applied_outcome_revision, current_inclusion_revision, failed, entry_count,
       dataset_id
FROM client_admissions WHERE id = $1 FOR UPDATE;

-- name: InsertInclusion :execrows
INSERT INTO client_inclusions (admission_id, inclusion_revision, chain_id, dataset_id, block_hash, first_piece_id, entry_count)
SELECT id, sqlc.arg(inclusion_revision)::bigint, chain_id, sqlc.arg(dataset_id)::numeric, sqlc.arg(block_hash)::text,
       sqlc.arg(first_piece_id)::numeric, entry_count
FROM client_admissions WHERE id = sqlc.arg(admission_id) AND entry_count = sqlc.arg(entry_count)::integer;

-- name: ApplyOutcome :exec
UPDATE client_admissions SET applied_outcome_revision = sqlc.arg(outcome_revision), failed = sqlc.arg(failed),
    current_inclusion_revision = sqlc.narg(inclusion_revision)
WHERE id = sqlc.arg(id);

-- name: Membership :many
SELECT e.piece_cid, i.admission_id, e.entry_index, i.inclusion_revision, a.fwss
FROM client_inclusions i
JOIN client_admissions a ON a.id = i.admission_id AND a.current_inclusion_revision = i.inclusion_revision
JOIN tx_requests t ON t.id = a.transaction_request_id AND t.inclusion_revision = i.inclusion_revision
JOIN chain_reconciliation_basis b ON b.chain_id = i.chain_id AND b.branch = t.validated_branch
JOIN client_entries e ON e.admission_id = i.admission_id
    AND e.entry_index = CASE WHEN i.piece_range @> sqlc.arg(piece)::numeric
                            THEN (sqlc.arg(piece)::numeric - i.first_piece_id)::integer END
WHERE numrange(i.chain_id::numeric, i.chain_id::numeric, '[]') @> sqlc.arg(chain_id)::bigint::numeric
    AND numrange(i.dataset_id, i.dataset_id, '[]') @> sqlc.arg(dataset)::numeric
    AND i.piece_range @> sqlc.arg(piece)::numeric
LIMIT 2;

-- name: NextProvingDataset :one
SELECT i.dataset_id FROM client_inclusions i
JOIN client_admissions a ON a.id = i.admission_id AND a.current_inclusion_revision = i.inclusion_revision
JOIN tx_requests t ON t.id = a.transaction_request_id AND t.inclusion_revision = i.inclusion_revision
JOIN chain_reconciliation_basis b ON b.chain_id = i.chain_id AND b.branch = t.validated_branch
WHERE i.chain_id = sqlc.arg(chain_id)::bigint AND a.fwss = sqlc.arg(fwss)::text
  AND i.dataset_id > sqlc.arg(after_dataset)::numeric
ORDER BY i.dataset_id LIMIT 1;
