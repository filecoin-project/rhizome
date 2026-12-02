-- name: RequiredDeployments :many
SELECT chain_id, fwss, client, payee FROM client_admissions
UNION SELECT chain_id, fwss, client, ''::text FROM client_uploads;

-- name: CreateUpload :one
INSERT INTO client_uploads
    (client, chain_id, fwss, provider_id, creation_deadline, max_size, piece_cid, piece_size)
VALUES (sqlc.arg(client), sqlc.arg(chain_id)::bigint, sqlc.arg(fwss)::text, sqlc.arg(provider_id),
        sqlc.arg(creation_deadline), sqlc.arg(max_size)::numeric,
        nullif(sqlc.arg(piece_cid)::text, ''), sqlc.narg(piece_size))
RETURNING *;

-- name: UploadByID :one
SELECT * FROM client_uploads
WHERE client = sqlc.arg(client) AND id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: CreateAdmission :one
INSERT INTO client_admissions
    (client, chain_id, fwss, payer, add_nonce, create_nonce, client_dataset_id, dataset_id,
     client_dataset_ref, binding, entry_count, payee)
VALUES (sqlc.arg(client), sqlc.arg(chain_id)::bigint, sqlc.arg(fwss), sqlc.arg(payer),
        sqlc.arg(add_nonce)::"numeric", sqlc.narg(create_nonce)::"numeric",
        sqlc.arg(client_dataset_id)::"numeric", sqlc.narg(dataset_id)::numeric,
        sqlc.arg(client_dataset_ref), sqlc.arg(binding), sqlc.arg(entry_count), sqlc.arg(payee))
RETURNING id;

-- name: CreateEntries :execrows
INSERT INTO client_entries (admission_id, client, chain_id, fwss, entry_index, upload_id, piece_cid)
SELECT a.id, a.client, a.chain_id, a.fwss, e.n - 1, e.upload_id, e.piece_cid
FROM client_admissions a
CROSS JOIN ROWS FROM (unnest(sqlc.arg(upload_ids)::uuid[]), unnest(sqlc.arg(piece_cids)::bytea[]),
                     unnest(sqlc.arg(provider_ids)::text[]))
    WITH ORDINALITY AS e(upload_id, piece_cid, provider_id, n)
JOIN client_uploads u ON u.id = e.upload_id
WHERE a.id = sqlc.arg(admission_id) AND u.client = a.client
  AND u.chain_id = a.chain_id AND u.fwss = a.fwss
  AND u.provider_id = e.provider_id;

-- name: ReadAdmission :one
SELECT a.id, a.client, a.chain_id, a.fwss, a.payer, a.add_nonce,
       a.create_nonce, a.client_dataset_id, a.dataset_id, a.client_dataset_ref,
       a.binding, a.payee, d.required_profile
FROM client_admissions a JOIN client_datasets d ON d.id = a.client_dataset_ref WHERE a.id = $1;

-- name: StatusAdmission :one
SELECT client, (create_nonce IS NOT NULL)::boolean AS is_create, entry_count, dataset_id
FROM client_admissions WHERE id = sqlc.arg(id)
    AND chain_id = sqlc.arg(chain_id)::bigint AND fwss = sqlc.arg(fwss)::text;

-- name: AdmissionEntries :many
SELECT upload_id::text, piece_cid
FROM client_entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: MembershipForDataset :many
SELECT e.piece_cid, i.admission_id, e.entry_index, a.fwss
FROM client_dataset_creations c
JOIN client_admissions a ON a.client_dataset_ref = c.id
JOIN client_applicable_inclusions i ON i.admission_id = a.id AND i.dataset_id = c.dataset_id
JOIN client_entries e ON e.admission_id = i.admission_id
    AND e.entry_index = CASE WHEN i.piece_range @> sqlc.arg(piece)::numeric
                            THEN (sqlc.arg(piece)::numeric - i.first_piece_id)::integer END
WHERE c.chain_id = sqlc.arg(chain_id)::bigint AND c.id = sqlc.arg(dataset_ref)::uuid
    AND c.dataset_id = sqlc.arg(dataset_id)::numeric
    AND c.creation_block = sqlc.arg(creation_block)::numeric AND c.creation_hash = sqlc.arg(creation_hash)::text
    AND c.creation_tx = sqlc.arg(creation_tx)::text
    AND (a.create_nonce IS NOT NULL OR (i.append_creation_request_id, i.append_creation_block, i.append_creation_hash) =
                                      (c.creation_request_id, c.creation_block, c.creation_hash))
    AND i.piece_range @> sqlc.arg(piece)::numeric
LIMIT 2;
