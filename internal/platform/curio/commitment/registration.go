package commitment

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// VerifiedRegistration identifies an operator-provisioned dataset on cfg's backend chain.
// Its inclusion describes the creation only, not any piece assignments.
type VerifiedRegistration struct {
	Inclusion
	ProviderID   uint64
	Payer, Payee common.Address
	Profile      string
}

// VerifyRegistration verifies the exact creation and current binding of an
// operator-provisioned dataset. It uses no signer or provider API.
func VerifyRegistration(ctx context.Context, cfg Config, txHash common.Hash, datasetID, providerID uint64) (VerifiedRegistration, error) {
	if txHash == (common.Hash{}) || datasetID == 0 || providerID == 0 {
		return VerifiedRegistration{}, errors.New("registration requires a creation transaction hash, verifier dataset ID, and FWSS provider ID")
	}
	if cfg.RPCURL == "" || cfg.ChainID == nil || cfg.ChainID.Sign() <= 0 || cfg.Verifier == (common.Address{}) ||
		cfg.FWSS == (common.Address{}) || cfg.Payer == (common.Address{}) || cfg.Payee == (common.Address{}) || cfg.Payer == cfg.Payee {
		return VerifiedRegistration{}, errors.New("registration requires the pinned backend chain, verifier, FWSS, and distinct payer and payee")
	}
	if cfg.Depth == 0 {
		cfg.Depth = 2
	}
	chain, err := ethclient.DialContext(ctx, cfg.RPCURL)
	if err != nil {
		return VerifiedRegistration{}, fmt.Errorf("dial backend chain: %w", err)
	}
	defer chain.Close()
	id, err := chain.ChainID(ctx)
	if err != nil {
		return VerifiedRegistration{}, fmt.Errorf("read backend chain ID: %w", err)
	}
	if id.Cmp(cfg.ChainID) != 0 {
		return VerifiedRegistration{}, fmt.Errorf("backend chain ID %s does not match configured chain ID %s", id, cfg.ChainID)
	}
	c := Client{cfg: cfg, chain: chain.Client()}
	return c.verifyRegistration(ctx, txHash, datasetID, providerID)
}

func (c *Client) verifyRegistration(ctx context.Context, txHash common.Hash, datasetID, providerID uint64) (VerifiedRegistration, error) {
	var receipt *struct {
		confirmationReceipt
		Logs []*types.Log `json:"logs"`
	}
	if err := c.chain.CallContext(ctx, &receipt, "eth_getTransactionReceipt", txHash); err != nil {
		return VerifiedRegistration{}, fmt.Errorf("read backend creation receipt: %w", err)
	}
	if receipt == nil {
		return VerifiedRegistration{}, ErrDatasetNotReady
	}
	creation, err := c.canonicalReceiptBlock(ctx, txHash, &receipt.confirmationReceipt)
	if err != nil {
		return VerifiedRegistration{}, err
	}
	if creation == nil {
		return VerifiedRegistration{}, ErrDatasetNotReady
	}
	height := uint64(*creation.Number)
	head, err := c.head(ctx)
	if err != nil {
		return VerifiedRegistration{}, err
	}
	if !c.isFinal(uint64(*head.Number), height) {
		return VerifiedRegistration{}, ErrDatasetNotReady
	}
	seq := chainevidence.LogSequence{TxHash: txHash, BlockHash: creation.Hash, BlockNumber: height, TxIndex: uint64(*receipt.Index)}
	event, err := c.registrationCreation(receipt.Logs, seq, datasetID, providerID)
	if err != nil {
		return VerifiedRegistration{}, err
	}
	profile, err := placementprofile.FromDatasetMetadata(event.MetadataKeys)
	if err != nil {
		return VerifiedRegistration{}, fmt.Errorf("backend dataset placement profile: %w", err)
	}
	// The creation event carries the authenticated metadata but not the FWSS
	// client dataset ID. Read that ID at the creation block, not only at head.
	clientID, err := c.registrationClientID(ctx, creation.Hash, event, datasetID)
	if err != nil {
		return VerifiedRegistration{}, fmt.Errorf("verify FWSS binding at creation: %w", err)
	}
	currentID, err := c.registrationClientID(ctx, head.Hash, event, datasetID)
	if err != nil {
		return VerifiedRegistration{}, fmt.Errorf("verify current FWSS binding: %w", err)
	}
	if clientID != currentID {
		return VerifiedRegistration{}, errors.New("current FWSS client dataset ID differs from creation")
	}
	owners, err := chainevidence.ReadContract(ctx, c.chain, head.Hash,
		chainevidence.ReadCall{To: c.cfg.Verifier, Data: contractevents.PDP.PackGetDataSetStorageProvider(uintBig(datasetID))}, contractevents.PDP.UnpackGetDataSetStorageProvider)
	if err != nil {
		return VerifiedRegistration{}, err
	}
	if owners.Arg0 != event.ServiceProvider {
		return VerifiedRegistration{}, errors.New("current verifier storage provider differs from creation")
	}
	for _, block := range []*chainevidence.Block{creation, head} {
		canonical, err := c.canonicalBlock(ctx, uint64(*block.Number), block.Hash)
		if err != nil {
			return VerifiedRegistration{}, err
		}
		if canonical == nil {
			return VerifiedRegistration{}, ErrDatasetNotReady
		}
	}
	return VerifiedRegistration{
		Inclusion: Inclusion{TxHash: txHash, BlockHash: creation.Hash, BlockNumber: height, DataSetID: datasetID,
			ClientDataSetID: clientID, Success: true, Finalized: true},
		ProviderID: providerID, Payer: event.Payer, Payee: event.Payee, Profile: profile,
	}, nil
}

func (c *Client) registrationCreation(logs []*types.Log, seq chainevidence.LogSequence, datasetID, providerID uint64) (*contractevents.WarmStorageDataSetCreated, error) {
	var pdp *contractevents.PDPVerifierDataSetCreated
	var fwss *contractevents.WarmStorageDataSetCreated
	for _, log := range logs {
		if !seq.Accept(log) {
			return nil, errors.New("invalid backend creation receipt log position")
		}
		if len(log.Topics) == 0 {
			continue
		}
		switch {
		case log.Address == c.cfg.Verifier && log.Topics[0] == contractevents.PDPDataSetCreated.ID:
			event, err := contractevents.PDPDataSetCreated.Decode(log)
			if err != nil {
				return nil, fmt.Errorf("decode backend verifier creation event: %w", err)
			}
			if !event.SetId.IsUint64() {
				return nil, errors.New("verifier creation dataset ID exceeds uint64")
			}
			if event.SetId.Uint64() != datasetID {
				continue
			}
			if pdp != nil || log.Topics[2] != common.BytesToHash(c.cfg.Payee[:]) {
				return nil, errors.New("unexpected verifier dataset creation event")
			}
			pdp = event
		case log.Address == c.cfg.FWSS && log.Topics[0] == contractevents.FWSSDataSetCreated.ID:
			event, err := contractevents.FWSSDataSetCreated.Decode(log)
			if err != nil {
				return nil, fmt.Errorf("decode backend FWSS creation event: %w", err)
			}
			if !event.DataSetId.IsUint64() {
				return nil, errors.New("FWSS creation dataset ID exceeds uint64")
			}
			if event.DataSetId.Uint64() != datasetID {
				continue
			}
			if !event.ProviderId.IsUint64() {
				return nil, errors.New("FWSS creation provider ID exceeds uint64")
			}
			if fwss != nil || event.ProviderId.Uint64() != providerID || event.Payer != c.cfg.Payer ||
				event.Payee != c.cfg.Payee || event.ServiceProvider != c.cfg.Payee || event.PdpRailId.Sign() == 0 ||
				len(event.MetadataKeys) != len(event.MetadataValues) {
				return nil, errors.New("unexpected FWSS dataset creation event")
			}
			fwss = event
		}
	}
	if pdp == nil || fwss == nil {
		return nil, errors.New("receipt does not contain both creation events for the expected backend dataset")
	}
	return fwss, nil
}

func (c *Client) registrationClientID(ctx context.Context, block common.Hash, creation *contractevents.WarmStorageDataSetCreated, datasetID uint64) (uint256.Int, error) {
	info, err := c.readDatasetBinding(ctx, block, datasetID)
	if err != nil {
		return uint256.Int{}, err
	}
	clientID, ok := uint256.FromBig(info.ClientDataSetId)
	if !ok {
		return uint256.Int{}, errors.New("invalid FWSS client dataset ID")
	}
	if !info.ProviderId.IsUint64() || !info.DataSetId.IsUint64() {
		return uint256.Int{}, errors.New("FWSS dataset or provider ID exceeds uint64")
	}
	if info.PdpEndEpoch.Sign() != 0 || info.PdpRailId.Cmp(creation.PdpRailId) != 0 ||
		info.Payer != creation.Payer || info.Payee != creation.Payee || info.ServiceProvider != creation.ServiceProvider ||
		info.ProviderId.Cmp(creation.ProviderId) != 0 || info.DataSetId.Cmp(creation.DataSetId) != 0 {
		return uint256.Int{}, errors.New("FWSS dataset has an unexpected or terminated binding")
	}
	return clientID, nil
}
