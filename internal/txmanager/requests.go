package txmanager

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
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

// Enqueue persists or recovers an exact call in the caller's acceptance transaction.
func (s *Store) Enqueue(ctx context.Context, tx pgx.Tx, id pgtype.UUID, caller string, operation, wake pgtype.UUID, call Call,
	fwss string, entryCount int32, datasetID *uint64) (pgtype.UUID, error) {
	return s.enqueue(ctx, tx, id, caller, "", operation, wake, call, fwss, entryCount, datasetID)
}

// EnqueueProof retains the original Proving call in its action transaction.
// The action and the request share a stable ID; wake identifies the dataset.
func (s *Store) EnqueueProof(ctx context.Context, tx pgx.Tx, id, wake pgtype.UUID, call Call, fwss, scope string) error {
	_, err := s.enqueue(ctx, tx, id, callerProving, scope, id, wake, call, fwss, 0, nil)
	return err
}

func (s *Store) enqueue(ctx context.Context, tx pgx.Tx, id pgtype.UUID, caller, scope string, operation, wake pgtype.UUID,
	call Call, fwss string, entryCount int32, datasetID *uint64) (pgtype.UUID, error) {
	q := s.q.WithTx(tx)
	if caller == CallerClient {
		bound, err := q.ClientAdmissionBound(ctx, transactions.ClientAdmissionBoundParams{
			AdmissionID: operation, RequestID: id, ChainID: call.ChainID, Fwss: fwss, WakeKey: wake,
		})
		if err != nil {
			return pgtype.UUID{}, err
		}
		if !bound {
			return pgtype.UUID{}, fmt.Errorf("%w: client transaction requires a matching admission and outcome wake", ErrInvalid)
		}
	}
	if err := chainevidence.EnsureBasis(ctx, tx, call.ChainID); err != nil {
		return pgtype.UUID{}, err
	}
	if err := senderlane.Ensure(ctx, tx, call.ChainID, call.Sender); err != nil {
		return pgtype.UUID{}, err
	}
	args := transactions.EnqueueParams{ID: id, CallerModule: caller, CallerScope: scope, CallerOperationID: operation, WakeKey: wake,
		ChainID: call.ChainID, Fwss: fwss, Sender: call.Sender, Target: call.Target, Value: call.Value, Calldata: call.Data,
		GasLimit: call.GasLimit, ExpectedEntryCount: entryCount, ExpectedDatasetID: datasetID}
	retained, err := q.Enqueue(ctx, args)
	if errors.Is(err, pgx.ErrNoRows) {
		retained, err = q.MatchEnqueue(ctx, transactions.MatchEnqueueParams(args))
		if errors.Is(err, pgx.ErrNoRows) {
			return pgtype.UUID{}, ErrConflict
		}
	}
	return retained, err
}

// FWSSClaim binds an on-chain nonce to the exact authorized create or add role.
type FWSSClaim struct {
	ChainID             int64
	FWSS, Payer, Role   string
	Nonce               uint256.Int
	AuthorizationDigest []byte
}

// ClaimFWSS claims the shared on-chain FWSS nonce space in key order. The
// caller rolls back its operation on conflict. Reclaiming the same binding is safe.
func ClaimFWSS(ctx context.Context, tx pgx.Tx, owner string, operationID pgtype.UUID, claims []FWSSClaim) error {
	ordered := make([]transactions.ClaimFWSSParams, len(claims))
	for i, claim := range claims {
		fwss, err := hexWord(claim.FWSS, 40)
		if err != nil {
			return err
		}
		payer, err := hexWord(claim.Payer, 40)
		if err != nil {
			return err
		}
		ordered[i] = transactions.ClaimFWSSParams{ChainID: claim.ChainID, Fwss: fwss, Payer: payer, Nonce: claim.Nonce,
			OwnerModule: owner, OperationID: operationID, Role: claim.Role, AuthorizationDigest: claim.AuthorizationDigest}
	}
	slices.SortFunc(ordered, func(a, b transactions.ClaimFWSSParams) int {
		if n := cmp.Compare(a.ChainID, b.ChainID); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Fwss, b.Fwss); n != 0 {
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
		if n != 0 {
			continue
		}
		retained, err := q.FWSSOwner(ctx, transactions.FWSSOwnerParams{ChainID: claim.ChainID, Fwss: claim.Fwss, Payer: claim.Payer, Nonce: claim.Nonce})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if retained.OwnerModule != owner || retained.OperationID != operationID || retained.Role != claim.Role ||
			!bytes.Equal(retained.AuthorizationDigest, claim.AuthorizationDigest) {
			return ErrConflict
		}
	}
	return nil
}

// FWSSOwner resolves a normalized nonce key without changing the owner.
func (s *Store) FWSSOwner(ctx context.Context, chainID int64, fwss, payer string, nonce uint256.Int) (string, pgtype.UUID, error) {
	row, err := s.q.FWSSOwner(ctx, transactions.FWSSOwnerParams{ChainID: chainID, Fwss: fwss, Payer: payer, Nonce: nonce})
	return row.OwnerModule, row.OperationID, err
}

func (s *Store) FirstHash(ctx context.Context, id pgtype.UUID) (string, error) {
	return s.q.FirstHash(ctx, id)
}

// Outcome is the current applicable transaction evidence. When revalidation is
// required the caller must leave its applied revision and domain decision unchanged.
type Outcome struct {
	Revision, InclusionRevision int64
	Receipt                     *Receipt
	Stopped, Canceled           bool
	RevalidationRequired        bool
}

// Basis is the chain reconciliation token locked for an outcome application.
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

// LockBasis must precede caller domain locks and the request lock.
func (s *Store) LockBasis(ctx context.Context, tx pgx.Tx, chainID int64) (Basis, error) {
	branch, err := chainevidence.ShareBasis(ctx, tx, chainID)
	return Basis{chainID: chainID, branch: branch}, err
}

func (s *Store) ReadOutcome(ctx context.Context, tx pgx.Tx, id pgtype.UUID, basis Basis) (Outcome, error) {
	q := s.q.WithTx(tx)
	if _, err := q.LockOutcomeRequest(ctx, id); err != nil {
		return Outcome{}, err
	}
	row, err := q.ReadRequest(ctx, id)
	if err != nil {
		return Outcome{}, err
	}
	if row.ChainID != basis.chainID || row.Branch != basis.branch {
		return Outcome{}, fmt.Errorf("%w: request does not match the locked chain basis", ErrInvalid)
	}
	return readOutcome(row), nil
}

// Request projects the exact call, original hash and current applicable outcome.
type Request struct {
	CallerModule string
	OperationID  pgtype.UUID
	State        string
	Call         Call
	Signed       *SignedTx
	Outcome      Outcome
}

func (s *Store) GetRequest(ctx context.Context, id pgtype.UUID) (Request, error) {
	row, err := s.q.ReadRequest(ctx, id)
	if err != nil {
		return Request{}, err
	}
	outcome := readOutcome(row)
	state := row.State
	if outcome.RevalidationRequired {
		state = "submitted"
	}
	req := Request{CallerModule: row.CallerModule, OperationID: row.CallerOperationID, State: state, Outcome: outcome, Call: readCall(row)}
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

func readOutcome(row transactions.ReadRequestRow) Outcome {
	o := Outcome{Revision: row.OutcomeRevision, InclusionRevision: row.InclusionRevision.Int64, Stopped: row.State == "stopped"}
	if !row.BlockHash.Valid {
		return o
	}
	if row.ValidatedBranch.Int64 != row.Branch {
		return Outcome{RevalidationRequired: true}
	}
	o.Canceled = row.State == "canceled"
	o.Receipt = &Receipt{TxHash: row.ReceiptTxHash.String, BlockHash: row.BlockHash.String, BlockNumber: *row.BlockNumber, Success: row.Success.Bool,
		DatasetID: row.DatasetID, PieceIDs: row.PieceIds, Raw: row.Raw}
	return o
}
