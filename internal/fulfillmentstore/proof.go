package fulfillmentstore

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type Proof struct {
	Key                  string
	Call                 store.Call
	Expected             []byte
	SenderNonce          *uint64
	Signed, Cancellation *store.SignedTx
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
	return readProof(ctx, s.pool, `WHERE p.scope = $1 AND p.key = $2`, scope, key)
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
	return readProof(ctx, s.pool, `WHERE p.scope = $1 AND p.id = (
		SELECT proof_reservation::uuid FROM rhizome_senders WHERE chain_id = $2::text::numeric AND sender = $3
	)`, scope, chainID, sender)
}

// NextResolvedProof returns the next proof with a current receipt in key order,
// regardless of transaction status. An empty cursor starts a new sweep.
func (s *Store) NextResolvedProof(ctx context.Context, scope, afterKey string) (Proof, error) {
	return readProof(ctx, s.pool, `WHERE p.scope = $1 AND p.key > $2 AND p.receipt_block_hash IS NOT NULL
		ORDER BY p.key LIMIT 1`, scope, afterKey)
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
	return readProof(ctx, s.pool, `WHERE p.scope = $1 AND p.receipt_block_hash IS NULL AND (
		p.id = (SELECT id FROM rhizome_fulfillment_proofs
			WHERE scope = $1 AND chain_id = $2::text::numeric AND sender = $3 AND broadcast AND receipt_block_hash IS NULL
			ORDER BY sender_nonce LIMIT 1)
		OR p.id = (SELECT proof_reservation::uuid FROM rhizome_senders WHERE chain_id = $2::text::numeric AND sender = $3)
	) ORDER BY p.sender_nonce LIMIT 1`, scope, chainID, sender)
}

func readProof(ctx context.Context, q querier, predicate string, args ...any) (Proof, error) {
	var p Proof
	var gasLimit string
	var nonce, signedHash, cancellationHash, txHash, blockHash, blockNumber *string
	var signedBytes, cancellationBytes, raw []byte
	var success bool
	err := q.QueryRow(ctx, `SELECT p.key, p.chain_id::text, p.sender, p.target, p.value::text, p.gas_limit::text,
		p.calldata, p.expected, p.sender_nonce::text, p.signed_hash, p.signed_bytes, p.cancellation_hash,
		p.cancellation_bytes, p.broadcast, p.canceled, r.tx_hash, r.block_hash, r.block_number::text,
		coalesce(r.success, false), r.raw
		FROM rhizome_fulfillment_proofs AS p LEFT JOIN rhizome_fulfillment_proof_receipts AS r
		ON r.proof_id = p.id AND r.tx_hash = p.receipt_tx_hash AND r.block_hash = p.receipt_block_hash `+predicate, args...).Scan(
		&p.Key, &p.Call.ChainID, &p.Call.Sender, &p.Call.Target, &p.Call.Value, &gasLimit,
		&p.Call.Data, &p.Expected, &nonce, &signedHash, &signedBytes, &cancellationHash, &cancellationBytes,
		&p.Broadcast, &p.Canceled, &txHash, &blockHash, &blockNumber, &success, &raw)
	if err != nil {
		return Proof{}, noRows(err, ErrNotFound)
	}
	p.Call.GasLimit, err = strconv.ParseUint(gasLimit, 10, 64)
	if err != nil {
		return Proof{}, fmt.Errorf("read prepared proof gas limit: %w", err)
	}
	if nonce != nil {
		n, err := strconv.ParseUint(*nonce, 10, 64)
		if err != nil {
			return Proof{}, fmt.Errorf("read assigned proof nonce: %w", err)
		}
		p.SenderNonce = &n
	}
	if signedHash != nil {
		p.Signed = &store.SignedTx{Hash: *signedHash, Raw: signedBytes}
	}
	if cancellationHash != nil {
		p.Cancellation = &store.SignedTx{Hash: *cancellationHash, Raw: cancellationBytes}
	}
	if txHash != nil {
		n, err := strconv.ParseUint(*blockNumber, 10, 64)
		if err != nil {
			return Proof{}, fmt.Errorf("read proof receipt block number: %w", err)
		}
		p.Receipt = &ProofReceipt{TxHash: *txHash, BlockHash: *blockHash, BlockNumber: n, Success: success, Raw: raw}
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
	err = s.withLease(ctx, lease, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO rhizome_senders (chain_id, sender)
			VALUES ($1::text::numeric, $2) ON CONFLICT DO NOTHING`, call.ChainID, call.Sender); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO rhizome_fulfillment_proofs
			(scope, key, chain_id, sender, target, value, gas_limit, calldata, expected)
			VALUES ($1, $2, $3::text::numeric, $4, $5, $6::text::numeric, $7::text::numeric, $8, $9)
			ON CONFLICT (scope, key) DO NOTHING`, lease.Scope, key, call.ChainID, call.Sender, call.Target, call.Value,
			strconv.FormatUint(call.GasLimit, 10), call.Data, expected)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			saved = Proof{Key: key, Call: call, Expected: expected}
			return nil
		}
		saved, err = readProof(ctx, tx, `WHERE p.scope = $1 AND p.key = $2`, lease.Scope, key)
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

type proofState struct {
	id                                  pgtype.UUID
	chainID, sender                     string
	nonce, signedHash, cancellationHash *string
	receiptTx, receiptBlock             *string
	broadcast, canceled                 bool
}

func (s *Store) withProof(ctx context.Context, lease Lease, key string, apply func(pgx.Tx, proofState) error) error {
	return s.withLease(ctx, lease, func(tx pgx.Tx) error {
		// The scope fence serializes all application writes to this proof row.
		var p proofState
		err := tx.QueryRow(ctx, `SELECT id, chain_id::text, sender, sender_nonce::text, signed_hash,
			cancellation_hash, receipt_tx_hash, receipt_block_hash, broadcast, canceled
			FROM rhizome_fulfillment_proofs WHERE scope = $1 AND key = $2`, lease.Scope, key).Scan(
			&p.id, &p.chainID, &p.sender, &p.nonce, &p.signedHash, &p.cancellationHash, &p.receiptTx, &p.receiptBlock,
			&p.broadcast, &p.canceled)
		if err != nil {
			return noRows(err, ErrNotFound)
		}
		return apply(tx, p)
	})
}

// ReserveProofNonce assigns from the same lane as accepted AddPieces jobs.
// Reopened attempts retain their old nonce without disturbing newer reservations.
func (s *Store) ReserveProofNonce(ctx context.Context, lease Lease, key string, chainNext uint64) (uint64, error) {
	var nonce uint64
	err := s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if p.canceled {
			return ErrInvalid
		}
		if p.nonce != nil {
			n, err := strconv.ParseUint(*p.nonce, 10, 64)
			nonce = n
			return err
		}
		var floor, reservation *string
		if err := tx.QueryRow(ctx, `SELECT next_nonce::text, proof_reservation FROM rhizome_senders
			WHERE chain_id = $1::text::numeric AND sender = $2 FOR NO KEY UPDATE`, p.chainID, p.sender).Scan(&floor, &reservation); err != nil {
			return err
		}
		if reservation != nil {
			return ErrSenderBusy
		}
		// Use a fresh statement snapshot after taking the lock: an admission
		// may have published its reservation while this transaction waited.
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rhizome_admissions
			WHERE chain_id = $1::text::numeric AND sender = $2 AND reserved)`, p.chainID, p.sender).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrSenderBusy
		}
		nonce = chainNext
		if floor != nil {
			n, err := strconv.ParseUint(*floor, 10, 64)
			if err != nil {
				return fmt.Errorf("read sender nonce floor: %w", err)
			}
			nonce = max(nonce, n)
		}
		if nonce == math.MaxUint64 {
			return fmt.Errorf("%w: sender nonce exhausted", ErrInvalid)
		}
		if _, err := tx.Exec(ctx, `UPDATE rhizome_senders SET proof_reservation = $3::uuid::text
			WHERE chain_id = $1::text::numeric AND sender = $2`, p.chainID, p.sender, p.id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_proofs SET sender_nonce = $2::text::numeric WHERE id = $1`,
			p.id, strconv.FormatUint(nonce, 10))
		return err
	})
	if err != nil {
		return 0, err
	}
	return nonce, nil
}

func (s *Store) SaveProofSigned(ctx context.Context, lease Lease, key string, signed store.SignedTx) error {
	return s.saveSigned(ctx, lease, key, signed, false)
}

// SaveProofCancellation retains a same-nonce replacement separately from the
// original, so either hash can resolve the action after ambiguous submission.
func (s *Store) SaveProofCancellation(ctx context.Context, lease Lease, key string, signed store.SignedTx) error {
	return s.saveSigned(ctx, lease, key, signed, true)
}

func (s *Store) saveSigned(ctx context.Context, lease Lease, key string, signed store.SignedTx, cancellation bool) error {
	hash, err := hexWord(signed.Hash, 64)
	if err != nil {
		return err
	}
	if len(signed.Raw) == 0 {
		return fmt.Errorf("%w: empty signed transaction", ErrInvalid)
	}
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if p.nonce == nil || p.canceled || (cancellation && (!p.broadcast || hash == *p.signedHash)) {
			return ErrInvalid
		}
		savedHash := p.signedHash
		if cancellation {
			savedHash = p.cancellationHash
		}
		if savedHash != nil {
			if *savedHash != hash {
				return ErrConflict
			}
			query := `SELECT signed_bytes = $2 FROM rhizome_fulfillment_proofs WHERE id = $1`
			if cancellation {
				query = `SELECT cancellation_bytes = $2 FROM rhizome_fulfillment_proofs WHERE id = $1`
			}
			var same bool
			if err := tx.QueryRow(ctx, query, p.id, signed.Raw).Scan(&same); err != nil {
				return err
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		if p.receiptBlock != nil {
			return ErrInvalid
		}
		query := `UPDATE rhizome_fulfillment_proofs SET signed_hash = $2, signed_bytes = $3 WHERE id = $1`
		if cancellation {
			query = `UPDATE rhizome_fulfillment_proofs SET cancellation_hash = $2, cancellation_bytes = $3 WHERE id = $1`
		}
		_, err := tx.Exec(ctx, query, p.id, hash, signed.Raw)
		return err
	})
}

// MarkProofBroadcast records that the original may escape before the first RPC.
func (s *Store) MarkProofBroadcast(ctx context.Context, lease Lease, key string) error {
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if p.signedHash == nil || p.canceled || p.receiptBlock != nil {
			return ErrInvalid
		}
		if p.broadcast {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_proofs SET broadcast = true WHERE id = $1`, p.id)
		return err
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
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if !p.broadcast || (*p.signedHash != hash && (p.cancellationHash == nil || *p.cancellationHash != hash)) {
			return ErrInvalid
		}
		number := strconv.FormatUint(receipt.BlockNumber, 10)
		var inserted bool
		if p.receiptBlock == nil {
			tag, err := tx.Exec(ctx, `INSERT INTO rhizome_fulfillment_proof_receipts
				(proof_id, tx_hash, block_hash, block_number, success, raw)
				VALUES ($1, $2, $3, $4::text::numeric, $5, $6) ON CONFLICT (proof_id, tx_hash, block_hash) DO NOTHING`,
				p.id, hash, block, number, receipt.Success, receipt.Raw)
			if err != nil {
				return err
			}
			inserted = tag.RowsAffected() != 0
		} else if *p.receiptBlock != block || *p.receiptTx != hash {
			return ErrConflict
		}
		if !inserted {
			var match bool
			if err := tx.QueryRow(ctx, `SELECT block_number = $4::text::numeric AND success = $5
				FROM rhizome_fulfillment_proof_receipts WHERE proof_id = $1 AND tx_hash = $2 AND block_hash = $3`,
				p.id, hash, block, number, receipt.Success).Scan(&match); err != nil {
				return err
			}
			if !match {
				return ErrConflict
			}
		}
		if p.receiptBlock != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE rhizome_senders SET next_nonce = greatest(next_nonce, $3::text::numeric + 1),
			proof_reservation = CASE WHEN proof_reservation = $4::uuid::text THEN NULL ELSE proof_reservation END
			WHERE chain_id = $1::text::numeric AND sender = $2`, p.chainID, p.sender, *p.nonce, p.id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_proofs SET receipt_tx_hash = $2, receipt_block_hash = $3
			WHERE id = $1`, p.id, hash, block)
		return err
	})
}

// ClearProofReceipt retires only the named canonical pointer. The original and
// cancellation attempts, their nonce, and past receipt observations remain.
func (s *Store) ClearProofReceipt(ctx context.Context, lease Lease, key, blockHash string) error {
	block, err := hexWord(blockHash, 64)
	if err != nil {
		return err
	}
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if p.receiptBlock == nil {
			var known bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rhizome_fulfillment_proof_receipts
				WHERE proof_id = $1 AND block_hash = $2)`, p.id, block).Scan(&known); err != nil {
				return err
			}
			if known {
				return nil
			}
			return ErrConflict
		}
		if *p.receiptBlock != block {
			return ErrConflict
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_proofs SET receipt_tx_hash = NULL, receipt_block_hash = NULL
			WHERE id = $1`, p.id)
		return err
	})
}

// CancelProof drops only a definitely unescaped action without advancing the
// shared nonce floor. Signed bytes, if any, are retained but may not be issued.
func (s *Store) CancelProof(ctx context.Context, lease Lease, key string) error {
	return s.withProof(ctx, lease, key, func(tx pgx.Tx, p proofState) error {
		if p.broadcast {
			return ErrInvalid
		}
		if p.canceled {
			return nil
		}
		if p.nonce != nil {
			if _, err := tx.Exec(ctx, `UPDATE rhizome_senders SET proof_reservation = NULL
				WHERE chain_id = $1::text::numeric AND sender = $2 AND proof_reservation = $3::uuid::text`,
				p.chainID, p.sender, p.id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE rhizome_fulfillment_proofs SET canceled = true WHERE id = $1`, p.id)
		return err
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
