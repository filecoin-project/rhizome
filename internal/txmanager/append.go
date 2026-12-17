package txmanager

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/uint256"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AppendCreation identifies a stable managed creation request and the original
// block at which it was observed for this append.
type AppendCreation struct {
	RequestID pgtype.UUID
	Block     evm.View
}

type AppendPrecondition struct {
	Creation        AppendCreation
	ClientDatasetID uint256.Int
	Payer, Payee    common.Address
}

type creationChain interface {
	IsAncestor(context.Context, evm.View, evm.View) (bool, error)
	Receipt(context.Context, evm.Signed, uint64, []byte, uint256.Int) (*evm.Inclusion, error)
}

// ResolveCreation reads only this request's applicable published outcome. If
// it has none on the pinned view, observe the exact original signed attempt
// without updating any Tx state or waiting for the worker to publish.
func (s *Store) ResolveCreation(ctx context.Context, id pgtype.UUID, view evm.View, chain creationChain) (*evm.Inclusion, error) {
	row, err := s.q.TrackedCreationOutcome(ctx, id)
	if err == nil {
		included := evm.View{BlockHash: common.HexToHash(row.BlockHash), BlockNumber: row.BlockNumber}
		applicable, err := chain.IsAncestor(ctx, view, included)
		if err != nil {
			return nil, err
		}
		if applicable {
			if !row.Success {
				return nil, nil
			}
			return &evm.Inclusion{BlockHash: included.BlockHash, BlockNumber: included.BlockNumber,
				Success: true, DataSetID: row.DatasetID}, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	attempt, err := s.q.TrackedCreationAttempt(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	signed := evm.Signed{Hash: common.HexToHash(attempt.SignedHash), Raw: attempt.SignedBytes}
	inclusion, err := chain.Receipt(ctx, signed, *attempt.SenderNonce, attempt.Calldata, attempt.Value)
	if err != nil || inclusion == nil || !inclusion.Success {
		return nil, err
	}
	applicable, err := chain.IsAncestor(ctx, view, evm.View{BlockHash: inclusion.BlockHash, BlockNumber: inclusion.BlockNumber})
	if err != nil || !applicable {
		return nil, err
	}
	return inclusion, nil
}

func readAppendCreation(ctx context.Context, row *transactions.ReadRequestRow) *AppendCreation {
	if row.CallerModule != CallerClient || row.ExpectedDatasetID == nil {
		return nil
	}
	assert.That(ctx, row.AppendCreationRequestID.Valid && row.AppendCreationBlock != nil && row.AppendCreationHash.Valid,
		"retained append has its original creation request and block", "operation_id", row.ID)
	assert.That(ctx, row.AppendDatasetBound, "retained append is bound to its client dataset", "operation_id", row.ID)
	return &AppendCreation{RequestID: row.AppendCreationRequestID,
		Block: evm.View{BlockHash: common.HexToHash(row.AppendCreationHash.String), BlockNumber: *row.AppendCreationBlock}}
}

func appendBinding(ctx context.Context, row *transactions.ReadRequestRow) *evm.AppendBinding {
	creation := readAppendCreation(ctx, row)
	if creation == nil {
		return nil
	}
	return &evm.AppendBinding{DatasetID: *row.ExpectedDatasetID, ClientDatasetID: row.AppendClientDatasetID,
		Payer: common.HexToAddress(row.AppendPayer), Payee: common.HexToAddress(row.AppendPayee), Creation: creation.Block}
}
