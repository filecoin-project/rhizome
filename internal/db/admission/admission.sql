-- name: CreateUpload :one
INSERT INTO uploads (client, idempotency_key, provider_id, service_url, retrieval_url, piece_cid, piece_size)
VALUES (sqlc.arg(client), nullif(sqlc.arg(idempotency_key)::text, ''), sqlc.arg(provider_id),
        sqlc.arg(service_url), sqlc.arg(retrieval_url), nullif(sqlc.arg(piece_cid)::text, ''), sqlc.narg(piece_size))
ON CONFLICT (client, idempotency_key) DO NOTHING
RETURNING *;

-- name: UploadByKey :one
SELECT * FROM uploads WHERE client = sqlc.arg(client) AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: UploadByID :one
SELECT * FROM uploads WHERE client = sqlc.arg(client) AND id = sqlc.arg(id);

-- name: CreateAdmission :one
INSERT INTO admissions
    (client, client_dataset_id, routed_dataset_id, binding, entry_count, chain_id, sender, target,
     value, gas_limit, calldata, preflight_block_hash, preflight_block_number)
VALUES (sqlc.arg(client), sqlc.arg(client_dataset_id)::text::numeric, nullif(sqlc.arg(routed_dataset_id)::text, '')::numeric,
        sqlc.arg(binding), sqlc.arg(entry_count), sqlc.arg(chain_id)::text::numeric, sqlc.arg(sender), sqlc.arg(target),
        sqlc.arg(value)::text::numeric, sqlc.arg(gas_limit)::numeric, sqlc.arg(calldata),
        sqlc.arg(preflight_block_hash), sqlc.arg(preflight_block_number)::numeric)
RETURNING id;

-- name: CreateEntries :exec
INSERT INTO entries (admission_id, client, entry_index, upload_id, piece_cid)
SELECT sqlc.arg(admission_id)::uuid, sqlc.arg(client)::text, n - 1, upload_id, piece_cid
FROM ROWS FROM (unnest(sqlc.arg(upload_ids)::uuid[]), unnest(sqlc.arg(piece_cids)::text[]))
WITH ORDINALITY AS e(upload_id, piece_cid, n);

-- name: ClaimNonces :execrows
INSERT INTO fwss_nonce_claims (chain_id, fwss, payer, nonce, admission_id, role)
SELECT sqlc.arg(chain_id)::text::numeric, sqlc.arg(fwss)::text, sqlc.arg(payer)::text, n.nonce,
       sqlc.arg(admission_id)::uuid, n.role
FROM (VALUES (sqlc.arg(add_nonce)::text::numeric, 'add'),
             (nullif(sqlc.arg(create_nonce)::text, '')::numeric, 'create')) AS n(nonce, role)
WHERE n.nonce IS NOT NULL ORDER BY n.nonce
ON CONFLICT (chain_id, fwss, payer, nonce) DO NOTHING;

-- name: FirstHash :one
SELECT coalesce(signed_hash, '')::text AS hash FROM admissions WHERE id = $1;

-- name: StatusByHash :one
SELECT a.client, a.signed_hash, (c.admission_id IS NOT NULL)::boolean AS is_create,
       coalesce(a.routed_dataset_id::text, '')::text AS routed_dataset_id, a.entry_count,
       r.success, coalesce(r.dataset_id::text, '')::text AS dataset_id, r.piece_ids
FROM admissions AS a
LEFT JOIN fwss_nonce_claims AS c ON c.admission_id = a.id AND c.role = 'create'
LEFT JOIN receipts AS r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
WHERE a.signed_hash = sqlc.arg(hash)::text;

-- name: ReadAdmission :one
SELECT a.id, a.client, a.client_dataset_id::text AS client_dataset_id, coalesce(a.routed_dataset_id::text, '')::text AS routed_dataset_id,
       a.binding, a.chain_id::text AS chain_id, a.sender, a.target, a.value::text AS value, a.gas_limit, a.calldata,
       a.preflight_block_hash, a.preflight_block_number, a.state, a.signed_hash, a.signed_bytes,
       n.fwss, n.payer, n.nonce::text AS add_nonce, coalesce(c.nonce::text, '')::text AS create_nonce,
       r.block_hash, r.block_number, r.success,
       coalesce(r.dataset_id::text, '')::text AS dataset_id, r.piece_ids, r.raw
FROM admissions AS a
JOIN fwss_nonce_claims AS n ON n.admission_id = a.id AND n.role = 'add'
LEFT JOIN fwss_nonce_claims AS c ON c.admission_id = a.id AND c.role = 'create'
LEFT JOIN receipts AS r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
WHERE a.id = coalesce(sqlc.narg(id)::uuid, (
    SELECT admission_id FROM fwss_nonce_claims
    WHERE chain_id = nullif(sqlc.arg(chain_id)::text, '')::numeric AND fwss = sqlc.arg(fwss)::text
      AND payer = sqlc.arg(payer)::text AND nonce = nullif(sqlc.arg(nonce)::text, '')::numeric
));

-- name: AdmissionEntries :many
SELECT upload_id::text, piece_cid FROM entries WHERE admission_id = $1 ORDER BY entry_index;

-- name: Membership :one
SELECT e.piece_cid, u.provider_id, u.service_url, u.retrieval_url
FROM admissions a
JOIN receipts r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
JOIN entries e ON e.admission_id = a.id
JOIN uploads u ON u.id = e.upload_id
WHERE r.success AND r.dataset_id = sqlc.arg(dataset)::numeric AND r.piece_ids[e.entry_index + 1] = (sqlc.arg(piece)::numeric)::text
ORDER BY a.id LIMIT 1;

-- name: NextProvingDataset :one
SELECT r.dataset_id FROM admissions a
JOIN receipts r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
WHERE r.success AND r.dataset_id > sqlc.arg(after_dataset)::numeric
  AND EXISTS (SELECT 1 FROM entries e JOIN uploads u ON u.id = e.upload_id
              WHERE e.admission_id = a.id AND u.provider_id = sqlc.arg(provider_id)::text)
ORDER BY r.dataset_id LIMIT 1;

-- name: NextSourcePiece :one
SELECT e.piece_cid FROM entries e
JOIN uploads u ON u.id = e.upload_id
JOIN admissions a ON a.id = e.admission_id
WHERE u.provider_id = sqlc.arg(provider_id) AND e.piece_cid > sqlc.arg(after_piece) AND a.state <> 'reverted'
ORDER BY e.piece_cid LIMIT 1;
