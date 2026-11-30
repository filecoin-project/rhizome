package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/admission"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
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
		q := s.q.WithTx(tx)
		row, err := q.ClaimDue(ctx, lease.Microseconds())
		if err != nil {
			return notFound(err)
		}
		c.Generation = row.Generation
		if row.SenderNonce.Valid {
			n, err := db.NumericToUint64(row.SenderNonce)
			if err != nil {
				return fmt.Errorf("read assigned sender nonce: %w", err)
			}
			c.SenderNonce = &n
		}
		c.Admission, err = readAdmission(ctx, q, admission.ReadAdmissionParams{ID: row.ID})
		return err
	})
	return c, err
}

// OldestDue measures currently claimable unresolved work. Periodic receipt
// revalidation of included transactions is deliberately excluded.
func (s *Store) OldestDue(ctx context.Context) (time.Duration, error) {
	row, err := s.q.OldestDue(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return row.Now.Time.Sub(row.ClaimAt.Time), nil
}

// ReserveNonce uses a pre-observed next chain nonce. Never abandon a reservation
// because a worker disappeared or submission had an ambiguous result. The
// configured sender must not be used by another signer outside this store.
func (s *Store) ReserveNonce(ctx context.Context, c Claim, chainNext uint64) (uint64, error) {
	var nonce uint64
	err := s.withClaim(ctx, c, true, func(q *admission.Queries, w lockedWork) error {
		if w.SenderNonce.Valid {
			// Including a transaction retires its reservation, not its assignment.
			// Orphaned signed transactions must keep the original nonce.
			var err error
			nonce, err = db.NumericToUint64(w.SenderNonce)
			return err
		}
		var err error
		nonce, err = w.lane.Reserve(ctx, w.owner(), chainNext)
		if err == senderlane.ErrExhausted {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err != nil {
			return err
		}
		return q.AssignSenderNonce(ctx, admission.AssignSenderNonceParams{ID: w.id, Nonce: db.NumericFromUint64(nonce)})
	})
	return nonce, err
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
	return s.withClaim(ctx, c, false, func(q *admission.Queries, w lockedWork) error {
		if !w.SenderNonce.Valid {
			return fmt.Errorf("%w: cannot sign before assigning a sender nonce", ErrInvalid)
		}
		if w.SignedHash.Valid {
			same, err := q.SignedMatches(ctx, admission.SignedMatchesParams{ID: w.id, Hash: hash, Raw: signed.Raw})
			if err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		return q.SaveSigned(ctx, admission.SaveSignedParams{ID: w.id, Hash: hash, Raw: signed.Raw})
	})
}

func (s *Store) Renew(ctx context.Context, c Claim, lease time.Duration) error {
	if lease < time.Microsecond {
		return fmt.Errorf("%w: lease must be at least one microsecond", ErrInvalid)
	}
	return s.withClaim(ctx, c, false, func(q *admission.Queries, w lockedWork) error {
		return q.Renew(ctx, admission.RenewParams{ID: w.id, LeaseUs: lease.Microseconds()})
	})
}

func (s *Store) Retry(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(q *admission.Queries, w lockedWork) error {
		return q.Finish(ctx, admission.FinishParams{ID: w.id, DelayUs: delay.Microseconds()})
	})
}

func (s *Store) MarkSubmitted(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(q *admission.Queries, w lockedWork) error {
		if !w.SignedHash.Valid || w.ReceiptBlockHash.Valid {
			return fmt.Errorf("%w: submission needs signed bytes and no current receipt", ErrInvalid)
		}
		return q.MarkSubmitted(ctx, admission.MarkSubmittedParams{ID: w.id, DelayUs: delay.Microseconds()})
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
	return s.withClaim(ctx, c, true, func(q *admission.Queries, w lockedWork) error {
		if !w.SignedHash.Valid || (receipt.Success && (len(pieces) != int(w.EntryCount) ||
			(w.RoutedDatasetID != "" && dataset != w.RoutedDatasetID))) {
			return fmt.Errorf("%w: receipt is not an outcome for the signed transaction and its entries", ErrInvalid)
		}
		number := db.NumericFromUint64(receipt.BlockNumber)
		var inserted bool
		if !w.ReceiptBlockHash.Valid || w.ReceiptBlockHash.String != block {
			count, err := q.InsertReceipt(ctx, admission.InsertReceiptParams{
				AdmissionID: w.id, BlockHash: block, BlockNumber: number, Success: receipt.Success,
				DatasetID: dataset, PieceIds: pieces, Raw: receipt.Raw,
			})
			if err != nil {
				return err
			}
			inserted = count != 0
		}
		if !inserted {
			match, err := q.ReceiptMatches(ctx, admission.ReceiptMatchesParams{
				AdmissionID: w.id, BlockHash: block, BlockNumber: number, Success: receipt.Success,
				DatasetID: dataset, PieceIds: pieces,
			})
			if err != nil {
				return err
			}
			if !match {
				return ErrConflict
			}
		}
		if err := w.lane.Consume(ctx, w.owner(), w.SenderNonce); err != nil {
			return err
		}
		return q.ApplyReceipt(ctx, admission.ApplyReceiptParams{
			ID: w.id, State: string(state), BlockHash: block, DelayUs: recheckAfter.Microseconds(),
		})
	})
}

// ClearReceipt retires an orphaned outcome without losing the signed attempt or
// its historical receipt. It does not disturb any newer sender reservation.
func (s *Store) ClearReceipt(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(q *admission.Queries, w lockedWork) error {
		if !w.ReceiptBlockHash.Valid {
			return q.Finish(ctx, admission.FinishParams{ID: w.id, DelayUs: delay.Microseconds()})
		}
		return q.ClearReceipt(ctx, admission.ClearReceiptParams{ID: w.id, DelayUs: delay.Microseconds()})
	})
}

type lockedWork struct {
	admission.LockClaimRow
	id   pgtype.UUID
	lane *senderlane.Locked
}

func (w lockedWork) owner() senderlane.Owner {
	return senderlane.Owner{Kind: senderlane.Admission, ID: w.id}
}

func (s *Store) withClaim(ctx context.Context, c Claim, sender bool, apply func(*admission.Queries, lockedWork) error) error {
	var w lockedWork
	if err := w.id.Scan(c.ID); err != nil {
		return ErrLostClaim
	}
	return s.begin(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		if sender {
			// Sender before admission, including receipt publication. NO KEY UPDATE
			// permits unrelated admissions to reference an existing sender account.
			account, err := q.AdmissionSender(ctx, w.id)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrLostClaim
			}
			if err != nil {
				return err
			}
			w.lane, err = senderlane.Lock(ctx, tx, account.ChainID, account.Sender)
			if err != nil {
				return err
			}
		}
		// Read the clock after taking the row lock, not from the statement
		// snapshot before lock acquisition. Apply holds the lock until commit.
		row, err := q.LockClaim(ctx, admission.LockClaimParams{ID: w.id, Generation: c.Generation})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLostClaim
		}
		if err != nil {
			return err
		}
		w.LockClaimRow = row
		return apply(q, w)
	})
}
