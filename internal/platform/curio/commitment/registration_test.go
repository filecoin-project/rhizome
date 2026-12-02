package commitment

import (
	"bytes"
	"errors"
	"math/big"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

const (
	registrationDataset  = 42
	registrationProvider = 9
	registrationHeight   = 12
)

// Keep the low word equal to the append nonce to catch narrowing in comparisons.
var registrationClientID = uint256.Int{0: 0x80, 31: 103}

func TestVerifyRegistration(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   uint256.Int
	}{
		{"full width", registrationClientID},
		{"zero", uint256.Int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRegistrationFixture(t)
			f.atCreation.ClientDataSetId, f.current.ClientDataSetId = tc.id.Big(), tc.id.Big()
			got, err := f.verify(t, registrationDataset, registrationProvider)
			if err != nil {
				t.Fatal(err)
			}
			if got.DataSetID != registrationDataset || got.ClientDataSetID != tc.id || got.ProviderID != registrationProvider ||
				got.TxHash != f.txHash || got.BlockHash != f.creationHash || got.BlockNumber != registrationHeight ||
				!got.Success || !got.Finalized || len(got.PieceIDs) != 0 || got.Payer != f.cfg.Payer || got.Payee != f.cfg.Payee || got.Profile != "standard" {
				t.Fatalf("incorrect registration: %+v", got)
			}
		})
	}
}

func TestVerifyRegistrationRejectsUnusableCreation(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		alter        func(*testing.T, *registrationFixture)
	}{
		{"wrong chain", "does not match configured chain ID", func(_ *testing.T, f *registrationFixture) { f.chainMismatch = true }},
		{"shallow", "not confirmed, canonical, and finalized", func(_ *testing.T, f *registrationFixture) { f.cfg.Depth++ }},
		{"reverted", "not confirmed, canonical, and finalized", func(_ *testing.T, f *registrationFixture) { f.status = 0 }},
		{"orphaned", "not confirmed, canonical, and finalized", func(_ *testing.T, f *registrationFixture) { f.creationFork = true }},
		{"head replaced during reads", "not confirmed, canonical, and finalized", func(_ *testing.T, f *registrationFixture) { f.headFork = true }},
		{"wrong block transaction index", "does not contain", func(_ *testing.T, f *registrationFixture) { f.txIndex++ }},
		{"unrelated receipt logs", "log position", func(_ *testing.T, f *registrationFixture) { f.logs[0].TxHash = common.Hash{9} }},
		{"missing FWSS event", "both creation events", func(_ *testing.T, f *registrationFixture) { f.logs = f.logs[1:] }},
		{"wrong verifier dataset", "both creation events", func(_ *testing.T, f *registrationFixture) {
			f.logs[1].Topics[1] = common.BigToHash(uintBig(registrationDataset + 1))
		}},
		{"wrong creation registry provider", "unexpected FWSS dataset creation event", func(_ *testing.T, f *registrationFixture) {
			f.logs[0].Topics[2] = common.BigToHash(uintBig(registrationProvider + 1))
		}},
		{"wrong creation payee", "unexpected FWSS dataset creation event", func(t *testing.T, f *registrationFixture) {
			f.setFWSSCreation(t, common.Address{1}, []string{"name"}, []string{"repair"})
		}},
		{"unsupported indexing by presence", "placement profile", func(t *testing.T, f *registrationFixture) {
			f.setFWSSCreation(t, f.cfg.Payee, []string{"withIPFSIndexing"}, []string{""})
		}},
		{"oversized verifier dataset ID", "exceeds uint64", func(_ *testing.T, f *registrationFixture) {
			id := uintBig(registrationDataset)
			f.logs[1].Topics[1] = common.BigToHash(id.SetBit(id, 64, 1))
		}},
		{"different current client ID", "client dataset ID differs", func(_ *testing.T, f *registrationFixture) {
			f.current.ClientDataSetId = uintBig(103)
		}},
		{"different current registry provider", "unexpected or terminated binding", func(_ *testing.T, f *registrationFixture) { f.current.ProviderId = uintBig(registrationProvider + 1) }},
		{"terminated current service", "unexpected or terminated binding", func(_ *testing.T, f *registrationFixture) { f.current.PdpEndEpoch = uintBig(f.headHeight + 1) }},
		{"different current listener", "unexpected verifier listener", func(_ *testing.T, f *registrationFixture) { f.currentListener = common.Address{1} }},
		{"different current verifier owner", "verifier storage provider differs", func(_ *testing.T, f *registrationFixture) { f.currentOwner = common.Address{1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRegistrationFixture(t)
			tc.alter(t, f)
			got, err := f.verify(t, registrationDataset, registrationProvider)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || got.Success {
				t.Fatalf("got registration %+v, error %v; want rejection containing %q", got, err, tc.reason)
			}
		})
	}
}

type registrationFixture struct {
	cfg                                   Config
	txHash, creationHash, headHash        common.Hash
	headHeight, txIndex, status           uint64
	chainMismatch, creationFork, headFork bool
	logs                                  []*types.Log
	atCreation, current                   contractevents.DataSetInfoView
	currentListener, currentOwner         common.Address
}

func newRegistrationFixture(t *testing.T) *registrationFixture {
	t.Helper()
	cfg := Config{ChainID: uintBig(31415926), Depth: 4, Verifier: common.Address{0x99},
		FWSS: common.Address{0x88}, Payer: common.Address{0x11}, Payee: common.Address{0x22}}
	zero := new(big.Int)
	info := contractevents.DataSetInfoView{
		PdpRailId: uintBig(7), CacheMissRailId: zero, CdnRailId: zero, Payer: cfg.Payer, Payee: cfg.Payee,
		ServiceProvider: cfg.Payee, CommissionBps: zero, ClientDataSetId: registrationClientID.Big(),
		PdpEndEpoch: zero, ProviderId: uintBig(registrationProvider), PendingOneTimePayments: zero,
		LifecycleReserveBalance: zero, DataSetId: uintBig(registrationDataset),
	}
	f := &registrationFixture{cfg: cfg, txHash: common.Hash{1}, creationHash: common.Hash{2}, headHash: common.Hash{3},
		headHeight: registrationHeight + cfg.Depth, status: 1, atCreation: info, current: info,
		currentListener: cfg.FWSS, currentOwner: cfg.Payee}
	base := types.Log{BlockNumber: registrationHeight, BlockHash: f.creationHash, TxHash: f.txHash, Index: 5}
	fwss, pdp := base, base
	fwss.Address = cfg.FWSS
	fwss.Topics = []common.Hash{contractevents.FWSSDataSetCreated.ID, common.BigToHash(info.DataSetId), common.BigToHash(info.ProviderId)}
	pdp.Address, pdp.Index = cfg.Verifier, 6
	pdp.Topics = []common.Hash{contractevents.PDPDataSetCreated.ID, common.BigToHash(info.DataSetId), common.BytesToHash(cfg.Payee[:])}
	f.logs = []*types.Log{&fwss, &pdp}
	f.setFWSSCreation(t, cfg.Payee, []string{"name"}, []string{"repair"})
	return f
}

func (f *registrationFixture) setFWSSCreation(t *testing.T, payee common.Address, keys, values []string) {
	t.Helper()
	info := f.atCreation
	data, err := contractevents.FWSSDataSetCreated.Inputs.NonIndexed().Pack(info.PdpRailId, info.CacheMissRailId,
		info.CdnRailId, f.cfg.Payer, f.cfg.Payee, payee, keys, values)
	if err != nil {
		t.Fatal(err)
	}
	f.logs[0].Data = data
}

func (f *registrationFixture) verify(t *testing.T, datasetID, providerID uint64) (VerifiedRegistration, error) {
	t.Helper()
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	if err := server.RegisterName("eth", f); err != nil {
		t.Fatal(err)
	}
	http := httptest.NewServer(server)
	t.Cleanup(http.Close)
	cfg := f.cfg
	cfg.RPCURL = http.URL
	return VerifyRegistration(t.Context(), cfg, f.txHash, datasetID, providerID)
}

func (f *registrationFixture) ChainId() string {
	if f.chainMismatch {
		return "0x1"
	}
	return hexutil.EncodeBig(f.cfg.ChainID)
}

func (f *registrationFixture) GetTransactionReceipt(hash common.Hash) map[string]any {
	if hash != f.txHash {
		return nil
	}
	return map[string]any{"transactionHash": f.txHash, "blockHash": f.creationHash, "blockNumber": hexutil.Uint64(registrationHeight),
		"transactionIndex": hexutil.Uint64(f.txIndex), "status": hexutil.Uint64(f.status), "logs": f.logs}
}

func (f *registrationFixture) GetBlockByNumber(at string, full bool) (*chainevidence.Block, error) {
	if full {
		return nil, errors.New("unexpected full block request")
	}
	if at == "latest" {
		n := hexutil.Uint64(f.headHeight)
		return &chainevidence.Block{Hash: f.headHash, Number: &n}, nil
	}
	n, err := strconv.ParseUint(at, 0, 64)
	if err != nil {
		return nil, err
	}
	number := hexutil.Uint64(n)
	switch n {
	case registrationHeight:
		hash := f.creationHash
		if f.creationFork {
			hash = common.Hash{4}
		}
		return &chainevidence.Block{Hash: hash, Number: &number, Transactions: []common.Hash{f.txHash}}, nil
	case f.headHeight:
		hash := f.headHash
		if f.headFork {
			hash = common.Hash{5}
		}
		return &chainevidence.Block{Hash: hash, Number: &number}, nil
	default:
		return nil, errors.New("unexpected block height")
	}
}

func (f *registrationFixture) Call(call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if at.BlockHash == nil || !at.RequireCanonical {
		return nil, errors.New("contract read was not pinned to a canonical block")
	}
	var info contractevents.DataSetInfoView
	listener := f.cfg.FWSS
	switch *at.BlockHash {
	case f.creationHash:
		info = f.atCreation
	case f.headHash:
		info, listener = f.current, f.currentListener
	default:
		return nil, errors.New("unexpected contract read block")
	}
	id := uintBig(registrationDataset)
	pdp, fwss := contractevents.PDPABI, contractevents.FWSSABI
	switch {
	case call.To == f.cfg.Verifier && bytes.Equal(call.Data, contractevents.PDP.PackGetDataSetListener(id)):
		return pdp.Methods["getDataSetListener"].Outputs.Pack(listener)
	case call.To == f.cfg.FWSS && bytes.Equal(call.Data, contractevents.FWSS.PackGetDataSet(id)):
		return fwss.Methods["getDataSet"].Outputs.Pack(info)
	case *at.BlockHash == f.headHash && call.To == f.cfg.Verifier && bytes.Equal(call.Data, contractevents.PDP.PackGetDataSetStorageProvider(id)):
		return pdp.Methods["getDataSetStorageProvider"].Outputs.Pack(f.currentOwner, common.Address{})
	default:
		return nil, errors.New("unexpected contract call")
	}
}
