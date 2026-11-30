-- name: EnsureLane :exec
INSERT INTO senders (chain_id, sender)
VALUES (sqlc.arg(chain_id)::text::numeric, sqlc.arg(sender)) ON CONFLICT DO NOTHING;

-- name: LockLane :one
-- NO KEY UPDATE permits other work to reference this lane while it is held.
SELECT next_nonce AS nonce_floor, holder_kind, holder_id
FROM senders WHERE chain_id = sqlc.arg(chain_id)::text::numeric AND sender = sqlc.arg(sender)
FOR NO KEY UPDATE;

-- name: ReserveLane :exec
UPDATE senders SET holder_kind = sqlc.arg(holder_kind), holder_id = sqlc.arg(holder_id)
WHERE chain_id = sqlc.arg(chain_id)::text::numeric AND sender = sqlc.arg(sender);

-- name: ConsumeLane :exec
UPDATE senders SET next_nonce = greatest(next_nonce, sqlc.arg(nonce)::numeric + 1),
    holder_kind = NULL, holder_id = NULL
WHERE chain_id = sqlc.arg(chain_id)::text::numeric AND sender = sqlc.arg(sender);

-- name: ReleaseLane :exec
UPDATE senders SET holder_kind = NULL, holder_id = NULL
WHERE chain_id = sqlc.arg(chain_id)::text::numeric AND sender = sqlc.arg(sender);
