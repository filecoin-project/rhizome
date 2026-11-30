package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type SignedTx struct {
	Hash string
	Raw  []byte
}

type Receipt struct {
	BlockHash   string
	BlockNumber uint64
	Success     bool
	DatasetID   string
	PieceIDs    []string
	Raw         []byte
}

type Claim struct {
	Admission
	Generation  int64
	SenderNonce *uint64
}

// ClaimDue claims one supported item. Eligibility and lease expiry use the
// database clock, so instances need not share a synchronized local clock.
func (s *Store) ClaimDue(ctx context.Context, lease time.Duration) (Claim, error) {
	if lease < time.Microsecond {
		return Claim{}, fmt.Errorf("%w: lease must be at least one microsecond", ErrInvalid)
	}
	var c Claim
	err := s.begin(ctx, func(tx pgx.Tx) error {
		var id pgtype.UUID
		var nonce *string
		err := tx.QueryRow(ctx, `WITH due AS (
			SELECT id FROM rhizome_admissions
			WHERE format = 1 AND claim_at <= statement_timestamp()
			ORDER BY claim_at, created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE rhizome_admissions AS a SET generation = a.generation + 1,
			lease_until = clock_timestamp() + ($1::bigint * interval '1 microsecond'),
			due_at = CASE WHEN a.due_at > statement_timestamp() THEN a.due_at END
		FROM due WHERE a.id = due.id
		RETURNING a.id, a.generation, a.sender_nonce::text`, lease.Microseconds()).Scan(&id, &c.Generation, &nonce)
		if err != nil {
			return notFound(err)
		}
		if nonce != nil {
			n, err := strconv.ParseUint(*nonce, 10, 64)
			if err != nil {
				return fmt.Errorf("read assigned sender nonce: %w", err)
			}
			c.SenderNonce = &n
		}
		c.Admission, err = readAdmission(ctx, tx, `WHERE a.id = $1`, id)
		return err
	})
	return c, err
}

// OldestDue measures currently claimable unresolved work. Periodic receipt
// revalidation of included transactions is deliberately excluded.
func (s *Store) OldestDue(ctx context.Context) (time.Duration, error) {
	var due, now time.Time
	err := s.pool.QueryRow(ctx, `SELECT claim_at, statement_timestamp() FROM rhizome_admissions
		WHERE format = 1 AND receipt_block_hash IS NULL AND claim_at <= statement_timestamp()
		ORDER BY claim_at LIMIT 1`).Scan(&due, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return now.Sub(due), nil
}

// ReserveNonce uses a pre-observed next chain nonce. Never abandon a reservation
// because a worker disappeared or submission had an ambiguous result. The
// configured sender must not be used by another signer outside this store.
func (s *Store) ReserveNonce(ctx context.Context, c Claim, chainNext uint64) (uint64, error) {
	var nonce uint64
	err := s.withClaim(ctx, c, true, func(tx pgx.Tx, w lockedWork) error {
		if w.nonce != nil {
			// Including a transaction retires its reservation, not its assignment.
			// Orphaned signed transactions must keep the original nonce.
			n, err := strconv.ParseUint(*w.nonce, 10, 64)
			nonce = n
			return err
		}
		if err := CheckAdmissionReservation(ctx, tx, w.chainID, w.sender); err != nil {
			return err
		}
		var err error
		nonce, err = NextSenderNonce(chainNext, w.nextNonce)
		if err == ErrSenderNonceExhausted {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE rhizome_admissions SET sender_nonce = $2::text::numeric, reserved = true
			WHERE id = $1`, w.id, strconv.FormatUint(nonce, 10))
		if err == nil {
			return nil
		}
		// Fulfillment adds this guard to the v1 admission schema. Match only
		// its error so a plain v1 schema still works without the proof column.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "40001" && pgErr.Message == "sender has an outstanding proof reservation" {
			return ErrSenderBusy
		}
		return err
	})
	return nonce, err
}

// CheckAdmissionReservation checks the admission side of the sender lane.
// Call after locking the sender, in a fresh statement that sees any
// reservation committed while waiting for the lock.
func CheckAdmissionReservation(ctx context.Context, tx pgx.Tx, chainID, sender string) error {
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rhizome_admissions
		WHERE chain_id = $1::text::numeric AND sender = $2 AND reserved)`, chainID, sender).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return ErrSenderBusy
	}
	return nil
}

// ErrSenderNonceExhausted means assigning the next nonce would overflow the lane.
var ErrSenderNonceExhausted = errors.New("sender nonce exhausted")

// NextSenderNonce selects a fresh nonce, guarding against stale chain reads.
// Existing assignments must bypass it so they can be replayed exactly.
func NextSenderNonce(chainNext uint64, floor *string) (uint64, error) {
	if floor != nil {
		n, err := strconv.ParseUint(*floor, 10, 64)
		if err != nil {
			return chainNext, fmt.Errorf("read sender nonce floor: %w", err)
		}
		chainNext = max(chainNext, n)
	}
	if chainNext == math.MaxUint64 {
		return chainNext, ErrSenderNonceExhausted
	}
	return chainNext, nil
}

// SaveSigned persists the first signed bytes and hash before external submission.
// It is idempotent for the same bytes and never overwrites them.
func (s *Store) SaveSigned(ctx context.Context, c Claim, signed SignedTx) error {
	hash, err := hexWord(signed.Hash, 64)
	if err != nil {
		return err
	}
	if len(signed.Raw) == 0 {
		return fmt.Errorf("%w: empty signed transaction", ErrInvalid)
	}
	return s.withClaim(ctx, c, false, func(tx pgx.Tx, w lockedWork) error {
		if w.nonce == nil {
			return fmt.Errorf("%w: cannot sign before assigning a sender nonce", ErrInvalid)
		}
		if w.signedHash != nil {
			var same bool
			if err := tx.QueryRow(ctx, `SELECT signed_hash = $2 AND signed_bytes = $3 FROM rhizome_admissions WHERE id = $1`,
				w.id, hash, signed.Raw).Scan(&same); err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET signed_hash = $2, signed_bytes = $3, state = 'signed'
			WHERE id = $1`, w.id, hash, signed.Raw)
		return err
	})
}

func (s *Store) Renew(ctx context.Context, c Claim, lease time.Duration) error {
	if lease < time.Microsecond {
		return fmt.Errorf("%w: lease must be at least one microsecond", ErrInvalid)
	}
	return s.withClaim(ctx, c, false, func(tx pgx.Tx, w lockedWork) error {
		_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET lease_until = clock_timestamp() + ($2::bigint * interval '1 microsecond')
			WHERE id = $1`, w.id, lease.Microseconds())
		return err
	})
}

func (s *Store) Retry(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(tx pgx.Tx, w lockedWork) error {
		return finish(ctx, tx, w.id, delay)
	})
}

func (s *Store) MarkSubmitted(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(tx pgx.Tx, w lockedWork) error {
		if w.signedHash == nil || w.receiptHash != nil {
			return fmt.Errorf("%w: submission needs signed bytes and no current receipt", ErrInvalid)
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET state = 'submitted', lease_until = NULL,
			due_at = least(due_at, clock_timestamp() + ($2::bigint * interval '1 microsecond')) WHERE id = $1`,
			w.id, delay.Microseconds())
		return err
	})
}

// RecordReceipt applies caller-correlated canonical evidence. It preserves the
// immutable observation and atomically reschedules canonicality revalidation.
func (s *Store) RecordReceipt(ctx context.Context, c Claim, receipt Receipt, recheckAfter time.Duration) error {
	block, err := hexWord(receipt.BlockHash, 64)
	if err != nil {
		return err
	}
	var dataset string
	pieces := []string{}
	state := StateReverted
	if receipt.Success {
		id, err := uint256(receipt.DatasetID)
		if err != nil {
			return err
		}
		dataset = id
		pieces = make([]string, len(receipt.PieceIDs))
		for i, piece := range receipt.PieceIDs {
			pieces[i], err = uint256(piece)
			if err != nil {
				return err
			}
		}
		state = StateConfirmed
	} else if receipt.DatasetID != "" || len(receipt.PieceIDs) != 0 {
		return fmt.Errorf("%w: reverted receipt carries successful IDs", ErrInvalid)
	}
	return s.withClaim(ctx, c, true, func(tx pgx.Tx, w lockedWork) error {
		if w.signedHash == nil || (receipt.Success && (len(pieces) != w.entryCount ||
			(w.routedID != nil && dataset != *w.routedID))) {
			return fmt.Errorf("%w: receipt is not an outcome for the signed transaction and its entries", ErrInvalid)
		}
		number := strconv.FormatUint(receipt.BlockNumber, 10)
		var inserted bool
		if w.receiptHash == nil || *w.receiptHash != block {
			tag, err := tx.Exec(ctx, `INSERT INTO rhizome_receipts
				(admission_id, block_hash, block_number, success, dataset_id, piece_ids, raw)
				VALUES ($1, $2, $3::text::numeric, $4, nullif($5, '')::numeric, $6, $7)
				ON CONFLICT (admission_id, block_hash) DO NOTHING`, w.id, block,
				number, receipt.Success, dataset, pieces, receipt.Raw)
			if err != nil {
				return err
			}
			inserted = tag.RowsAffected() != 0
		}
		if !inserted {
			var match bool
			if err := tx.QueryRow(ctx, `SELECT block_number = $3::text::numeric AND success = $4
					AND dataset_id IS NOT DISTINCT FROM nullif($5, '')::numeric AND piece_ids = $6
				FROM rhizome_receipts WHERE admission_id = $1 AND block_hash = $2`,
				w.id, block, number, receipt.Success, dataset, pieces).Scan(&match); err != nil {
				return err
			}
			if !match {
				return ErrConflict
			}
		}
		if w.reserved {
			if _, err := tx.Exec(ctx, `UPDATE rhizome_senders
				SET next_nonce = greatest(next_nonce, $3::text::numeric + 1)
				WHERE chain_id = $1::text::numeric AND sender = $2`, w.chainID, w.sender, *w.nonce); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET state = $2, receipt_block_hash = $3, reserved = false,
			lease_until = NULL, due_at = least(due_at, clock_timestamp() + ($4::bigint * interval '1 microsecond'))
			WHERE id = $1`, w.id, state, block, recheckAfter.Microseconds())
		return err
	})
}

// ClearReceipt retires an orphaned outcome without losing the signed attempt or
// its historical receipt. It does not disturb any newer sender reservation.
func (s *Store) ClearReceipt(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(tx pgx.Tx, w lockedWork) error {
		if w.receiptHash == nil {
			return finish(ctx, tx, w.id, delay)
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET state = 'submitted', receipt_block_hash = NULL,
			lease_until = NULL, due_at = least(due_at, clock_timestamp() + ($2::bigint * interval '1 microsecond'))
			WHERE id = $1`, w.id, delay.Microseconds())
		return err
	})
}

func finish(ctx context.Context, tx pgx.Tx, id pgtype.UUID, delay time.Duration) error {
	_, err := tx.Exec(ctx, `UPDATE rhizome_admissions SET lease_until = NULL,
		due_at = least(due_at, clock_timestamp() + ($2::bigint * interval '1 microsecond')) WHERE id = $1`,
		id, delay.Microseconds())
	return err
}

type lockedWork struct {
	id                     pgtype.UUID
	chainID, sender        string
	nonce, nextNonce       *string
	signedHash, receiptHash *string
	routedID               *string
	reserved               bool
	entryCount             int
}

func (s *Store) withClaim(ctx context.Context, c Claim, sender bool, apply func(pgx.Tx, lockedWork) error) error {
	var w lockedWork
	if err := w.id.Scan(c.ID); err != nil {
		return ErrLostClaim
	}
	return s.begin(ctx, func(tx pgx.Tx) error {
		if sender {
			// Sender before admission, including receipt publication. NO KEY UPDATE
			// permits unrelated admissions to reference an existing sender account.
			err := tx.QueryRow(ctx, `SELECT s.chain_id::text, s.sender, s.next_nonce::text FROM rhizome_senders AS s
				JOIN rhizome_admissions AS a ON a.chain_id = s.chain_id AND a.sender = s.sender
				WHERE a.id = $1 FOR NO KEY UPDATE OF s`, w.id).Scan(&w.chainID, &w.sender, &w.nextNonce)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrLostClaim
			}
			if err != nil {
				return err
			}
		}
		// Read the clock after taking the row lock, not from the statement
		// snapshot before lock acquisition. Apply holds the lock until commit.
		err := tx.QueryRow(ctx, `WITH locked AS MATERIALIZED (
			SELECT sender_nonce, signed_hash, receipt_block_hash,
				reserved, entry_count, routed_dataset_id, generation, lease_until
			FROM rhizome_admissions WHERE id = $1 FOR UPDATE
		)
		SELECT sender_nonce::text, signed_hash, receipt_block_hash,
			reserved, entry_count, routed_dataset_id::text FROM locked
		WHERE generation = $2 AND lease_until > clock_timestamp()`, w.id, c.Generation).
			Scan(&w.nonce, &w.signedHash, &w.receiptHash,
				&w.reserved, &w.entryCount, &w.routedID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLostClaim
		}
		if err != nil {
			return err
		}
		return apply(tx, w)
	})
}
