-- name: AcquireLease :one
INSERT INTO fulfillment_leases AS l (scope, generation, lease_until)
VALUES (sqlc.arg(scope), 1, clock_timestamp() + (sqlc.arg(ttl_us)::bigint * interval '1 microsecond'))
ON CONFLICT (scope) DO UPDATE SET generation = l.generation + 1,
    lease_until = clock_timestamp() + (sqlc.arg(ttl_us)::bigint * interval '1 microsecond')
WHERE l.lease_until <= clock_timestamp()
RETURNING generation;

-- name: RenewLease :exec
UPDATE fulfillment_leases
SET lease_until = clock_timestamp() + (sqlc.arg(ttl_us)::bigint * interval '1 microsecond')
WHERE scope = sqlc.arg(scope);

-- name: ReleaseLease :exec
UPDATE fulfillment_leases SET lease_until = '-infinity' WHERE scope = $1;

-- name: LockLease :one
WITH locked AS MATERIALIZED (
    SELECT generation, lease_until FROM fulfillment_leases WHERE scope = sqlc.arg(scope) FOR UPDATE
)
SELECT (generation = sqlc.arg(generation) AND lease_until > clock_timestamp())::boolean AS current_lease FROM locked;

-- name: LoadRecord :one
SELECT revision, value FROM fulfillment_records WHERE scope = $1 AND key = $2;

-- name: ListRecords :many
SELECT key, revision, value FROM fulfillment_records
WHERE scope = sqlc.arg(scope) AND key LIKE sqlc.arg(pattern)::text ESCAPE '!'
ORDER BY key LIMIT sqlc.arg(max_records);

-- name: NextRecord :one
SELECT key, revision, value FROM fulfillment_records
WHERE scope = sqlc.arg(scope) AND key >= sqlc.arg(prefix) AND key > sqlc.arg(after_key)
    AND key LIKE sqlc.arg(pattern)::text ESCAPE '!'
ORDER BY key LIMIT 1;

-- name: InsertRecord :one
INSERT INTO fulfillment_records (scope, key, revision, value)
VALUES ($1, $2, 1, $3) ON CONFLICT (scope, key) DO NOTHING RETURNING revision;

-- name: UpdateRecord :one
UPDATE fulfillment_records SET revision = revision + 1, value = sqlc.arg(value)
WHERE scope = sqlc.arg(scope) AND key = sqlc.arg(key) AND revision = sqlc.arg(expected_revision)
RETURNING revision;
