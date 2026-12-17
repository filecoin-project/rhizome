package evm

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// AppendBinding identifies the exact creation and payer route accepted for an
// append. The verifier's numeric dataset ID alone can be reused on a fork.
type AppendBinding struct {
	DatasetID       uint64
	ClientDatasetID uint256.Int
	Payer, Payee    common.Address
	Creation        View
}

func (a *Adapter) readAppendDataset(ctx context.Context, view View, datasetID uint64, payer common.Address) (uint256.Int, error) {
	setID := new(big.Int).SetUint64(datasetID)
	listener, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
		chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetListener(setID)}, contractevents.PDP.UnpackGetDataSetListener)
	if err != nil {
		if dataSetNotLive(err) {
			return uint256.Int{}, fmt.Errorf("%w: append dataset is not live", ErrInvalidRequest)
		}
		return uint256.Int{}, err
	}
	if listener != a.cfg.FWSS {
		return uint256.Int{}, fmt.Errorf("%w: dataset listener is not the configured FWSS", ErrInvalidRequest)
	}
	info, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
		chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.FWSS, Data: contractevents.FWSS.PackGetDataSet(setID)}, contractevents.FWSS.UnpackGetDataSet)
	if err != nil {
		return uint256.Int{}, err
	}
	if !matchesUint64(info.DataSetId, datasetID) || info.PdpRailId.Sign() == 0 || info.Payer != payer ||
		info.Payee != a.cfg.Payee || info.ServiceProvider != a.cfg.Sender {
		return uint256.Int{}, fmt.Errorf("%w: dataset does not belong to this payer and provider route", ErrInvalidRequest)
	}
	provider, err := chainevidence.ReadContract(ctx, a.client.Client(), view.BlockHash,
		chainevidence.ReadCall{From: a.cfg.Sender, To: a.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetStorageProvider(setID)}, contractevents.PDP.UnpackGetDataSetStorageProvider)
	if err != nil {
		return uint256.Int{}, err
	}
	if provider.Arg0 != a.cfg.Sender {
		return uint256.Int{}, fmt.Errorf("%w: verifier dataset has a different storage provider", ErrInvalidRequest)
	}
	clientID, ok := uint256.FromBig(info.ClientDataSetId)
	if !ok {
		return uint256.Int{}, errors.New("invalid FWSS client dataset ID")
	}
	return clientID, nil
}

// CreationLookup resolves the tracked creation and its placement profile for
// the client-chosen ID on the pinned view. A nil inclusion without an error
// means there is no matching successful creation.
type CreationLookup func(context.Context, View, uint256.Int) (*Inclusion, string, error)

func (a *Adapter) resolveAppendCreation(ctx context.Context, view View, datasetID uint64, payer common.Address, clientID uint256.Int, lookup CreationLookup) (AppendBinding, string, error) {
	creation, profile, err := lookup(ctx, view, clientID)
	if err != nil {
		return AppendBinding{}, "", err
	}
	if creation == nil || !creation.Success || creation.DataSetID == nil || *creation.DataSetID != datasetID {
		return AppendBinding{}, "", fmt.Errorf("%w: no matching canonical local creation for append", ErrInvalidRequest)
	}
	// On the pinned branch the verifier does not reuse dataset IDs, so the
	// correlated creation and the live route identify the same dataset.
	return AppendBinding{DatasetID: datasetID, ClientDatasetID: clientID, Payer: payer, Payee: a.cfg.Payee,
		Creation: View{BlockNumber: creation.BlockNumber, BlockHash: creation.BlockHash}}, profile, nil
}

// IsAncestor checks ancestry relative to the exact pinned canonical view.
func (a *Adapter) IsAncestor(ctx context.Context, view, ancestor View) (bool, error) {
	return chainevidence.IsAncestor(ctx, a.client.Client(), view, ancestor)
}

// CheckAppend revalidates the original creation and the live payer route before
// transmission. Uncertainty is not evidence that the binding changed.
func (a *Adapter) CheckAppend(ctx context.Context, pin AppendBinding) (bool, error) {
	if pin.Payee != a.cfg.Payee {
		return false, nil
	}
	view, err := a.latestView(ctx)
	if err != nil {
		return false, err
	}
	if view.BlockNumber < pin.Creation.BlockNumber {
		return false, errors.New("chain view does not reach retained append creation")
	}
	ancestor, err := a.IsAncestor(ctx, view, pin.Creation)
	if err != nil || !ancestor {
		return false, err
	}
	clientID, err := a.readAppendDataset(ctx, view, pin.DatasetID, pin.Payer)
	if err != nil && !errors.Is(err, ErrInvalidRequest) {
		return false, err
	}
	return err == nil && clientID == pin.ClientDatasetID, nil
}

// CheckAppendInclusion checks lineage rather than current live state, which
// may legitimately change after an append. A canonical success on a different
// incarnation is not success of the accepted operation.
func (a *Adapter) CheckAppendInclusion(ctx context.Context, pin AppendBinding, included *Inclusion) (bool, error) {
	if included.DataSetID == nil || *included.DataSetID != pin.DatasetID {
		return false, errors.New("append receipt contradicts the retained dataset ID")
	}
	return a.IsAncestor(ctx, View{BlockNumber: included.BlockNumber, BlockHash: included.BlockHash}, pin.Creation)
}
