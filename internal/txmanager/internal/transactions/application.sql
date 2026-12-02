-- name: MarkApplicationDue :exec
UPDATE tx_requests SET apply_due_at = LEAST(apply_due_at, clock_timestamp()) WHERE id = $1;

-- name: DueApplications :many
SELECT id FROM tx_requests
WHERE caller_module = 'proving' AND wake_key = $1 AND apply_due_at <= statement_timestamp()
ORDER BY apply_due_at, id LIMIT 32;

-- name: ConsumeApplication :execrows
UPDATE tx_requests SET apply_due_at = NULL WHERE id = $1 AND apply_due_at <= clock_timestamp();
