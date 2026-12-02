package txmanager

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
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
	Receipt(context.Context, common.Hash, []byte, uint256.Int) (*evm.Inclusion, error)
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
	inclusion, err := chain.Receipt(ctx, common.HexToHash(attempt.SignedHash), attempt.Calldata, attempt.Value)
	if err != nil || inclusion == nil || !inclusion.Success {
		return nil, err
	}
	applicable, err := chain.IsAncestor(ctx, view, evm.View{BlockHash: inclusion.BlockHash, BlockNumber: inclusion.BlockNumber})
	if err != nil || !applicable {
		return nil, err
	}
	return inclusion, nil
}

func readAppendCreation(row *transactions.ReadRequestRow) (*AppendCreation, error) {
	if row.CallerModule != CallerClient || row.ExpectedDatasetID == nil {
		return nil, nil
	}
	if !row.AppendCreationRequestID.Valid || row.AppendCreationBlock == nil ||
		!row.AppendCreationHash.Valid || !row.AppendDatasetBound {
		return nil, fmt.Errorf("%w: append request %s lacks its original creation or dataset binding", ErrInvalid, row.ID.String())
	}
	return &AppendCreation{RequestID: row.AppendCreationRequestID,
		Block: evm.View{BlockHash: common.HexToHash(row.AppendCreationHash.String), BlockNumber: *row.AppendCreationBlock}}, nil
}

func appendBinding(row *transactions.ReadRequestRow) (*evm.AppendBinding, error) {
	creation, err := readAppendCreation(row)
	if err != nil || creation == nil {
		return nil, err
	}
	return &evm.AppendBinding{DatasetID: *row.ExpectedDatasetID, ClientDatasetID: row.AppendClientDatasetID,
		Payer: common.HexToAddress(row.AppendPayer), Payee: common.HexToAddress(row.AppendPayee), Creation: creation.Block}, nil
}
