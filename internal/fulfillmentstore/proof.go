package fulfillmentstore

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/filecoin-project/rhizome/internal/db"
	"github.com/filecoin-project/rhizome/internal/db/fulfillment"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type Proof struct {
	Key                  string
	Call                 store.Call
	Expected             []byte
	SenderNonce          *uint64
	Signed, Cancellation *txmanager.SignedTx
	Broadcast            bool
	Receipt              *ProofReceipt
	Canceled             bool
}

type ProofReceipt struct {
	TxHash, BlockHash string
	BlockNumber       uint64
	Success           bool
	Raw               []byte
}

func (s *Store) GetProof(ctx context.Context, scope, key string) (Proof, error) {
	return decodeProof(s.queries.GetProof(ctx, fulfillment.GetProofParams{Scope: scope, Key: key}))
}

// ReservedProof finds the action holding the shared sender lane, if owned by
// this coordinator scope. Resolved or orphaned historical attempts use GetProof.
func (s *Store) ReservedProof(ctx context.Context, scope, chainID, sender string) (Proof, error) {
	chainID, err := decimalWord(chainID)
	if err != nil {
		return Proof{}, err
	}
	sender, err = hexWord(sender, 40)
	if err != nil {
		return Proof{}, err
	}
	row, err := s.queries.ReservedProof(ctx, fulfillment.ReservedProofParams{Scope: scope, ChainID: chainID, Sender: sender})
	return decodeProof(fulfillment.GetProofRow(row), err)
}

// NextResolvedProof returns the next proof with a current receipt in key order,
// regardless of transaction status. An empty cursor starts a new sweep.
func (s *Store) NextResolvedProof(ctx context.Context, scope, afterKey string) (Proof, error) {
	row, err := s.queries.NextResolvedProof(ctx, fulfillment.NextResolvedProofParams{Scope: scope, AfterKey: afterKey})
	return decodeProof(fulfillment.GetProofRow(row), err)
}

// EarliestUnresolvedProof prioritizes an escaped, orphaned nonce over newer
// work in the sender lane. Also returns a reservation that hasn't been signed.
func (s *Store) EarliestUnresolvedProof(ctx context.Context, scope, chainID, sender string) (Proof, error) {
	chainID, err := decimalWord(chainID)
	if err != nil {
		return Proof{}, err
	}
	sender, err = hexWord(sender, 40)
	if err != nil {
		return Proof{}, err
	}
	row, err := s.queries.EarliestUnresolvedProof(ctx, fulfillment.EarliestUnresolvedProofParams{Scope: scope, ChainID: chainID, Sender: sender})
	return decodeProof(fulfillment.GetProofRow(row), err)
}

func decodeProof(row fulfillment.GetProofRow, err error) (Proof, error) {
	if err != nil {
		return Proof{}, noRows(err, ErrNotFound)
	}
	gasLimit, err := db.NumericToUint64(row.GasLimit)
	if err != nil {
		return Proof{}, fmt.Errorf("read prepared proof gas limit: %w", err)
	}
	p := Proof{
		Key: row.Key,
		Call: store.Call{
			ChainID: row.ChainID, Sender: row.Sender, Target: row.Target,
			Value: row.Value, GasLimit: gasLimit, Data: row.Calldata,
		},
		Expected: row.Expected, Broadcast: row.Broadcast, Canceled: row.Canceled,
	}
	if row.SenderNonce.Valid {
		n, err := db.NumericToUint64(row.SenderNonce)
		if err != nil {
			return Proof{}, fmt.Errorf("read assigned proof nonce: %w", err)
		}
		p.SenderNonce = &n
	}
	if row.SignedHash.Valid {
		p.Signed = &txmanager.SignedTx{Hash: row.SignedHash.String, Raw: row.SignedBytes}
	}
	if row.CancellationHash.Valid {
		p.Cancellation = &txmanager.SignedTx{Hash: row.CancellationHash.String, Raw: row.CancellationBytes}
	}
	if row.TxHash.Valid {
		n, err := db.NumericToUint64(row.BlockNumber)
		if err != nil {
			return Proof{}, fmt.Errorf("read proof receipt block number: %w", err)
		}
		p.Receipt = &ProofReceipt{
			TxHash: row.TxHash.String, BlockHash: row.BlockHash.String, BlockNumber: n, Success: row.Success, Raw: row.Raw,
		}
	}
	return p, nil
}

// PrepareProof persists the exact estimated call and its immutable preconditions.
// A conflicting meaning may not be installed at a retained action key.
func (s *Store) PrepareProof(ctx context.Context, lease Lease, key string, call store.Call, expected []byte) (Proof, error) {
	if key == "" || expected == nil || call.GasLimit == 0 || len(call.Data) == 0 {
		return Proof{}, ErrInvalid
	}
	var err error
	if call.ChainID, err = decimalWord(call.ChainID); err != nil {
		return Proof{}, fmt.Errorf("proof chain ID: %w", err)
	}
	if call.Value, err = decimalWord(call.Value); err != nil {
		return Proof{}, fmt.Errorf("proof value: %w", err)
	}
	if call.Sender, err = hexWord(call.Sender, 40); err != nil {
		return Proof{}, fmt.Errorf("proof sender: %w", err)
	}
	if call.Target, err = hexWord(call.Target, 40); err != nil {
		return Proof{}, fmt.Errorf("proof target: %w", err)
	}
	var saved Proof
	err = s.withLease(ctx, lease, func(tx pgx.Tx, q *fulfillment.Queries) error {
		if err := senderlane.Ensure(ctx, tx, call.ChainID, call.Sender); err != nil {
			return err
		}
		inserted, err := q.InsertProof(ctx, fulfillment.InsertProofParams{
			Scope: lease.Scope, Key: key, ChainID: call.ChainID, Sender: call.Sender, Target: call.Target,
			Value: call.Value, GasLimit: db.NumericFromUint64(call.GasLimit), Calldata: call.Data, Expected: expected,
		})
		if err != nil {
			return err
		}
		if inserted != 0 {
			saved = Proof{Key: key, Call: call, Expected: expected}
			return nil
		}
		saved, err = decodeProof(q.GetProof(ctx, fulfillment.GetProofParams{Scope: lease.Scope, Key: key}))
		if err == nil && (!sameCall(saved.Call, call) || !bytes.Equal(saved.Expected, expected)) {
			return ErrConflict
		}
		return err
	})
	if err != nil {
		return Proof{}, err
	}
	return saved, nil
}

func sameCall(a, b store.Call) bool {
	return a.ChainID == b.ChainID && a.Sender == b.Sender && a.Target == b.Target && a.Value == b.Value &&
		a.GasLimit == b.GasLimit && bytes.Equal(a.Data, b.Data)
}

type proofState fulfillment.GetProofStateRow

func (p proofState) owner() senderlane.Owner {
	return senderlane.Owner{Kind: senderlane.Proof, ID: p.ID}
}

func (s *Store) withProof(ctx context.Context, lease Lease, key string, apply func(pgx.Tx, *fulfillment.Queries, proofState) error) error {
	return s.withLease(ctx, lease, func(tx pgx.Tx, q *fulfillment.Queries) error {
		// The scope fence serializes all application writes to this proof row.
		row, err := q.GetProofState(ctx, fulfillment.GetProofStateParams{Scope: lease.Scope, Key: key})
		if err != nil {
			return noRows(err, ErrNotFound)
		}
		return apply(tx, q, proofState(row))
	})
}

// ReserveProofNonce assigns from the same lane as accepted AddPieces jobs.
// Reopened attempts retain their old nonce without disturbing newer reservations.
func (s *Store) ReserveProofNonce(ctx context.Context, lease Lease, key string, chainNext uint64) (uint64, error) {
	var nonce uint64
	err := s.withProof(ctx, lease, key, func(tx pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if p.Canceled {
			return ErrInvalid
		}
		if p.SenderNonce.Valid {
			var err error
			nonce, err = db.NumericToUint64(p.SenderNonce)
			return err
		}
		lane, err := senderlane.Lock(ctx, tx, p.ChainID, p.Sender)
		if err != nil {
			return err
		}
		nonce, err = lane.Reserve(ctx, p.owner(), chainNext)
		if err == senderlane.ErrExhausted {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err != nil {
			return err
		}
		return q.SetProofNonce(ctx, fulfillment.SetProofNonceParams{ID: p.ID, SenderNonce: db.NumericFromUint64(nonce)})
	})
	if err != nil {
		return 0, err
	}
	return nonce, nil
}

func (s *Store) SaveProofSigned(ctx context.Context, lease Lease, key string, signed txmanager.SignedTx) error {
	return s.saveSigned(ctx, lease, key, signed, false)
}

// SaveProofCancellation retains a same-nonce replacement separately from the
// original, so either hash can resolve the action after ambiguous submission.
func (s *Store) SaveProofCancellation(ctx context.Context, lease Lease, key string, signed txmanager.SignedTx) error {
	return s.saveSigned(ctx, lease, key, signed, true)
}

func (s *Store) saveSigned(ctx context.Context, lease Lease, key string, signed txmanager.SignedTx, cancellation bool) error {
	hash, err := hexWord(signed.Hash, 64)
	if err != nil {
		return err
	}
	if len(signed.Raw) == 0 {
		return fmt.Errorf("%w: empty signed transaction", ErrInvalid)
	}
	return s.withProof(ctx, lease, key, func(_ pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if !p.SenderNonce.Valid || p.Canceled || (cancellation && (!p.Broadcast || hash == p.SignedHash.String)) {
			return ErrInvalid
		}
		savedHash := p.SignedHash
		if cancellation {
			savedHash = p.CancellationHash
		}
		if savedHash.Valid {
			if savedHash.String != hash {
				return ErrConflict
			}
			var same bool
			var err error
			if cancellation {
				same, err = q.ProofCancellationMatches(ctx, fulfillment.ProofCancellationMatchesParams{ID: p.ID, CancellationBytes: signed.Raw})
			} else {
				same, err = q.ProofSignedMatches(ctx, fulfillment.ProofSignedMatchesParams{ID: p.ID, SignedBytes: signed.Raw})
			}
			if err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		if p.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		value := pgtype.Text{String: hash, Valid: true}
		if cancellation {
			return q.SetProofCancellation(ctx, fulfillment.SetProofCancellationParams{ID: p.ID, CancellationHash: value, CancellationBytes: signed.Raw})
		}
		return q.SetProofSigned(ctx, fulfillment.SetProofSignedParams{ID: p.ID, SignedHash: value, SignedBytes: signed.Raw})
	})
}

// MarkProofBroadcast records that the original may escape before the first RPC.
func (s *Store) MarkProofBroadcast(ctx context.Context, lease Lease, key string) error {
	return s.withProof(ctx, lease, key, func(_ pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if !p.SignedHash.Valid || p.Canceled || p.ReceiptBlockHash.Valid {
			return ErrInvalid
		}
		if p.Broadcast {
			return nil
		}
		return q.SetProofBroadcast(ctx, p.ID)
	})
}

// RecordProofReceipt publishes caller-validated evidence for exactly one saved
// attempt. Inclusion consumes the nonce even for a revert or a cancellation.
func (s *Store) RecordProofReceipt(ctx context.Context, lease Lease, key string, receipt ProofReceipt) error {
	hash, err := hexWord(receipt.TxHash, 64)
	if err != nil {
		return err
	}
	block, err := hexWord(receipt.BlockHash, 64)
	if err != nil {
		return err
	}
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if !p.Broadcast || (p.SignedHash.String != hash && (!p.CancellationHash.Valid || p.CancellationHash.String != hash)) {
			return ErrInvalid
		}
		number := db.NumericFromUint64(receipt.BlockNumber)
		var inserted bool
		if !p.ReceiptBlockHash.Valid {
			count, err := q.InsertProofReceipt(ctx, fulfillment.InsertProofReceiptParams{
				ProofID: p.ID, TxHash: hash, BlockHash: block, BlockNumber: number, Success: receipt.Success, Raw: receipt.Raw,
			})
			if err != nil {
				return err
			}
			inserted = count != 0
		} else if p.ReceiptBlockHash.String != block || p.ReceiptTxHash.String != hash {
			return ErrConflict
		}
		if !inserted {
			match, err := q.ProofReceiptMatches(ctx, fulfillment.ProofReceiptMatchesParams{
				ProofID: p.ID, TxHash: hash, BlockHash: block, BlockNumber: number, Success: receipt.Success,
			})
			if err != nil {
				return err
			}
			if !match {
				return ErrConflict
			}
		}
		if p.ReceiptBlockHash.Valid {
			return nil
		}
		lane, err := senderlane.Lock(ctx, tx, p.ChainID, p.Sender)
		if err != nil {
			return err
		}
		if err := lane.Consume(ctx, p.owner(), p.SenderNonce); err != nil {
			return err
		}
		return q.SetProofReceipt(ctx, fulfillment.SetProofReceiptParams{
			ID: p.ID, ReceiptTxHash: pgtype.Text{String: hash, Valid: true}, ReceiptBlockHash: pgtype.Text{String: block, Valid: true},
		})
	})
}

// ClearProofReceipt retires only the named canonical pointer. The original and
// cancellation attempts, their nonce, and past receipt observations remain.
func (s *Store) ClearProofReceipt(ctx context.Context, lease Lease, key, blockHash string) error {
	block, err := hexWord(blockHash, 64)
	if err != nil {
		return err
	}
	return s.withProof(ctx, lease, key, func(_ pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if !p.ReceiptBlockHash.Valid {
			known, err := q.HasProofReceiptBlock(ctx, fulfillment.HasProofReceiptBlockParams{ProofID: p.ID, BlockHash: block})
			if err != nil {
				return err
			}
			if known {
				return nil
			}
			return ErrConflict
		}
		if p.ReceiptBlockHash.String != block {
			return ErrConflict
		}
		return q.ClearProofReceipt(ctx, p.ID)
	})
}

// CancelProof drops only a definitely unescaped action without advancing the
// shared nonce floor. Signed bytes, if any, are retained but may not be issued.
func (s *Store) CancelProof(ctx context.Context, lease Lease, key string) error {
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, q *fulfillment.Queries, p proofState) error {
		if p.Broadcast {
			return ErrInvalid
		}
		if p.Canceled {
			return nil
		}
		if p.SenderNonce.Valid {
			lane, err := senderlane.Lock(ctx, tx, p.ChainID, p.Sender)
			if err != nil {
				return err
			}
			if err := lane.Release(ctx, p.owner()); err != nil {
				return err
			}
		}
		return q.SetProofCanceled(ctx, p.ID)
	})
}

func hexWord(value string, digits int) (string, error) {
	i := 0
	if len(value) == digits+2 && value[0] == '0' && (value[1] == 'x' || value[1] == 'X') {
		i = 2
	}
	if len(value)-i != digits {
		return "", fmt.Errorf("%w: expected %d hex digits", ErrInvalid, digits)
	}
	for j := i; j < len(value); j++ {
		c := value[j]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return "", fmt.Errorf("%w: expected %d hex digits", ErrInvalid, digits)
		}
	}
	if i == 0 {
		return "0x" + strings.ToLower(value), nil
	}
	return strings.ToLower(value), nil
}

func decimalWord(value string) (string, error) {
	const maxUint256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	if len(value) == 0 || len(value) > len(maxUint256) || len(value) == len(maxUint256) && value > maxUint256 {
		return "", fmt.Errorf("%w: expected unsigned 256-bit decimal", ErrInvalid)
	}
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return "", fmt.Errorf("%w: expected unsigned 256-bit decimal", ErrInvalid)
		}
	}
	value = strings.TrimLeft(value, "0")
	if value == "" {
		return "0", nil
	}
	return value, nil
}
