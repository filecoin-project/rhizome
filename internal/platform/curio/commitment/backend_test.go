package commitment

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
)

func TestRecoverBackendOutcomeAtIDLimits(t *testing.T) {
	create := Operation{Kind: Create}
	add := Operation{Kind: Add, DataSetID: math.MaxUint64, PieceCIDs: []string{"a", "b"}}
	limit := new(big.Int).Lsh(big.NewInt(1), 64)
	dataset := new(big.Int).SetUint64(add.DataSetID)
	if got, err := create.recoverOutcome(dataset); err != nil || got.dataset != math.MaxUint64 {
		t.Fatalf("create at limit: %+v, %v", got, err)
	}
	if _, err := create.recoverOutcome(limit); err == nil {
		t.Fatal("accepted oversized dataset ID")
	}
	packed := new(big.Int).Or(new(big.Int).Lsh(limit, 128), dataset)
	if got, err := add.recoverOutcome(packed); err != nil || got.first != math.MaxUint64-1 {
		t.Fatalf("append ending at limit: %+v, %v", got, err)
	}
	packed.SetBit(packed, 128, 1)
	if _, err := add.recoverOutcome(packed); err == nil {
		t.Fatal("accepted append with oversized piece ID")
	}
}

func TestRecoverStandaloneCreateAndAppendWithoutTrustingCurio(t *testing.T) {
	ctx := t.Context()
	const dataset, createNonce, addNonce, createHeight, addHeight = 42, 103, 204, 12, 16
	createHash, addHash := common.HexToHash("0x42a"), common.HexToHash("0x42b")
	var createTracked, addTracked atomic.Bool
	addOriginal := common.HexToHash("0x42c")
	var addWait atomic.Value
	addWait.Store("pending")
	type post struct {
		path string
		body []byte
	}
	posts := make(chan post, 4)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			select {
			case posts <- post{r.URL.Path, body}:
			default:
				t.Error("unexpected extra provider POST")
			}
			if r.URL.Path == "/pdp/data-sets/42/pieces" {
				w.Header().Set("Location", "/pdp/data-sets/42/pieces/added/"+addOriginal.Hex())
				w.WriteHeader(http.StatusCreated)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch {
		case r.URL.Path == "/pdp/data-sets/created/"+createHash.Hex() && createTracked.Load():
			fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"confirmed","ok":true,"dataSetCreated":true,"dataSetId":42}`, createHash.Hex())
		case r.URL.Path == "/pdp/data-sets/42/pieces/added/"+addOriginal.Hex():
			if addTracked.Load() {
				fmt.Fprintf(w, `{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","addMessageOk":true,"piecesAdded":true,"dataSetId":42,"confirmedPieceIds":[5,6]}`, addOriginal.Hex(), addHash.Hex())
			} else {
				fmt.Fprintf(w, `{"txHash":%q,"txStatus":%q,"dataSetId":42}`, addOriginal.Hex(), addWait.Load().(string))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	cfg := Config{ServiceURL: provider.URL, ChainID: uintBig(31415926), Verifier: common.HexToAddress("0x99"),
		FWSS: common.HexToAddress("0x88"), Payer: common.HexToAddress("0x11"), Payee: common.HexToAddress("0x22")}
	chain := &fixtureChain{cfg: cfg, head: 11, nonces: make(map[uint64]*big.Int), blocks: make(map[uint64][]common.Hash), tx: make(map[common.Hash]map[string]any), receipts: make(map[common.Hash]map[string]any)}
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	must(t, server.RegisterName("eth", chain))
	rpcHTTP := httptest.NewServer(server)
	t.Cleanup(rpcHTTP.Close)
	cfg.RPCURL = rpcHTTP.URL
	signer := &fixtureSigner{}
	client, err := Open(ctx, cfg, signer)
	must(t, err)
	t.Cleanup(client.Close)

	create, err := client.PrepareCreate(ctx, createNonce)
	must(t, err)
	if signer.create.Payee != cfg.Payee || signer.create.Payer != cfg.Payer || (*big.Int)(signer.create.ClientDataSetID).Uint64() != createNonce {
		t.Fatalf("wrong typed create intent: %+v", signer.create)
	}
	// Restore the immutable intent the same way a new worker would.
	serialized, err := json.Marshal(create)
	must(t, err)
	var frozen Operation
	must(t, json.Unmarshal(serialized, &frozen))
	for range 2 {
		if hash, err := client.Submit(ctx, frozen); err == nil || hash != (common.Hash{}) {
			t.Fatalf("ambiguous submit returned hash %s, error %v", hash, err)
		}
		p := <-posts
		if p.path != "/pdp/data-sets" || !bytes.Equal(p.body, create.Body) {
			t.Fatalf("not the same standalone create: %s %s", p.path, p.body)
		}
	}
	if result, err := client.Observe(ctx, frozen, common.Hash{}); err != nil || result != nil {
		t.Fatalf("unused nonce was not unresolved: %+v, %v", result, err)
	}

	chain.mu.Lock()
	chain.head = createHeight + 1
	chain.nonces[createNonce] = uintBig(dataset)
	chain.dataset, chain.clientID = dataset, createNonce
	chain.mine(createHeight, createHash, frozen, createLogs(t, cfg, dataset))
	chain.mu.Unlock()
	if _, err := client.Submit(ctx, frozen); !errors.Is(err, ErrNonceConsumed) || len(posts) != 0 {
		t.Fatalf("consumed authorization was retried: %v", err)
	}
	created, err := client.Observe(ctx, frozen, common.Hash{})
	must(t, err)
	if created == nil || !created.Success || created.Finalized || created.ProviderTracked || created.DataSetID != dataset || created.TxHash != createHash {
		t.Fatalf("lost response wasn't recovered as provisional on-chain evidence: %+v", created)
	}
	chain.mu.Lock()
	chain.head++
	chain.mu.Unlock()
	created, err = client.Observe(ctx, frozen, common.Hash{})
	must(t, err)
	if created == nil || !created.Finalized || created.ProviderTracked {
		t.Fatalf("missing Curio status was mistaken for missing chain effects or provider tracking: %+v", created)
	}
	pieceA, rawA := fixturePiece(0x10)
	pieceB, rawB := fixturePiece(0x20)
	ordered := []string{pieceA, pieceB}
	if _, err := client.PrepareAdd(ctx, created, addNonce, ordered); !errors.Is(err, ErrDatasetNotReady) {
		t.Fatalf("append allowed to an untracked dataset: %v", err)
	}
	createTracked.Store(true)
	created, err = client.Observe(ctx, frozen, common.Hash{})
	must(t, err)
	if created == nil || !created.ProviderTracked {
		t.Fatalf("provider-tracked create did not recover: %+v", created)
	}
	created.Finalized = false // Fresh depth, not the saved flag, should authorize preparation.
	appendOp, err := client.PrepareAdd(ctx, created, addNonce, ordered)
	must(t, err)
	if signer.add.Payer != cfg.Payer || (*big.Int)(signer.add.DataSetID).Uint64() != dataset || (*big.Int)(signer.add.ClientDataSetID).Uint64() != createNonce || (*big.Int)(signer.add.Nonce).Uint64() != addNonce || len(signer.add.PieceData) != 2 || !bytes.Equal(signer.add.PieceData[0], rawA) || !bytes.Equal(signer.add.PieceData[1], rawB) {
		t.Fatalf("wrong typed append intent: %+v", signer.add)
	}
	chain.mu.Lock()
	chain.orphan = createHeight
	chain.mu.Unlock()
	if _, err := client.Submit(ctx, appendOp); !errors.Is(err, ErrDatasetNotReady) || len(posts) != 0 {
		t.Fatalf("append reached provider for orphaned create: %v", err)
	}
	chain.mu.Lock()
	chain.orphan = 0
	chain.mu.Unlock()
	hash, err := client.Submit(ctx, appendOp)
	must(t, err)
	if p := <-posts; hash != addOriginal || p.path != "/pdp/data-sets/42/pieces" || !bytes.Equal(p.body, appendOp.Body) {
		t.Fatalf("wrong append route or wire intent: %s %s %s", hash, p.path, p.body)
	}
	if allowed, err := client.ProviderRetryable(ctx, appendOp, hash); err != nil || allowed {
		t.Fatalf("pending Curio send should not be retried: %v, %v", allowed, err)
	}
	addWait.Store("reorged")
	if allowed, err := client.ProviderRetryable(ctx, appendOp, hash); err != nil || !allowed {
		t.Fatalf("Curio did not recognize its orphaned send: %v, %v", allowed, err)
	}

	chain.mu.Lock()
	chain.head = addHeight + 2
	chain.nonces[addNonce] = new(big.Int).Or(new(big.Int).Lsh(uintBig(7), 128), uintBig(dataset))
	chain.mine(addHeight, addHash, appendOp, addLogs(t, cfg, dataset, 5, rawB, rawA))
	chain.mu.Unlock()
	addTracked.Store(true)
	if out, err := client.Observe(ctx, appendOp, addOriginal); out != nil || err == nil {
		t.Fatalf("nonce and Curio status hid the wrong committed content: %+v, %v", out, err)
	}
	chain.mu.Lock()
	chain.mine(addHeight, addHash, appendOp, addLogs(t, cfg, dataset, 5, rawA, rawB))
	chain.mu.Unlock()
	addTracked.Store(false)
	added, err := client.Observe(ctx, appendOp, common.Hash{})
	must(t, err)
	if added == nil || !added.Success || !added.Finalized || added.ProviderTracked || added.TxHash != addHash || !slices.Equal(added.PieceIDs, []uint64{5, 6}) {
		t.Fatalf("lost append response did not yield ordered chain-only evidence: %+v", added)
	}
	addTracked.Store(true)
	added, err = client.Observe(ctx, appendOp, addOriginal)
	must(t, err)
	if added == nil || !added.ProviderTracked || added.TxHash != addHash {
		t.Fatalf("Curio's original hash did not track the canonical replacement: %+v", added)
	}
}

func TestCreationReadyChecksCurrentChain(t *testing.T) {
	const height = 12
	f := &fixtureChain{}
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	must(t, server.RegisterName("eth", f))
	rpcClient := rpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	client := &Client{cfg: Config{Depth: 2}, chain: rpcClient}

	for _, tc := range []struct {
		name               string
		head, orphan       uint64
		wrongHeight        uint64
		finalized, tracked bool
		ready, wrong       bool
	}{
		{name: "untracked", head: height + 2, finalized: true},
		{name: "shorter than creation", head: height - 1, finalized: true, tracked: true},
		{name: "lost depth", head: height + 1, finalized: true, tracked: true},
		{name: "reaches depth", head: height + 2, tracked: true, ready: true},
		{name: "orphaned creation", head: height + 2, orphan: height, finalized: true, tracked: true},
		{name: "orphaned sampled head", head: height + 2, orphan: height + 2, finalized: true, tracked: true},
		{name: "wrong height even with wrong hash", head: height + 2, orphan: height, wrongHeight: height, finalized: true, tracked: true, wrong: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.mu.Lock()
			f.head, f.orphan, f.wrongHeight = tc.head, tc.orphan, tc.wrongHeight
			f.mu.Unlock()
			inclusion := &Inclusion{DataSetID: 42, ClientDataSetID: 103, BlockNumber: height, BlockHash: fixtureBlockHash(height),
				Success: true, Finalized: tc.finalized, ProviderTracked: tc.tracked}
			ready, err := client.CreationReady(t.Context(), inclusion)
			if ready != tc.ready || tc.wrong && (err == nil || !strings.Contains(err.Error(), "wrong height")) || !tc.wrong && err != nil {
				t.Fatalf("CreationReady = %v, %v", ready, err)
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixturePiece(root byte) (string, []byte) {
	data := make([]byte, 39)
	copy(data, []byte{0x01, 0x55, 0x91, 0x20, 34, 0, 2, root})
	return "b" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(data)), data
}

type fixtureSigner struct {
	create signerwire.CreateDataSet
	add    signerwire.AddPieces
}

func (s *fixtureSigner) SignCreateDataSet(_ context.Context, req signerwire.CreateDataSet) ([]byte, error) {
	s.create = req
	return fixtureSignature(), nil
}

func (s *fixtureSigner) SignAddPieces(_ context.Context, req signerwire.AddPieces) ([]byte, error) {
	s.add = req
	return fixtureSignature(), nil
}

func fixtureSignature() []byte {
	sig := make([]byte, 65)
	sig[0], sig[32], sig[64] = 1, 2, 27
	return sig
}

type fixtureChain struct {
	mu                              sync.Mutex
	cfg                             Config
	head, orphan, dataset, clientID uint64
	wrongHeight                     uint64
	nonces                          map[uint64]*big.Int
	blocks                          map[uint64][]common.Hash
	tx, receipts                    map[common.Hash]map[string]any
}

func (s *fixtureChain) ChainId() string { return hexutil.EncodeBig(s.cfg.ChainID) }

func fixtureBlockHash(number uint64) common.Hash { return common.BigToHash(uintBig(number + 1000)) }

func (s *fixtureChain) GetBlockByNumber(at string, full bool) (*chainevidence.Block, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if full {
		return nil, errors.New("unexpected full block request")
	}
	n := s.head
	if at != "latest" {
		var err error
		n, err = strconv.ParseUint(at, 0, 64)
		if err != nil || n > s.head {
			return nil, err
		}
	}
	number, hash := hexutil.Uint64(n), fixtureBlockHash(n)
	txs := s.blocks[n]
	if at != "latest" && n == s.orphan {
		hash, txs = common.HexToHash("0xdead"), nil
	}
	if at != "latest" && n == s.wrongHeight {
		number++
	}
	return &chainevidence.Block{Hash: hash, Number: &number, Transactions: txs}, nil
}

func (s *fixtureChain) Call(call struct {
	To   common.Address
	Data hexutil.Bytes
}, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.BlockHash == nil || *at.BlockHash != fixtureBlockHash(s.head) || !at.RequireCanonical {
		return nil, errors.New("contract read was not pinned to canonical head")
	}
	pdp, fwss := contractevents.PDPABI, contractevents.FWSSABI
	nonce, deposit := fwss.Methods["clientNonces"], pdp.Methods["FIL_CLEANUP_DEPOSIT"]
	listener, dataset := pdp.Methods["getDataSetListener"], fwss.Methods["getDataSet"]
	switch {
	case call.To == s.cfg.FWSS && bytes.HasPrefix(call.Data, nonce.ID):
		args, err := nonce.Inputs.Unpack(call.Data[4:])
		if err != nil || args[0].(common.Address) != s.cfg.Payer {
			return nil, errors.New("invalid payer nonce lookup")
		}
		if value := s.nonces[args[1].(*big.Int).Uint64()]; value != nil {
			return nonce.Outputs.Pack(value)
		}
		return nonce.Outputs.Pack(new(big.Int))
	case call.To == s.cfg.Verifier && bytes.Equal(call.Data, deposit.ID):
		return deposit.Outputs.Pack(uintBig(100))
	case call.To == s.cfg.Verifier && bytes.HasPrefix(call.Data, listener.ID):
		return listener.Outputs.Pack(s.cfg.FWSS)
	case call.To == s.cfg.FWSS && bytes.HasPrefix(call.Data, dataset.ID):
		zero := new(big.Int)
		return dataset.Outputs.Pack(contractevents.DataSetInfoView{
			PdpRailId: uintBig(1), CacheMissRailId: zero, CdnRailId: zero,
			Payer: s.cfg.Payer, Payee: s.cfg.Payee, ServiceProvider: s.cfg.Payee,
			CommissionBps: zero, ClientDataSetId: uintBig(s.clientID), PdpEndEpoch: zero, ProviderId: uintBig(1),
			PendingOneTimePayments: zero, LifecycleReserveBalance: zero, DataSetId: uintBig(s.dataset),
		})
	default:
		return nil, errors.New("unexpected contract call")
	}
}

func (s *fixtureChain) GetTransactionByHash(hash common.Hash) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tx[hash]
}

func (s *fixtureChain) GetTransactionReceipt(hash common.Hash) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.receipts[hash]
}

func (s *fixtureChain) GetLogs(filter struct {
	Address common.Address
	Topics  []common.Hash
}) []*types.Log {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*types.Log
	for _, receipt := range s.receipts {
		for _, log := range receipt["logs"].([]*types.Log) {
			if log.Address == filter.Address && len(log.Topics) >= len(filter.Topics) && slices.Equal(log.Topics[:len(filter.Topics)], filter.Topics) {
				out = append(out, log)
			}
		}
	}
	return out
}

func (s *fixtureChain) mine(number uint64, hash common.Hash, op Operation, logs []*types.Log) {
	blockHash := fixtureBlockHash(number)
	s.blocks[number] = []common.Hash{hash}
	for i, log := range logs {
		log.TxHash, log.BlockHash, log.BlockNumber, log.Index = hash, blockHash, number, uint(i)
	}
	s.tx[hash] = map[string]any{"hash": hash, "blockHash": blockHash, "blockNumber": hexutil.Uint64(number), "transactionIndex": "0x0",
		"from": s.cfg.Payee, "to": s.cfg.Verifier, "input": hexutil.Bytes(op.Calldata), "value": (*hexutil.Big)(op.Value)}
	s.receipts[hash] = map[string]any{"transactionHash": hash, "blockHash": blockHash, "blockNumber": hexutil.Uint64(number), "transactionIndex": "0x0",
		"from": s.cfg.Payee, "to": s.cfg.Verifier, "status": "0x1", "logs": logs}
}

func createLogs(t *testing.T, cfg Config, dataset uint64) []*types.Log {
	t.Helper()
	pdp, fwss := contractevents.PDPDataSetCreated, contractevents.FWSSDataSetCreated
	set := common.BigToHash(uintBig(dataset))
	data, err := fwss.Inputs.NonIndexed().Pack(uintBig(3), new(big.Int), new(big.Int), cfg.Payer, cfg.Payee, cfg.Payee, []string(nil), []string(nil))
	must(t, err)
	return []*types.Log{
		{Address: cfg.Verifier, Topics: []common.Hash{pdp.ID, set, common.BytesToHash(cfg.Payee[:])}},
		{Address: cfg.FWSS, Topics: []common.Hash{fwss.ID, set, common.BigToHash(uintBig(1))}, Data: data},
	}
}

func addLogs(t *testing.T, cfg Config, dataset, first uint64, pieces ...[]byte) []*types.Log {
	t.Helper()
	pdp, fwss := contractevents.PDPPiecesAddedV2, contractevents.FWSSPieceAdded
	set := common.BigToHash(uintBig(dataset))
	packed := make([]contractevents.CidsPackedCid, len(pieces))
	var logs []*types.Log
	for i, raw := range pieces {
		packed[i] = contractevents.CidsPackedCid{Header: common.BytesToHash(raw[:len(raw)-32]), Root: [32]byte(raw[len(raw)-32:])}
		data, err := fwss.Inputs.NonIndexed().Pack(contractevents.CidsCid{Data: raw}, []string(nil), []string(nil))
		must(t, err)
		logs = append(logs, &types.Log{Address: cfg.FWSS, Topics: []common.Hash{fwss.ID, set, common.BigToHash(uintBig(first + uint64(i)))}, Data: data})
	}
	data, err := pdp.Inputs.NonIndexed().Pack(uintBig(first), packed)
	must(t, err)
	return append(logs, &types.Log{Address: cfg.Verifier, Topics: []common.Hash{pdp.ID, set}, Data: data})
}
