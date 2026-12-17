package txmanager

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/txmanager/internal/transactions"
	"github.com/filecoin-project/rhizome/internal/uint256"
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

// ErrCreationNotFound means the exact dataset creation is no longer applicable.
var ErrCreationNotFound = errors.New("txmanager: dataset creation not found")

type PublishedCreation struct {
	Pin             AppendCreation
	ClientDatasetID uint256.Int
	RequiredProfile string
}

// PublishedAppendCreation finds a unique applicable creation by its assigned
// ID. Applicability in PostgreSQL does not prove ancestry to the pinned view.
func (s *Store) PublishedAppendCreation(ctx context.Context, scope ExecutionScope, client, payer, payee string, datasetID uint64) (PublishedCreation, error) {
	row, err := publishedAppendCreation(ctx, s.q, scope, client, payer, payee, datasetID)
	if err != nil {
		return PublishedCreation{}, err
	}
	return PublishedCreation{
		Pin: AppendCreation{RequestID: row.CreationRequestID,
			Block: evm.View{BlockHash: common.HexToHash(row.CreationHash), BlockNumber: row.CreationBlock}},
		ClientDatasetID: row.ClientDatasetID, RequiredProfile: row.RequiredProfile,
	}, nil
}

func publishedAppendCreation(ctx context.Context, q *transactions.Queries, scope ExecutionScope, client, payer, payee string, datasetID uint64) (transactions.PublishedAppendCreationRow, error) {
	rows, err := q.PublishedAppendCreation(ctx, transactions.PublishedAppendCreationParams{
		ChainID: scope.ChainID, Fwss: scope.FWSS, Client: client, Payer: payer, Payee: payee,
		Sender: scope.Sender, Target: scope.Target, DatasetID: datasetID,
	})
	if err != nil {
		return transactions.PublishedAppendCreationRow{}, err
	}
	if len(rows) != 1 {
		return transactions.PublishedAppendCreationRow{}, ErrCreationNotFound
	}
	return rows[0], nil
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
