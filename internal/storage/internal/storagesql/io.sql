-- name: ClaimIO :one
WITH next AS (
    SELECT id FROM storage_io WHERE format = 1 AND claim_at <= statement_timestamp()
    ORDER BY claim_at, id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE storage_io AS w SET generation = generation + 1,
    lease_until = clock_timestamp() + sqlc.arg(lease_ms)::bigint * interval '1 millisecond',
    due_at = CASE WHEN due_at > statement_timestamp() THEN due_at END
FROM next WHERE w.id = next.id RETURNING w.id::text AS id, w.kind, w.generation;

-- name: QueueIO :exec
INSERT INTO storage_io (id, kind) VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(kind));

-- name: LockIOGeneration :one
SELECT generation FROM storage_io WHERE id = sqlc.arg(id)::text::uuid FOR UPDATE;

-- name: IOLive :one
SELECT coalesce(lease_until > clock_timestamp(), false)::boolean AS live
FROM storage_io WHERE id = sqlc.arg(id)::text::uuid;

-- name: FinishIO :exec
UPDATE storage_io SET lease_until = NULL,
    due_at = LEAST(due_at, CASE WHEN sqlc.arg(delay_ms)::bigint >= 0 THEN clock_timestamp() + sqlc.arg(delay_ms)::bigint * interval '1 millisecond' END)
WHERE id = sqlc.arg(id)::text::uuid;

-- name: NewID :one
SELECT gen_random_uuid()::text AS id;
