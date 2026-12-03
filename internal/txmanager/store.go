package txmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	CallerClient  = "client"
	CallerProving = "proving"
)

var (
	ErrNotFound  = errors.New("txmanager: no claimable transaction")
	ErrConflict  = errors.New("txmanager: conflicting transaction evidence")
	ErrLostClaim = errors.New("txmanager: work claim expired or superseded")
	ErrStopped   = errors.New("txmanager: request stopped before signing")
	ErrInvalid   = errors.New("txmanager: invalid input or transition")
)

var errStaleObservation = errors.New("txmanager: chain branch changed during observation")

// Wakes schedules the Client dataset without taking its domain lock.
type Wakes struct {
	Dataset func(ctx context.Context, tx pgx.Tx, datasetID pgtype.UUID) error
}

type Store struct {
	pool  *pgxpool.Pool
	q     *transactions.Queries
	wakes Wakes
}

func NewStore(pool *pgxpool.Pool, wakes Wakes) *Store {
	return &Store{pool: pool, q: transactions.New(pool), wakes: wakes}
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

type SignedTx struct {
	Hash string
	Raw  []byte
}

type Receipt struct {
	TxHash      string
	BlockHash   string
	BlockNumber uint64
	Success     bool
	DatasetID   *uint64
	PieceIDs    []uint64
}

type Claim struct {
	ID            string
	Generation    int64
	SenderNonce   *uint64
	Call          Call
	Signed        *SignedTx
	Receipt       *receiptBlock
	fwss          string
	proof         bool
	issued        bool
	replacement   *SignedTx
	requestID     pgtype.UUID
	branch        int64
	appendBinding *evm.AppendBinding
}

type claimScope struct {
	chainID              pgtype.Int8
	sender, target, fwss string
	canProve             bool
}

type receiptBlock struct {
	BlockHash   string
	BlockNumber uint64
}

// ClaimDue claims one supported item. Eligibility and lease expiry use the
// database clock, so instances need not share a synchronized local clock.
func (s *Store) ClaimDue(ctx context.Context, lease time.Duration) (Claim, error) {
	return s.claimDue(ctx, lease, claimScope{})
}

func (s *Store) claimDue(ctx context.Context, lease time.Duration, scope claimScope) (Claim, error) {
	if lease < time.Microsecond {
		return Claim{}, fmt.Errorf("%w: lease must be at least one microsecond", ErrInvalid)
	}

	var c Claim
	err := s.begin(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		row, err := q.ClaimDue(ctx, transactions.ClaimDueParams{LeaseUs: lease.Microseconds(),
			ScopeChain: scope.chainID, ScopeSender: scope.sender, ScopeTarget: scope.target, ScopeFwss: scope.fwss, CanProve: scope.canProve})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		c.requestID = row.ID
		c.Generation = row.Generation
		c.SenderNonce = row.SenderNonce

		call, err := q.ReadRequest(ctx, row.ID)
		if err != nil {
			return err
		}
		c.ID = row.ID.String()
		c.fwss, c.proof, c.issued = call.Fwss, call.CallerModule == CallerProving, call.Issued
		c.Call = readCall(call)
		c.branch = call.Branch
		c.appendBinding = appendBinding(ctx, &call)

		if call.SignedHash.Valid {
			c.Signed = &SignedTx{Hash: call.SignedHash.String, Raw: call.SignedBytes}
		}
		assert.That(ctx, !c.issued || c.Signed != nil, "issued claim has its original signed attempt", "operation_id", c.ID)
		if call.ReplacementHash.Valid {
			assert.That(ctx, c.proof || c.appendBinding != nil, "replacement belongs to a proof or bound append", "operation_id", c.ID)
			c.replacement = &SignedTx{Hash: call.ReplacementHash.String, Raw: call.ReplacementBytes}
		}
		if call.BlockHash.Valid {
			block := readReceiptBlock(ctx, &call)
			c.Receipt = &block
		}
		return nil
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
	err := s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if w.SenderNonce != nil {
			// Including a transaction retires its reservation, not its assignment.
			// Orphaned signed transactions must keep the original nonce.
			nonce = *w.SenderNonce
			return nil
		}
		if err := checkSenderPrefix(ctx, q, c); err != nil {
			return err
		}
		var err error
		nonce, err = w.lane.Reserve(ctx, w.id, chainNext)
		if err == senderlane.ErrExhausted {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err != nil {
			return err
		}
		count, err := q.AssignSenderNonce(ctx, transactions.AssignSenderNonceParams{ID: w.id, Nonce: nonce})
		if err != nil {
			return err
		}
		assert.That(ctx, count == 1, "nonce reservation updates its locked request", "operation_id", c.ID, "affected_rows", count)
		return nil
	})
	return nonce, err
}

// SaveSigned persists the first signed bytes and hash before external submission.
// It is idempotent for the same bytes and never overwrites them.
func (s *Store) SaveSigned(ctx context.Context, c Claim, signed SignedTx) error {
	return s.saveSigned(ctx, c, signed, false)
}

func (s *Store) issueFirst(ctx context.Context, c Claim, signed SignedTx) error {
	return s.saveSigned(ctx, c, signed, true)
}

func (s *Store) saveSigned(ctx context.Context, c Claim, signed SignedTx, issue bool) error {
	hash, err := hexWord(signed.Hash, 64)
	if err != nil {
		return err
	}
	if len(signed.Raw) == 0 {
		return fmt.Errorf("%w: empty signed transaction", ErrInvalid)
	}

	basis := noBranchLock
	if issue {
		basis = shareBranch
	}
	return s.withClaimLocks(ctx, c, issue, basis, func(q *transactions.Queries, w lockedWork) error {
		if w.SenderNonce == nil || w.ReceiptBlockHash.Valid || w.HasCancellation ||
			(!issue && w.CallerModule == CallerProving) {
			return ErrInvalid
		}
		if issue {
			if err := checkSenderPrefix(ctx, q, c); err != nil {
				return err
			}
		}
		if w.Signed {
			same, err := q.SignedMatches(ctx, transactions.SignedMatchesParams{ID: w.id, Hash: hash, Raw: signed.Raw})
			if err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
		} else {
			count, err := q.SaveSigned(ctx, transactions.SaveSignedParams{ID: w.id, Hash: hash, Raw: signed.Raw})
			if err != nil {
				return err
			}
			assert.That(ctx, count == 1, "first signed attempt is persisted for its locked request", "operation_id", c.ID, "affected_rows", count)
		}
		if issue {
			return q.MarkAttemptIssued(ctx, transactions.MarkAttemptIssuedParams{ID: w.id, AttemptNumber: 1})
		}
		return nil
	})
}

// issue fences each broadcast against ownership, the captured branch and any
// older sender effects. The issued bit means it may have escaped, not that RPC
// accepted it. Do not retain an executable fence across external calls.
func (s *Store) issue(ctx context.Context, c Claim, cancellation bool) error {
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if w.SenderNonce == nil || !w.Signed || w.ReceiptBlockHash.Valid || w.HasCancellation != cancellation {
			return ErrInvalid
		}
		if err := checkSenderPrefix(ctx, q, c); err != nil {
			return err
		}
		attempt := int32(1)
		if cancellation {
			attempt = 2
		}
		return q.MarkAttemptIssued(ctx, transactions.MarkAttemptIssuedParams{ID: w.id, AttemptNumber: attempt})
	})
}

func (s *Store) issueCancellation(ctx context.Context, c Claim, signed SignedTx) error {
	hash, err := hexWord(signed.Hash, 64)
	assert.That(ctx, err == nil, "signed cancellation hash is a valid hex word", "operation_id", c.ID)
	assert.That(ctx, len(signed.Raw) > 0 && c.Signed != nil, "cancellation has signed bytes and a retained original attempt",
		"operation_id", c.ID)
	assert.That(ctx, hash != c.Signed.Hash, "signed cancellation hash differs from the original attempt",
		"operation_id", c.ID)
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if (w.CallerModule != CallerProving && c.appendBinding == nil) || w.SenderNonce == nil || !w.Issued || w.HasCancellation || w.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		if err := checkSenderPrefix(ctx, q, c); err != nil {
			return err
		}
		count, err := q.SaveCancellation(ctx, transactions.SaveCancellationParams{ID: w.id, Hash: hash, Raw: signed.Raw})
		if err != nil {
			return err
		}
		assert.That(ctx, count == 1, "signed cancellation is persisted for its locked request", "operation_id", c.ID, "affected_rows", count)
		return nil
	})
}

func (s *Store) stopBeforeIssue(ctx context.Context, c Claim) error {
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if (w.CallerModule != CallerProving && c.appendBinding == nil) || w.Issued || w.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		// The lane permits no newer assignment until its holder is consumed or
		// released. Thus a never-issued holder can be released without a gap.
		if w.SenderNonce != nil {
			if err := w.lane.Release(ctx, w.id); err != nil {
				return err
			}
		}
		if err := q.StopBeforeIssue(ctx, w.id); err != nil {
			return err
		}
		return s.wake(ctx, w)
	})
}

func checkSenderPrefix(ctx context.Context, q *transactions.Queries, c Claim) error {
	blocked, err := q.EarlierUnsettled(ctx, transactions.EarlierUnsettledParams{ID: c.requestID, Branch: c.branch})
	if err != nil {
		return err
	}
	if blocked {
		return senderlane.ErrBusy
	}
	return nil
}

func (s *Store) Renew(ctx context.Context, c Claim, lease time.Duration) error {
	if lease < time.Microsecond {
		return fmt.Errorf("%w: lease must be at least one microsecond", ErrInvalid)
	}

	return s.withClaim(ctx, c, false, func(q *transactions.Queries, w lockedWork) error {
		return q.Renew(ctx, transactions.RenewParams{ID: w.id, LeaseUs: lease.Microseconds()})
	})
}

func (s *Store) Retry(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaim(ctx, c, false, func(q *transactions.Queries, w lockedWork) error {
		return q.Finish(ctx, transactions.FinishParams{ID: w.id, DelayUs: delay.Microseconds()})
	})
}

// RecordReceipt publishes the current correlated outcome and its recheck schedule.
func (s *Store) RecordReceipt(ctx context.Context, c Claim, receipt Receipt, recheckAfter time.Duration) error {
	block, err := hexWord(receipt.BlockHash, 64)
	if err != nil {
		return err
	}
	hash := receipt.TxHash
	if hash != "" {
		hash, err = hexWord(hash, 64)
		if err != nil {
			return err
		}
	}
	if !receipt.Success && (receipt.DatasetID != nil || len(receipt.PieceIDs) != 0) {
		return fmt.Errorf("%w: unsuccessful receipt carries admission IDs", ErrInvalid)
	}
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if w.SenderNonce == nil || !w.Signed || (w.CallerModule == CallerProving && hash == "") {
			return fmt.Errorf("%w: missing executed transaction identity", ErrInvalid)
		}
		attempt, err := q.ReceiptAttempt(ctx, transactions.ReceiptAttemptParams{ID: w.id, Hash: hash})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: receipt does not name a saved attempt", ErrInvalid)
		}
		if err != nil {
			return err
		}
		state := "reverted"
		switch {
		case attempt == 2:
			state = "canceled"
		case receipt.Success:
			state = "confirmed"
		}
		if w.CallerModule == CallerProving || attempt == 2 {
			if !w.Issued || receipt.DatasetID != nil || len(receipt.PieceIDs) != 0 {
				return fmt.Errorf("%w: receipt is not an outcome of an issued proof or cancellation", ErrInvalid)
			}
		} else if receipt.Success {
			expected := w.ExpectedDatasetID
			if receipt.DatasetID == nil || len(receipt.PieceIDs) != int(w.ExpectedEntryCount) ||
				(expected != nil && *receipt.DatasetID != *expected) {
				return fmt.Errorf("%w: receipt is not an outcome for the signed transaction and its entries", ErrInvalid)
			}
			for i, id := range receipt.PieceIDs {
				if i != 0 && (id == 0 || id-1 != receipt.PieceIDs[i-1]) {
					return fmt.Errorf("%w: receipt piece IDs are not ordered and contiguous", ErrInvalid)
				}
			}
		}
		var firstPiece *uint64
		if len(receipt.PieceIDs) != 0 {
			firstPiece = &receipt.PieceIDs[0]
		}
		if !w.Issued {
			// A correlated canonical receipt is itself proof of issue.
			if err := q.MarkAttemptIssued(ctx, transactions.MarkAttemptIssuedParams{ID: w.id, AttemptNumber: attempt}); err != nil {
				return err
			}
		}
		if err := w.lane.Consume(ctx, w.id, *w.SenderNonce); err != nil {
			return err
		}
		changed := !w.ReceiptBlockHash.Valid || w.ValidatedBranch.Int64 != c.branch
		count, err := q.ApplyReceipt(ctx, transactions.ApplyReceiptParams{
			ID: w.id, State: state, BlockHash: block, BlockNumber: receipt.BlockNumber, Branch: c.branch,
			DatasetID: receipt.DatasetID, FirstPieceID: firstPiece, DelayUs: recheckAfter.Microseconds(),
		})
		if err != nil {
			return err
		}
		if count == 0 {
			return ErrConflict
		}
		if changed {
			return s.wake(ctx, w)
		}
		return nil
	})
}

// ClearReceipt retires an orphaned outcome but retains signed attempts and any newer reservation.
func (s *Store) ClearReceipt(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaimLocks(ctx, c, false, updateBranch, func(q *transactions.Queries, w lockedWork) error {
		if !w.ReceiptBlockHash.Valid {
			return q.Finish(ctx, transactions.FinishParams{ID: w.id, DelayUs: delay.Microseconds()})
		}
		// An orphan of a receipt last validated on this branch is a new fork
		// signal. Stale receipts discovered on the new branch do not signal it again.
		if w.ValidatedBranch.Int64 == c.branch {
			if err := chainevidence.AdvanceBasis(ctx, w.tx, c.Call.ChainID); err != nil {
				return err
			}
		}
		if err := q.ClearReceipt(ctx, transactions.ClearReceiptParams{ID: w.id, DelayUs: delay.Microseconds()}); err != nil {
			return err
		}
		return s.wake(ctx, w)
	})
}

func (s *Store) validateReceiptBranch(ctx context.Context, c Claim, finalized bool, delay time.Duration) error {
	return s.withClaimLocks(ctx, c, false, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if !w.ReceiptBlockHash.Valid {
			return ErrLostClaim
		}
		if err := q.ValidateReceiptBranch(ctx, transactions.ValidateReceiptBranchParams{ID: w.id, Branch: c.branch,
			Finalized: finalized, DelayUs: delay.Microseconds()}); err != nil {
			return err
		}
		if w.ValidatedBranch.Int64 == c.branch {
			return nil
		}
		return s.wake(ctx, w)
	})
}

type branchLock uint8

const (
	noBranchLock branchLock = iota
	shareBranch
	updateBranch
)

type lockedWork struct {
	transactions.LockClaimRow
	id   pgtype.UUID
	lane *senderlane.Locked
	tx   pgx.Tx
}

func (s *Store) wake(ctx context.Context, w lockedWork) error {
	if s.wakes.Dataset != nil {
		return s.wakes.Dataset(ctx, w.tx, w.WakeKey)
	}
	assert.That(ctx, w.CallerModule != CallerProving, "proof dataset wake callback is configured", "operation_id", w.id)
	return nil
}

func (s *Store) withClaim(ctx context.Context, c Claim, sender bool, apply func(*transactions.Queries, lockedWork) error) error {
	return s.withClaimLocks(ctx, c, sender, noBranchLock, apply)
}

func (s *Store) withClaimLocks(ctx context.Context, c Claim, sender bool, basis branchLock, apply func(*transactions.Queries, lockedWork) error) error {
	if !c.requestID.Valid {
		return ErrLostClaim
	}
	w := lockedWork{id: c.requestID}
	return s.begin(ctx, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		w.tx = tx
		if basis != noBranchLock {
			lock := chainevidence.ShareBasis
			if basis == updateBranch {
				lock = chainevidence.LockBasis
			}
			branch, err := lock(ctx, tx, c.Call.ChainID)
			if err != nil {
				return err
			}
			if c.branch != branch {
				return errStaleObservation
			}
		}
		if sender {
			// Sender before the request, including receipt publication.
			account, err := q.RequestSender(ctx, w.id)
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
		row, err := q.LockClaim(ctx, transactions.LockClaimParams{ID: w.id, Generation: c.Generation})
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

func hexWord(s string, digits int) (string, error) {
	if len(s) == digits+2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	if len(s) != digits || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	}) != -1 {
		return "", fmt.Errorf("%w: expected %d hex digits", ErrInvalid, digits)
	}
	return "0x" + strings.ToLower(s), nil
}
