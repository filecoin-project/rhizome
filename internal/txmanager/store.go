package txmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	CallerClient  = "client"
	callerProving = "proving"
)

var (
	ErrNotFound  = errors.New("txmanager: no claimable transaction")
	ErrConflict  = errors.New("txmanager: conflicting transaction evidence")
	ErrLostClaim = errors.New("txmanager: work claim expired or superseded")
	ErrInvalid   = errors.New("txmanager: invalid input or transition")
)

var errStaleObservation = errors.New("txmanager: chain branch changed during observation")

// Wakes makes the request caller due in the publisher's transaction. The
// callbacks may only write scheduling state, without locking domain rows.
type Wakes struct {
	Client  func(ctx context.Context, tx pgx.Tx, admissionID pgtype.UUID) error
	Proving func(ctx context.Context, tx pgx.Tx, datasetID, actionID pgtype.UUID) error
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
	DatasetID   string
	PieceIDs    []string
	Raw         []byte
}

type Claim struct {
	ID, State   string
	Generation  int64
	SenderNonce *uint64
	Call        Call
	Signed      *SignedTx
	Receipt     *receiptBlock
	operationID pgtype.UUID
	caller      string
	issued      bool
	replacement *SignedTx
	requestID   pgtype.UUID
	branch      int64
}

type claimScope struct {
	chainID, sender, target, fwss, proofScope string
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
			ScopeChain: scope.chainID, ScopeSender: scope.sender, ScopeTarget: scope.target, ScopeFwss: scope.fwss, ProofScope: scope.proofScope})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		c.requestID = row.ID
		c.Generation = row.Generation
		if row.SenderNonce.Valid {
			n, err := postgres.NumericToUint64(row.SenderNonce)
			if err != nil {
				return fmt.Errorf("read assigned sender nonce: %w", err)
			}
			c.SenderNonce = &n
		}

		call, err := q.ReadRequest(ctx, row.ID)
		if err != nil {
			return err
		}
		c.ID = call.CallerOperationID.String()
		c.operationID, c.caller, c.issued = call.CallerOperationID, call.CallerModule, call.Issued
		gas, err := postgres.NumericToUint64(call.GasLimit)
		if err != nil {
			return fmt.Errorf("read gas limit: %w", err)
		}
		c.State = call.State
		c.branch = call.Branch
		c.Call = Call{ChainID: call.ChainID, Sender: call.Sender, Target: call.Target, Value: call.Value,
			GasLimit: gas, Data: call.Calldata}

		if call.SignedHash.Valid {
			c.Signed = &SignedTx{Hash: call.SignedHash.String, Raw: call.SignedBytes}
		}
		if call.ReplacementHash.Valid {
			c.replacement = &SignedTx{Hash: call.ReplacementHash.String, Raw: call.ReplacementBytes}
		}
		if call.BlockHash.Valid {
			number, err := postgres.NumericToUint64(call.BlockNumber)
			if err != nil {
				return fmt.Errorf("read receipt block number: %w", err)
			}
			c.Receipt = &receiptBlock{BlockHash: call.BlockHash.String, BlockNumber: number}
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
		if w.SenderNonce.Valid {
			// Including a transaction retires its reservation, not its assignment.
			// Orphaned signed transactions must keep the original nonce.
			var err error
			nonce, err = postgres.NumericToUint64(w.SenderNonce)
			return err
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
		return q.AssignSenderNonce(ctx, transactions.AssignSenderNonceParams{ID: w.id, Nonce: postgres.NumericFromUint64(nonce)})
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
		if !w.SenderNonce.Valid || w.ReceiptBlockHash.Valid || w.HasCancellation ||
			(!issue && w.CallerModule == callerProving) {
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
		} else if err := q.SaveSigned(ctx, transactions.SaveSignedParams{ID: w.id, Hash: hash, Raw: signed.Raw}); err != nil {
			return err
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
		if !w.SenderNonce.Valid || !w.Signed || w.ReceiptBlockHash.Valid || w.HasCancellation != cancellation {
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
	if err != nil {
		return err
	}
	if len(signed.Raw) == 0 || c.Signed == nil || hash == c.Signed.Hash {
		return ErrInvalid
	}
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if w.CallerModule != callerProving || !w.SenderNonce.Valid || !w.Issued || w.HasCancellation || w.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		if err := checkSenderPrefix(ctx, q, c); err != nil {
			return err
		}
		return q.SaveCancellation(ctx, transactions.SaveCancellationParams{ID: w.id, Hash: hash, Raw: signed.Raw})
	})
}

func (s *Store) stopBeforeIssue(ctx context.Context, c Claim) error {
	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if w.CallerModule != callerProving || w.Issued || w.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		// The lane permits no newer assignment until its holder is consumed or
		// released. Thus a never-issued holder can be released without a gap.
		if w.SenderNonce.Valid {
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

func (s *Store) MarkSubmitted(ctx context.Context, c Claim, delay time.Duration) error {
	// Recording the response only schedules receipt polling; the issue fence
	// before RPC is what makes a lost response recoverable.
	return s.withClaim(ctx, c, false, func(q *transactions.Queries, w lockedWork) error {
		if !w.Signed || w.ReceiptBlockHash.Valid {
			return fmt.Errorf("%w: submission needs signed bytes and no current receipt", ErrInvalid)
		}
		return q.MarkSubmitted(ctx, transactions.MarkSubmittedParams{ID: w.id, DelayUs: delay.Microseconds()})
	})
}

// RecordReceipt applies caller-correlated canonical evidence. It preserves the
// immutable observation and atomically reschedules canonicality revalidation.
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
	if !receipt.Success && (receipt.DatasetID != "" || len(receipt.PieceIDs) != 0) {
		return fmt.Errorf("%w: unsuccessful receipt carries admission IDs", ErrInvalid)
	}
	var dataset string
	pieces := make([]string, len(receipt.PieceIDs))
	if receipt.DatasetID != "" {
		dataset, err = uint256(receipt.DatasetID)
		if err != nil {
			return err
		}
	}
	for i, piece := range receipt.PieceIDs {
		pieces[i], err = uint256(piece)
		if err != nil {
			return err
		}
	}

	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if !w.SenderNonce.Valid || !w.Signed || (w.CallerModule == callerProving && hash == "") {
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
		if w.CallerModule == callerProving {
			if !w.Issued || dataset != "" || len(pieces) != 0 {
				return fmt.Errorf("%w: receipt is not an outcome of an issued proving attempt", ErrInvalid)
			}
		} else if receipt.Success && (dataset == "" || len(pieces) != int(w.ExpectedEntryCount) ||
			(w.DatasetID != "" && dataset != w.DatasetID)) {
			return fmt.Errorf("%w: receipt is not an outcome for the signed transaction and its entries", ErrInvalid)
		}
		if w.ReceiptBlockHash.Valid && w.ReceiptBlockHash.String != block {
			return ErrConflict
		}
		number := postgres.NumericFromUint64(receipt.BlockNumber)
		count, err := q.InsertReceipt(ctx, transactions.InsertReceiptParams{
			RequestID: w.id, AttemptNumber: attempt, BlockHash: block, BlockNumber: number, Success: receipt.Success,
			DatasetID: dataset, PieceIds: pieces, Raw: receipt.Raw,
		})
		if err != nil {
			return err
		}
		if count == 0 {
			match, err := q.ReceiptMatches(ctx, transactions.ReceiptMatchesParams{
				RequestID: w.id, AttemptNumber: attempt, BlockHash: block, BlockNumber: number, Success: receipt.Success,
				DatasetID: dataset, PieceIds: pieces,
			})
			if err != nil {
				return err
			}
			if !match {
				return ErrConflict
			}
		}
		if !w.Issued {
			// A correlated canonical receipt is itself proof of issue.
			if err := q.MarkAttemptIssued(ctx, transactions.MarkAttemptIssuedParams{ID: w.id, AttemptNumber: attempt}); err != nil {
				return err
			}
		}
		if err := w.lane.Consume(ctx, w.id, w.SenderNonce); err != nil {
			return err
		}
		changed := !w.ReceiptBlockHash.Valid || w.ValidatedBranch.Int64 != c.branch
		if err := q.ApplyReceipt(ctx, transactions.ApplyReceiptParams{
			ID: w.id, State: state, BlockHash: block, Branch: c.branch, DelayUs: recheckAfter.Microseconds(),
		}); err != nil {
			return err
		}
		if changed {
			return s.wake(ctx, w)
		}
		return nil
	})
}

// ClearReceipt retires an orphaned outcome without losing the signed attempt or
// its historical receipt. It does not disturb any newer sender reservation.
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

func (s *Store) validateReceiptBranch(ctx context.Context, c Claim, delay time.Duration) error {
	return s.withClaimLocks(ctx, c, false, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if !w.ReceiptBlockHash.Valid {
			return ErrLostClaim
		}
		if w.ValidatedBranch.Int64 == c.branch {
			return q.Finish(ctx, transactions.FinishParams{ID: w.id, DelayUs: delay.Microseconds()})
		}
		if err := q.ValidateReceiptBranch(ctx, transactions.ValidateReceiptBranchParams{ID: w.id, Branch: c.branch,
			DelayUs: delay.Microseconds()}); err != nil {
			return err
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
	switch w.CallerModule {
	case CallerClient:
		if s.wakes.Client != nil {
			return s.wakes.Client(ctx, w.tx, w.WakeKey)
		}
	case callerProving:
		if s.wakes.Proving != nil {
			return s.wakes.Proving(ctx, w.tx, w.WakeKey, w.id)
		}
	default:
		return fmt.Errorf("%w: unsupported transaction caller %q", ErrInvalid, w.CallerModule)
	}
	return fmt.Errorf("%w: missing transaction outcome wake for %q", ErrInvalid, w.CallerModule)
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

func uint256(s string) (string, error) {
	if len(s) == 0 || len(s) > 78 || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
		return "", fmt.Errorf("%w: expected unsigned 256-bit decimal", ErrInvalid)
	}
	const maxUint256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	if len(s) == len(maxUint256) && s > maxUint256 {
		return "", fmt.Errorf("%w: decimal exceeds 256 bits", ErrInvalid)
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return "0", nil
	}
	return s, nil
}
