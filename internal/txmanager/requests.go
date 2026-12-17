package txmanager

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Call is the exact unsigned transaction retained for execution.
type Call struct {
	ChainID        int64
	Sender, Target string
	Value          uint256.Int
	GasLimit       uint64
	Data           []byte
}

// ExecutionScope is a retained transaction's configured deployment and
// signing identity. Changing a sender would strand its durable attempts.
type ExecutionScope struct {
	ChainID              int64
	FWSS, Sender, Target string
}

func (s *Store) RequiredScopes(ctx context.Context) ([]ExecutionScope, error) {
	rows, err := s.q.RequiredScopes(ctx)
	if err != nil {
		return nil, err
	}
	scopes := make([]ExecutionScope, len(rows))
	for i, row := range rows {
		scopes[i] = ExecutionScope{ChainID: row.ChainID, FWSS: row.Fwss, Sender: row.Sender, Target: row.Target}
	}
	return scopes, nil
}

// EnqueueClient stores the exact call under the new admission's ID in the acceptance transaction.
// For an append, the transaction must hold the shared lock from LockBasis.
func (s *Store) EnqueueClient(ctx context.Context, tx pgx.Tx, id, wake pgtype.UUID, call Call,
	fwss string, entryCount int32, datasetID *uint64, appendPin *AppendPrecondition) error {
	return s.enqueue(ctx, tx, id, CallerClient, wake, call, fwss, entryCount, datasetID, appendPin)
}

// EnqueueProof retains the original Proving call in its action transaction.
// The action and the request share a stable ID; wake identifies the dataset.
func (s *Store) EnqueueProof(ctx context.Context, tx pgx.Tx, id, wake pgtype.UUID, call Call, fwss string) error {
	return s.enqueue(ctx, tx, id, CallerProving, wake, call, fwss, 0, nil, nil)
}

func (s *Store) enqueue(ctx context.Context, tx pgx.Tx, id pgtype.UUID, caller string, wake pgtype.UUID,
	call Call, fwss string, entryCount int32, datasetID *uint64, appendPin *AppendPrecondition) error {
	q := s.q.WithTx(tx)
	if (appendPin != nil) != (caller == CallerClient && datasetID != nil) {
		return fmt.Errorf("%w: Client append requires its original creation", ErrInvalid)
	}
	var client string
	if caller == CallerClient {
		var err error
		client, err = q.BoundAdmissionClient(ctx, transactions.BoundAdmissionClientParams{
			ID: id, ChainID: call.ChainID, Fwss: fwss, WakeKey: wake, IsAppend: appendPin != nil,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: client transaction requires its exact admission and dataset", ErrInvalid)
		}
		if err != nil {
			return err
		}
	}
	if caller == CallerProving {
		bound, err := q.ProofActionBound(ctx, transactions.ProofActionBoundParams{
			ID: id, WakeKey: wake, ChainID: call.ChainID, Fwss: fwss,
		})
		if err != nil {
			return err
		}
		if !bound {
			return fmt.Errorf("%w: proof transaction requires its exact action and dataset work", ErrInvalid)
		}
	}
	if err := q.EnsureSender(ctx, transactions.EnsureSenderParams{ChainID: call.ChainID, Sender: call.Sender}); err != nil {
		return err
	}
	args := transactions.EnqueueParams{ID: id, CallerModule: caller, WakeKey: wake,
		ChainID: call.ChainID, Sender: call.Sender, Target: call.Target, Value: call.Value, Calldata: call.Data,
		GasLimit: call.GasLimit, ExpectedEntryCount: entryCount, ExpectedDatasetID: datasetID}
	if appendPin != nil {
		creation := &appendPin.Creation
		hash := creation.Block.BlockHash.Hex()
		// The shared basis lock fences branch changes. This read orders the
		// append against publications on the same branch.
		row, err := publishedAppendCreation(ctx, q, ExecutionScope{ChainID: call.ChainID, FWSS: fwss, Sender: call.Sender, Target: call.Target},
			client, strings.ToLower(appendPin.Payer.Hex()), strings.ToLower(appendPin.Payee.Hex()), *datasetID)
		if err != nil {
			return err
		}
		if row.DatasetRef != wake || row.ClientDatasetID != appendPin.ClientDatasetID ||
			row.CreationRequestID != creation.RequestID || row.CreationBlock != creation.Block.BlockNumber || row.CreationHash != hash {
			return ErrCreationNotFound
		}
		args.AppendCreationRequestID = creation.RequestID
		args.AppendCreationBlock = &creation.Block.BlockNumber
		args.AppendCreationHash = pgtype.Text{String: hash, Valid: true}
	}
	count, err := q.Enqueue(ctx, args)
	if err == nil && count == 0 {
		return ErrConflict
	}
	return err
}

// FWSSClaim identifies an on-chain nonce to reserve for a create or add role.
type FWSSClaim struct {
	ChainID     int64
	Payer, Role string
	Nonce       uint256.Int
}

// ClaimFWSS reserves shared (chain, payer, nonce) keys in key order. An existing
// key or operation role always conflicts. The caller rolls back on conflict.
func ClaimFWSS(ctx context.Context, tx pgx.Tx, owner string, operationID pgtype.UUID, claims []FWSSClaim) error {
	ordered := make([]transactions.ClaimFWSSParams, len(claims))
	for i, claim := range claims {
		payer, err := hexWord(claim.Payer, 40)
		if err != nil {
			return err
		}
		ordered[i] = transactions.ClaimFWSSParams{ChainID: claim.ChainID, Payer: payer, Nonce: claim.Nonce,
			OwnerModule: owner, OperationID: operationID, Role: claim.Role}
	}
	slices.SortFunc(ordered, func(a, b transactions.ClaimFWSSParams) int {
		if n := cmp.Compare(a.ChainID, b.ChainID); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Payer, b.Payer); n != 0 {
			return n
		}
		return a.Nonce.Cmp(b.Nonce)
	})
	q := transactions.New(tx)
	for _, claim := range ordered {
		n, err := q.ClaimFWSS(ctx, claim)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrConflict
		}
	}
	return nil
}

type FWSSNonceOwner struct {
	Module, Role string
	ID           pgtype.UUID
}

// FWSSOwner resolves an existing reservation by its normalized nonce key.
func (s *Store) FWSSOwner(ctx context.Context, chainID int64, payer string, nonce uint256.Int) (FWSSNonceOwner, error) {
	row, err := s.q.FWSSOwner(ctx, transactions.FWSSOwnerParams{ChainID: chainID, Payer: payer, Nonce: nonce})
	return FWSSNonceOwner{Module: row.OwnerModule, Role: row.Role, ID: row.OperationID}, err
}

func (s *Store) FirstHash(ctx context.Context, id pgtype.UUID) (string, error) {
	row, err := s.q.FirstHash(ctx, id)
	if err == nil && row.Hash == "" && row.Stopped {
		return "", ErrStopped
	}
	return row.Hash, err
}

// Outcome is the current applicable transaction evidence.
type Outcome struct {
	Receipt              *Receipt
	Stopped, Canceled    bool
	RevalidationRequired bool
}

// Basis identifies a chain's current reconciliation branch.
type Basis struct {
	chainID int64
	branch  int64
}

// CurrentBasis captures a branch token before external planning. LockBasis
// must return the same token before the caller persists its plan.
func (s *Store) CurrentBasis(ctx context.Context, chainID int64) (Basis, error) {
	branch, err := s.q.CurrentBasis(ctx, chainID)
	return Basis{chainID: chainID, branch: branch}, err
}

// LockBasis must precede caller domain locks.
func (s *Store) LockBasis(ctx context.Context, tx pgx.Tx, chainID int64) (Basis, error) {
	branch, err := chainevidence.ShareBasis(ctx, tx, chainID)
	return Basis{chainID: chainID, branch: branch}, err
}

// Request projects the exact call, original hash and current applicable outcome.
type Request struct {
	CallerModule   string
	ID             pgtype.UUID
	Call           Call
	Signed         *SignedTx
	Outcome        Outcome
	AppendCreation *AppendCreation
}

func (s *Store) GetRequest(ctx context.Context, id pgtype.UUID) (Request, error) {
	row, err := s.q.ReadRequest(ctx, id)
	if err != nil {
		return Request{}, err
	}
	req := Request{CallerModule: row.CallerModule, ID: row.ID, Outcome: readOutcome(ctx, row),
		Call: readCall(row), AppendCreation: readAppendCreation(ctx, &row)}
	if row.SignedHash.Valid {
		req.Signed = &SignedTx{Hash: row.SignedHash.String, Raw: row.SignedBytes}
	}
	return req, nil
}

func (s *Store) RequestByHash(ctx context.Context, chainID int64, hash string) (Request, error) {
	id, err := s.q.FindRequestByHash(ctx, transactions.FindRequestByHashParams{ChainID: chainID, Hash: hash})
	if err != nil {
		return Request{}, err
	}
	return s.GetRequest(ctx, id)
}

func readCall(row transactions.ReadRequestRow) Call {
	return Call{ChainID: row.ChainID, Sender: row.Sender, Target: row.Target, Value: row.Value,
		GasLimit: row.GasLimit, Data: row.Calldata}
}

func readReceiptBlock(ctx context.Context, row *transactions.ReadRequestRow) receiptBlock {
	assert.That(ctx, row.BlockNumber != nil, "retained receipt has a block number", "operation_id", row.ID)
	return receiptBlock{BlockHash: row.BlockHash.String, BlockNumber: *row.BlockNumber}
}

func readOutcome(ctx context.Context, row transactions.ReadRequestRow) Outcome {
	o := Outcome{Stopped: row.State == "stopped"}
	if !row.BlockHash.Valid {
		return o
	}
	if !row.ReceiptApplies {
		return Outcome{RevalidationRequired: true}
	}
	o.Canceled = row.State == "canceled"
	var pieces []uint64
	if row.ReceiptFirstPieceID != nil {
		assert.That(ctx, row.ExpectedEntryCount > 0, "retained piece assignment has a positive entry count", "operation_id", row.ID)
		assert.That(ctx, uint64(row.ExpectedEntryCount-1) <= math.MaxUint64-*row.ReceiptFirstPieceID,
			"retained piece assignment fits in uint64", "operation_id", row.ID, "entry_count", row.ExpectedEntryCount)
		pieces = make([]uint64, row.ExpectedEntryCount)
		for i := range pieces {
			pieces[i] = *row.ReceiptFirstPieceID + uint64(i)
		}
	}
	block := readReceiptBlock(ctx, &row)
	o.Receipt = &Receipt{TxHash: row.ReceiptTxHash, BlockHash: block.BlockHash, BlockNumber: block.BlockNumber,
		Success: row.State == "confirmed", DatasetID: row.DatasetID, PieceIDs: pieces}
	return o
}
