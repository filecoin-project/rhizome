-- name: RequiredDeployments :many
SELECT a.chain_id, n.fwss, a.client, d.payee
FROM client_admissions a
JOIN client_datasets d ON (d.id, d.chain_id) = (a.client_dataset_ref, a.chain_id)
JOIN chain_networks n ON n.chain_id = a.chain_id
UNION
SELECT u.chain_id, n.fwss, u.client, ''::text
FROM client_uploads u JOIN chain_networks n ON n.chain_id = u.chain_id;

-- name: CreateUpload :one
INSERT INTO client_uploads
    (client, chain_id, provider_id, creation_deadline, max_size, piece_cid, piece_size)
SELECT sqlc.arg(client)::text, n.chain_id, sqlc.arg(provider_id)::text,
       sqlc.arg(creation_deadline)::timestamptz, sqlc.arg(max_size)::numeric,
       nullif(sqlc.arg(piece_cid)::text, ''), sqlc.narg(piece_size)::bigint
FROM chain_networks n
WHERE n.chain_id = sqlc.arg(chain_id)::bigint AND n.fwss = sqlc.arg(fwss)::text
RETURNING id, client, chain_id, provider_id, creation_deadline, max_size, piece_cid, piece_size;

-- name: UploadByID :one
SELECT u.id, u.client, u.chain_id, u.provider_id, u.creation_deadline, u.max_size, u.piece_cid, u.piece_size
FROM client_uploads u JOIN chain_networks n ON n.chain_id = u.chain_id
WHERE u.client = sqlc.arg(client) AND u.id = sqlc.arg(id)
    AND u.chain_id = sqlc.arg(chain_id)::bigint AND n.fwss = sqlc.arg(fwss)::text;

-- name: CreateAdmission :one
INSERT INTO client_admissions
    (client, chain_id, add_nonce, create_nonce, client_dataset_ref, binding)
SELECT sqlc.arg(client)::text, d.chain_id, sqlc.arg(add_nonce)::"numeric", sqlc.narg(create_nonce)::"numeric",
       d.id, sqlc.arg(binding)::bytea
FROM client_datasets d
WHERE d.id = sqlc.arg(client_dataset_ref)::uuid AND d.chain_id = sqlc.arg(chain_id)::bigint
  AND (sqlc.narg(create_nonce)::"numeric" IS NULL OR
       (sqlc.narg(create_nonce)::"numeric" = d.client_dataset_id
        AND sqlc.narg(create_nonce)::"numeric" <> sqlc.arg(add_nonce)::"numeric"))
RETURNING id;

-- name: CreateEntries :execrows
INSERT INTO client_entries (admission_id, client, chain_id, entry_index, upload_id, piece_cid)
SELECT a.id, a.client, a.chain_id, e.n - 1, e.upload_id, e.piece_cid
FROM client_admissions a
CROSS JOIN ROWS FROM (unnest(sqlc.arg(upload_ids)::uuid[]), unnest(sqlc.arg(piece_cids)::bytea[]),
                     unnest(sqlc.arg(provider_ids)::text[]))
    WITH ORDINALITY AS e(upload_id, piece_cid, provider_id, n)
JOIN client_uploads u ON u.id = e.upload_id
WHERE a.id = sqlc.arg(admission_id) AND u.client = a.client
  AND u.chain_id = a.chain_id
  AND u.provider_id = e.provider_id;

-- name: ReadAdmissionReplay :one
SELECT a.client, n.fwss, d.client_dataset_id, t.expected_dataset_id AS dataset_id,
       a.client_dataset_ref, a.binding, coalesce(s.signed_hash, '')::text AS first_hash
FROM client_admissions a
JOIN client_datasets d ON (d.id, d.chain_id) = (a.client_dataset_ref, a.chain_id)
JOIN chain_networks n ON n.chain_id = a.chain_id
JOIN tx_requests t ON (t.id, t.chain_id) = (a.id, a.chain_id)
LEFT JOIN tx_attempts s ON s.request_id = t.id AND s.attempt_number = 1
WHERE a.id = $1;

-- name: ReadAdmissionForConflict :one
SELECT a.client, a.chain_id, n.fwss, d.payer, d.payee, a.add_nonce, a.create_nonce, d.client_dataset_id,
       t.expected_dataset_id AS dataset_id, a.client_dataset_ref, a.binding, t.target, t.value,
       coalesce(s.signed_hash, '')::text AS first_hash
FROM client_admissions a
JOIN client_datasets d ON (d.id, d.chain_id) = (a.client_dataset_ref, a.chain_id)
JOIN chain_networks n ON n.chain_id = a.chain_id
JOIN tx_requests t ON (t.id, t.chain_id) = (a.id, a.chain_id)
LEFT JOIN tx_attempts s ON s.request_id = t.id AND s.attempt_number = 1
WHERE a.id = $1;

-- name: StatusAdmission :one
SELECT a.id, a.client, (a.create_nonce IS NOT NULL)::boolean AS is_create,
       t.expected_entry_count AS entry_count, t.expected_dataset_id AS dataset_id
FROM tx_attempts s
JOIN tx_requests t ON (t.id, t.chain_id) = (s.request_id, s.chain_id)
JOIN client_admissions a ON (a.id, a.chain_id) = (t.id, t.chain_id)
JOIN chain_networks n ON n.chain_id = s.chain_id
WHERE s.signed_hash = sqlc.arg(hash)::text AND t.caller_module = 'client'
    AND s.chain_id = sqlc.arg(chain_id)::bigint AND n.fwss = sqlc.arg(fwss)::text;

-- name: AdmissionPieces :many
SELECT piece_cid FROM client_entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: MembershipForDataset :many
SELECT e.piece_cid, i.admission_id, e.entry_index, n.fwss
FROM client_dataset_creations c
JOIN chain_networks n ON n.chain_id = c.chain_id
JOIN client_admissions a ON a.client_dataset_ref = c.id
JOIN LATERAL (
    SELECT i.admission_id, CASE WHEN i.piece_range @> sqlc.arg(piece)::numeric
                               THEN (sqlc.arg(piece)::numeric - i.first_piece_id)::integer END AS entry_index
    FROM client_applicable_inclusions i
    WHERE i.admission_id = a.id AND i.dataset_id = c.dataset_id
      AND (a.create_nonce IS NOT NULL OR (i.append_creation_request_id, i.append_creation_block, i.append_creation_hash) =
                                        (c.creation_request_id, c.creation_block, c.creation_hash))
      AND i.piece_range @> sqlc.arg(piece)::numeric
    -- Keep the receipt lookup keyed by each selected admission, rather than
    -- letting the planner scan assignments for unrelated datasets.
    OFFSET 0
) i ON true
JOIN client_entries e ON (e.admission_id, e.entry_index) = (i.admission_id, i.entry_index)
WHERE c.chain_id = sqlc.arg(chain_id)::bigint AND c.id = sqlc.arg(dataset_ref)::uuid
    AND c.dataset_id = sqlc.arg(dataset_id)::numeric
    AND c.creation_block = sqlc.arg(creation_block)::numeric AND c.creation_hash = sqlc.arg(creation_hash)::text
    AND c.creation_tx = sqlc.arg(creation_tx)::text
LIMIT 2;
