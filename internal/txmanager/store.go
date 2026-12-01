package txmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/transactions"
	"github.com/filecoin-project/rhizome/internal/store/admissionwake"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound  = errors.New("txmanager: no claimable transaction")
	ErrConflict  = errors.New("txmanager: conflicting transaction evidence")
	ErrLostClaim = errors.New("txmanager: work claim expired or superseded")
	ErrInvalid   = errors.New("txmanager: invalid input or transition")
)

var errStaleObservation = errors.New("txmanager: chain branch changed during observation")

type Store struct {
	pool *pgxpool.Pool
	q    *transactions.Queries
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: transactions.New(pool)}
}

func (s *Store) begin(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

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
	ID, State   string
	Generation  int64
	SenderNonce *uint64
	Call        Call
	Signed      *SignedTx
	Receipt     *receiptBlock
	requestID   pgtype.UUID
	branch      int64
}

type claimScope struct {
	chainID, sender, target string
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
			ScopeChain: scope.chainID, ScopeSender: scope.sender, ScopeTarget: scope.target})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		c.requestID = row.ID
		c.Generation = row.Generation
		if row.SenderNonce.Valid {
			n, err := db.NumericToUint64(row.SenderNonce)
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
		gas, err := db.NumericToUint64(call.GasLimit)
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
		if call.BlockHash.Valid {
			number, err := db.NumericToUint64(call.BlockNumber)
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
	err := s.withClaim(ctx, c, true, func(q *transactions.Queries, w lockedWork) error {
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
		return q.AssignSenderNonce(ctx, transactions.AssignSenderNonceParams{ID: w.id, Nonce: db.NumericFromUint64(nonce)})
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

	return s.withClaim(ctx, c, false, func(q *transactions.Queries, w lockedWork) error {
		if !w.SenderNonce.Valid {
			return fmt.Errorf("%w: cannot sign before assigning a sender nonce", ErrInvalid)
		}
		if w.Signed {
			same, err := q.SignedMatches(ctx, transactions.SignedMatchesParams{ID: w.id, Hash: hash, Raw: signed.Raw})
			if err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		return q.SaveSigned(ctx, transactions.SaveSignedParams{ID: w.id, Hash: hash, Raw: signed.Raw})
	})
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
	var dataset string
	pieces := []string{}
	state := "reverted"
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
		state = "confirmed"
	} else if receipt.DatasetID != "" || len(receipt.PieceIDs) != 0 {
		return fmt.Errorf("%w: reverted receipt carries successful IDs", ErrInvalid)
	}

	return s.withClaimLocks(ctx, c, true, shareBranch, func(q *transactions.Queries, w lockedWork) error {
		if !w.Signed || (receipt.Success && (len(pieces) != int(w.ExpectedEntryCount) ||
			(w.DatasetID != "" && dataset != w.DatasetID))) {
			return fmt.Errorf("%w: receipt is not an outcome for the signed transaction and its entries", ErrInvalid)
		}
		number := db.NumericFromUint64(receipt.BlockNumber)
		var inserted bool
		if !w.ReceiptBlockHash.Valid || w.ReceiptBlockHash.String != block {
			count, err := q.InsertReceipt(ctx, transactions.InsertReceiptParams{
				RequestID: w.id, BlockHash: block, BlockNumber: number, Success: receipt.Success,
				DatasetID: dataset, PieceIds: pieces, Raw: receipt.Raw,
			})
			if err != nil {
				return err
			}
			inserted = count != 0
		}
		if !inserted {
			match, err := q.ReceiptMatches(ctx, transactions.ReceiptMatchesParams{
				RequestID: w.id, BlockHash: block, BlockNumber: number, Success: receipt.Success,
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
		changed := !w.ReceiptBlockHash.Valid || w.ReceiptBlockHash.String != block || w.ValidatedBranch.Int64 != c.branch
		if err := q.ApplyReceipt(ctx, transactions.ApplyReceiptParams{
			ID: w.id, State: state, BlockHash: block, Branch: c.branch, DelayUs: recheckAfter.Microseconds(),
		}); err != nil {
			return err
		}
		if changed {
			return w.wake(ctx)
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
		return w.wake(ctx)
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
		return w.wake(ctx)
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

func (w lockedWork) owner() senderlane.Owner {
	return senderlane.Owner{Kind: senderlane.Admission, ID: w.id}
}

func (w lockedWork) wake(ctx context.Context) error {
	switch w.CallerModule {
	case admissionwake.Module:
		return admissionwake.Wake(ctx, w.tx, w.WakeKey)
	default:
		return fmt.Errorf("%w: unsupported transaction caller %q", ErrInvalid, w.CallerModule)
	}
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
