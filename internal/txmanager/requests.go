package txmanager

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/txmanager/senderlane"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Call is the exact unsigned transaction retained for execution.
type Call struct {
	ChainID, Sender, Target, Value string
	GasLimit                       uint64
	Data                           []byte
}

// ExecutionScope is a retained transaction's configured deployment and
// signing identity. Changing a sender would strand its durable attempts.
type ExecutionScope struct {
	ChainID, FWSS, Sender, Target string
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
	entryCount int32, datasetID string) (pgtype.UUID, error) {
	return s.enqueue(ctx, tx, id, caller, "", operation, wake, call, entryCount, datasetID)
}

// EnqueueProof retains the original Proving call in its action transaction.
// The action and the request share a stable ID; wake identifies the dataset.
func (s *Store) EnqueueProof(ctx context.Context, tx pgx.Tx, id, wake pgtype.UUID, call Call, scope string) error {
	_, err := s.enqueue(ctx, tx, id, callerProving, scope, id, wake, call, 0, "")
	return err
}

func (s *Store) enqueue(ctx context.Context, tx pgx.Tx, id pgtype.UUID, caller, scope string, operation, wake pgtype.UUID,
	call Call, entryCount int32, datasetID string) (pgtype.UUID, error) {
	q := s.q.WithTx(tx)
	if err := chainevidence.EnsureBasis(ctx, tx, call.ChainID); err != nil {
		return pgtype.UUID{}, err
	}
	if err := senderlane.Ensure(ctx, tx, call.ChainID, call.Sender); err != nil {
		return pgtype.UUID{}, err
	}
	args := transactions.EnqueueParams{ID: id, CallerModule: caller, CallerScope: scope, CallerOperationID: operation, WakeKey: wake,
		ChainID: call.ChainID, Sender: call.Sender, Target: call.Target, Value: call.Value, Calldata: call.Data,
		GasLimit: postgres.NumericFromUint64(call.GasLimit), ExpectedEntryCount: entryCount, ExpectedDatasetID: datasetID}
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
	ChainID, FWSS, Payer, Nonce, Role string
	AuthorizationDigest               []byte
}

// ClaimFWSS claims the shared on-chain FWSS nonce space in key order. The
// caller rolls back its operation on conflict. Reclaiming the same binding is safe.
func ClaimFWSS(ctx context.Context, tx pgx.Tx, owner string, operationID pgtype.UUID, claims []FWSSClaim) error {
	ordered := make([]transactions.ClaimFWSSParams, len(claims))
	for i, claim := range claims {
		chain, err := uint256(claim.ChainID)
		if err != nil {
			return err
		}
		fwss, err := hexWord(claim.FWSS, 40)
		if err != nil {
			return err
		}
		payer, err := hexWord(claim.Payer, 40)
		if err != nil {
			return err
		}
		nonce, err := uint256(claim.Nonce)
		if err != nil {
			return err
		}
		ordered[i] = transactions.ClaimFWSSParams{ChainID: chain, Fwss: fwss, Payer: payer, Nonce: nonce,
			OwnerModule: owner, OperationID: operationID, Role: claim.Role, AuthorizationDigest: claim.AuthorizationDigest}
	}
	slices.SortFunc(ordered, func(a, b transactions.ClaimFWSSParams) int {
		if n := compareDecimal(a.ChainID, b.ChainID); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Fwss, b.Fwss); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Payer, b.Payer); n != 0 {
			return n
		}
		return compareDecimal(a.Nonce, b.Nonce)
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

func compareDecimal(a, b string) int {
	if n := cmp.Compare(len(a), len(b)); n != 0 {
		return n
	}
	return cmp.Compare(a, b)
}

// FWSSOwner resolves a normalized nonce key without changing the owner.
func (s *Store) FWSSOwner(ctx context.Context, chainID, fwss, payer, nonce string) (string, pgtype.UUID, error) {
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
	chainID string
	branch  int64
}

// CurrentBasis captures a branch token before external planning. LockBasis
// must return the same token before the caller persists its plan.
func (s *Store) CurrentBasis(ctx context.Context, chainID string) (Basis, error) {
	branch, err := s.q.CurrentBasis(ctx, chainID)
	return Basis{chainID: chainID, branch: branch}, err
}

// LockBasis must precede caller domain locks and the request lock.
func (s *Store) LockBasis(ctx context.Context, tx pgx.Tx, chainID string) (Basis, error) {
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
	return readOutcome(row)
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
	gas, err := postgres.NumericToUint64(row.GasLimit)
	if err != nil {
		return Request{}, fmt.Errorf("read gas limit: %w", err)
	}
	outcome, err := readOutcome(row)
	if err != nil {
		return Request{}, err
	}
	state := row.State
	if outcome.RevalidationRequired {
		state = "submitted"
	}
	req := Request{CallerModule: row.CallerModule, OperationID: row.CallerOperationID, State: state, Outcome: outcome,
		Call: Call{ChainID: row.ChainID, Sender: row.Sender, Target: row.Target, Value: row.Value, GasLimit: gas, Data: row.Calldata}}
	if row.SignedHash.Valid {
		req.Signed = &SignedTx{Hash: row.SignedHash.String, Raw: row.SignedBytes}
	}
	return req, nil
}

func (s *Store) RequestByHash(ctx context.Context, chainID, hash string) (Request, error) {
	id, err := s.q.FindRequestByHash(ctx, transactions.FindRequestByHashParams{ChainID: chainID, Hash: hash})
	if err != nil {
		return Request{}, err
	}
	return s.GetRequest(ctx, id)
}

func readOutcome(row transactions.ReadRequestRow) (Outcome, error) {
	o := Outcome{Revision: row.OutcomeRevision, InclusionRevision: row.InclusionRevision.Int64, Stopped: row.State == "stopped"}
	if !row.BlockHash.Valid {
		return o, nil
	}
	if row.ValidatedBranch.Int64 != row.Branch {
		return Outcome{RevalidationRequired: true}, nil
	}
	number, err := postgres.NumericToUint64(row.BlockNumber)
	if err != nil {
		return Outcome{}, fmt.Errorf("read receipt block number: %w", err)
	}
	o.Canceled = row.State == "canceled"
	o.Receipt = &Receipt{TxHash: row.ReceiptTxHash.String, BlockHash: row.BlockHash.String, BlockNumber: number, Success: row.Success.Bool,
		DatasetID: row.DatasetID, PieceIDs: row.PieceIds, Raw: row.Raw}
	return o, nil
}
