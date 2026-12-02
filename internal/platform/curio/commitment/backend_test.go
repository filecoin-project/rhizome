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
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/signer/signerwire"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestAppendUsesFinalizedRegisteredCreation(t *testing.T) {
	ctx := t.Context()
	const dataset, addNonce, createHeight = registrationDataset, 103, registrationHeight
	createHash := common.HexToHash("0x42b")
	addOriginal := common.HexToHash("0x42c")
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
				t.Error("unexpected extra POST")
			}
			if r.URL.Path != "/pdp/data-sets/42/pieces" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Location", "/pdp/data-sets/42/pieces/added/"+addOriginal.Hex())
			w.WriteHeader(http.StatusCreated)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(provider.Close)
	cfg := Config{ServiceURL: provider.URL, ChainID: uintBig(31415926), Verifier: common.HexToAddress("0x99"),
		FWSS: common.HexToAddress("0x88"), Payer: common.HexToAddress("0x11"), Payee: common.HexToAddress("0x22")}
	chain := &fixtureChain{cfg: cfg, head: createHeight + 1, dataset: dataset, clientID: registrationClientID, createHash: createHash, createHeight: createHeight}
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

	created := &Inclusion{TxHash: createHash, BlockHash: fixtureBlockHash(createHeight), BlockNumber: createHeight,
		DataSetID: dataset, ClientDataSetID: registrationClientID, Success: true, Finalized: true}
	pieceA, rawA := fixturePiece(0x10)
	pieceB, rawB := fixturePiece(0x20)
	ordered := []string{pieceA, pieceB}
	if _, err := client.PrepareAdd(ctx, created, addNonce, ordered); !errors.Is(err, ErrDatasetNotReady) {
		t.Fatalf("append was prepared before creation crossed configured depth: %v", err)
	}
	chain.mu.Lock()
	chain.head, chain.clientID = createHeight+2, uint256.FromUint64(addNonce)
	chain.mu.Unlock()
	if _, err := client.PrepareAdd(ctx, created, addNonce, ordered); err == nil || errors.Is(err, ErrDatasetCreationLost) {
		t.Fatalf("mismatched client dataset ID did not fail as a binding error: %v", err)
	}
	chain.mu.Lock()
	chain.clientID = registrationClientID
	chain.mu.Unlock()
	appendOp, err := client.PrepareAdd(ctx, created, addNonce, ordered)
	must(t, err)
	if signer.add.Payer != cfg.Payer || (*big.Int)(signer.add.DataSetID).Cmp(uintBig(dataset)) != 0 ||
		(*big.Int)(signer.add.ClientDataSetID).Cmp(registrationClientID.Big()) != 0 || (*big.Int)(signer.add.Nonce).Cmp(uintBig(addNonce)) != 0 ||
		len(signer.add.PieceData) != 2 || !bytes.Equal(signer.add.PieceData[0], rawA) || !bytes.Equal(signer.add.PieceData[1], rawB) {
		t.Fatalf("wrong typed append intent: %+v", signer.add)
	}
	serialized, err := json.Marshal(appendOp)
	must(t, err)
	var frozen Operation
	must(t, json.Unmarshal(serialized, &frozen))
	for _, tc := range []struct {
		name        string
		head        uint64
		orphan      uint64
		listenerErr error
		want        error
	}{
		{name: "orphaned creation", head: createHeight + 2, orphan: createHeight, want: ErrDatasetCreationLost},
		{name: "dataset no longer live", head: createHeight + 2, listenerErr: fixtureNotLive{}, want: ErrDatasetCreationLost},
		{name: "insufficient depth", head: createHeight + 1, want: ErrDatasetNotReady},
		{name: "node missing the creation height", head: createHeight - 1, want: ErrDatasetNotReady},
		{name: "RPC unavailable", head: createHeight + 2, listenerErr: errors.New("RPC unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain.mu.Lock()
			chain.head, chain.orphan, chain.listenerErr = tc.head, tc.orphan, tc.listenerErr
			chain.mu.Unlock()
			_, err := client.Submit(ctx, frozen, created)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) ||
				tc.want == nil && (errors.Is(err, ErrDatasetCreationLost) || errors.Is(err, ErrDatasetNotReady)) || len(posts) != 0 {
				t.Fatalf("append submitted or got wrong error: %v, want %v", err, tc.want)
			}
		})
	}
	chain.mu.Lock()
	chain.head, chain.orphan, chain.listenerErr = createHeight+2, 0, nil
	chain.mu.Unlock()
	hash, err := client.Submit(ctx, frozen, created)
	must(t, err)
	if p := <-posts; hash != addOriginal || p.path != "/pdp/data-sets/42/pieces" || !bytes.Equal(p.body, appendOp.Body) {
		t.Fatalf("wrong append status key or submitted wire intent: %s %s %s", hash, p.path, p.body)
	}
}

func TestAddStatusCorrelatesOriginalTargetAndOrderedAssignments(t *testing.T) {
	const height, creationHeight = 16, 12
	original, replacement, other := common.HexToHash("0x42a"), common.HexToHash("0x42b"), common.HexToHash("0x42c")
	valid := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[0,1]}`, original.Hex(), replacement.Hex())
	terminal := fmt.Sprintf(`{"txHash":%q,"txStatus":"failed","dataSetId":42,"pieceCount":2,"addMessageOk":false,"piecesAdded":false}`, original.Hex())
	revert := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":2,"addMessageOk":false,"piecesAdded":false}`, original.Hex(), replacement.Hex())
	stale := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"dataSetId":42,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,`, original.Hex(), replacement.Hex())
	op := Operation{DataSetID: 42, ClientDataSetID: registrationClientID, Nonce: 104, PieceCount: 2, Body: []byte("{}")}
	creation := &Inclusion{TxHash: common.HexToHash("0x42d"), BlockHash: fixtureBlockHash(creationHeight),
		BlockNumber: creationHeight, DataSetID: op.DataSetID, ClientDataSetID: op.ClientDataSetID, Success: true, Finalized: true}
	prior := &Inclusion{TxHash: replacement, DataSetID: 42, ClientDataSetID: registrationClientID, PieceIDs: []uint64{0, 1}, Success: true,
		BlockNumber: height, BlockHash: fixtureBlockHash(height)}
	priorOriginal := *prior
	priorOriginal.TxHash = original

	for _, tc := range []struct {
		name            string
		body            string
		httpStatus      int
		previous        *Inclusion
		want            Observation
		wantProblem     bool
		noReceipt       bool
		reverted        bool
		forked          bool
		missingCreation bool
		orphanCreation  bool
		forkDuringGet   bool
		wantCreationErr error
	}{
		{name: "correlated replacement", body: valid, want: Observation{Inclusion: prior}},
		{name: "retained canonical assignment", body: valid, previous: prior, want: Observation{Inclusion: prior}},
		{name: "correlated replacement cannot confirm on an orphaned creation", body: valid, orphanCreation: true, wantCreationErr: ErrDatasetCreationLost},
		{name: "unknown creation cannot establish a confirmation", body: valid, missingCreation: true, wantCreationErr: ErrDatasetNotReady},
		{name: "unknown creation is not orphan evidence for existing coverage", body: valid, missingCreation: true, previous: prior, wantCreationErr: ErrDatasetNotReady},
		{name: "creation orphaned while fetching confirmed status", body: valid, forkDuringGet: true, wantCreationErr: ErrDatasetCreationLost},
		{name: "inferred confirmation lacks an explicit hash", body: strings.Replace(valid, fmt.Sprintf(`"confirmedTxHash":%q,`, replacement.Hex()), "", 1)},
		{name: "known confirmation has no receipt", body: valid, noReceipt: true},
		{name: "known confirmation has a reverted receipt", body: valid, reverted: true},
		{name: "stale assignment after same hash was re-included", body: valid, previous: prior, forked: true, want: Observation{Orphaned: true, Failed: true}},
		{name: "orphan recheck does not need provider status", httpStatus: http.StatusServiceUnavailable, previous: prior, forked: true, want: Observation{Orphaned: true, Failed: true}},
		{name: "different original", body: strings.Replace(valid, original.Hex(), replacement.Hex(), 1), wantProblem: true},
		{name: "different dataset", body: strings.Replace(valid, `"dataSetId":42`, `"dataSetId":41`, 1), wantProblem: true},
		{name: "missing declared count", body: strings.Replace(valid, `"pieceCount":2,`, "", 1), wantProblem: true},
		{name: "wrong allocation count", body: strings.Replace(valid, "[0,1]", "[0]", 1), wantProblem: true},
		{name: "wrong allocation order", body: strings.Replace(valid, "[0,1]", "[1,0]", 1), wantProblem: true},
		{name: "duplicate assigned ID", body: strings.Replace(valid, "[0,1]", "[1,1]", 1), wantProblem: true},
		{name: "null is not piece zero", body: strings.Replace(valid, "[0,1]", "[null,1]", 1), wantProblem: true},
		{name: "max IDs", body: strings.Replace(valid, "[0,1]", "[18446744073709551614,18446744073709551615]", 1),
			want: Observation{Inclusion: &Inclusion{TxHash: replacement, DataSetID: 42, ClientDataSetID: registrationClientID, PieceIDs: []uint64{math.MaxUint64 - 1, math.MaxUint64}, Success: true}}},
		{name: "no ID overflow", body: strings.Replace(valid, "[0,1]", "[18446744073709551615,0]", 1), wantProblem: true},
		{name: "status must be one 200 body", body: valid + `{}`, wantProblem: true},
		{name: "pending even with stale fields", body: strings.Replace(valid, `"confirmed"`, `"pending"`, 1), previous: prior},
		{name: "confirmed but not applied", body: strings.Replace(valid, `"piecesAdded":true`, `"piecesAdded":false`, 1)},
		{name: "missing is not a reorg", httpStatus: http.StatusNotFound, previous: prior},
		{name: "HTTP error is not a reorg", httpStatus: http.StatusServiceUnavailable, previous: prior, wantProblem: true},
		{name: "failed attempt", body: terminal, want: Observation{Failed: true}},
		{name: "confirmed revert", body: revert, want: Observation{Failed: true}},
		{name: "confirmed revert invalidates named prior", body: revert, previous: prior, want: Observation{Failed: true, Orphaned: true}},
		{name: "other replacement reverted", body: strings.Replace(revert, replacement.Hex(), other.Hex(), 1), previous: prior},
		{name: "other replacement failed with stale applied flags", body: strings.Replace(stale, replacement.Hex(), other.Hex(), 1) + `"txStatus":"failed"}`, previous: prior},
		{name: "failed attempt with stale applied flags", body: stale + `"txStatus":"failed"}`, want: Observation{Failed: true}},
		{name: "hashless failure cannot invalidate the original", body: terminal, previous: &priorOriginal},
		{name: "reorg names prior despite stale applied flags", body: stale + `"txStatus":"reorged"}`, previous: prior, want: Observation{Orphaned: true}},
		{name: "other replacement reorged", body: strings.Replace(stale, replacement.Hex(), other.Hex(), 1) + `"txStatus":"reorged"}`, previous: prior},
		{name: "hashless reorg cannot invalidate the original", body: strings.Replace(stale, fmt.Sprintf(`"confirmedTxHash":%q,`, replacement.Hex()), "", 1) + `"txStatus":"reorged"}`, previous: &priorOriginal},
		{name: "hashless reorg before acceptance", body: strings.Replace(stale, fmt.Sprintf(`"confirmedTxHash":%q,`, replacement.Hex()), "", 1) + `"txStatus":"reorged"}`, want: Observation{Failed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &fixtureChain{head: height, createHash: replacement, createHeight: height, reverted: tc.reverted}
			if tc.orphanCreation {
				chain.orphan = creationHeight
			}
			if tc.missingCreation {
				chain.missing = creationHeight
			}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/pdp/data-sets/42/pieces/added/"+original.Hex() {
					t.Errorf("unexpected status request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if tc.forkDuringGet {
					chain.mu.Lock()
					chain.orphan = creationHeight
					chain.mu.Unlock()
				}
				if tc.httpStatus != 0 {
					w.WriteHeader(tc.httpStatus)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(provider.Close)
			if tc.previous != nil {
				chain.createHash = tc.previous.TxHash
			}
			if tc.noReceipt {
				chain.createHash = common.Hash{}
			}
			if tc.forked {
				chain.head, chain.orphan, chain.createHeight = height+1, height, height+1
			}
			server := rpc.NewServer()
			t.Cleanup(server.Stop)
			must(t, server.RegisterName("eth", chain))
			rpcClient := rpc.DialInProc(server)
			t.Cleanup(rpcClient.Close)
			client := &Client{base: provider.URL, http: provider.Client(), chain: rpcClient}
			got, err := client.Observe(t.Context(), op, original, creation, tc.previous)
			if tc.wantCreationErr != nil && !errors.Is(err, tc.wantCreationErr) {
				t.Fatalf("observation error = %v, want %v", err, tc.wantCreationErr)
			}
			if got.Failed != tc.want.Failed || got.Orphaned != tc.want.Orphaned || (err != nil) != (tc.wantProblem || tc.wantCreationErr != nil) {
				t.Fatalf("observation = %+v, %v, want %+v (error: %v)", got, err, tc.want, tc.wantProblem)
			}
			want := tc.want.Inclusion
			if want == nil {
				if got.Inclusion != nil {
					t.Fatalf("unexpected membership: %+v", got.Inclusion)
				}
			} else if out := got.Inclusion; out == nil || !out.Success || out.Finalized || out.BlockHash != fixtureBlockHash(height) ||
				out.BlockNumber != height || out.TxHash != want.TxHash || out.DataSetID != want.DataSetID ||
				out.ClientDataSetID != want.ClientDataSetID || !slices.Equal(out.PieceIDs, want.PieceIDs) {
				t.Fatalf("membership = %+v, want %+v", out, want)
			}
		})
	}
}

func TestSubmitRequiresCreatedLocationForExactStatusRoute(t *testing.T) {
	hash := common.HexToHash("0xc42")
	op := Operation{DataSetID: 42, Nonce: 104, PieceCount: 1, Body: []byte("{}")}
	created := &Inclusion{TxHash: common.HexToHash("0xc41"), BlockHash: fixtureBlockHash(12), BlockNumber: 12,
		DataSetID: 42, Success: true, Finalized: true}
	cfg := Config{Verifier: common.HexToAddress("0x99"), FWSS: common.HexToAddress("0x88"),
		Payer: common.HexToAddress("0x11"), Payee: common.HexToAddress("0x22"), Depth: 2}
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	must(t, server.RegisterName("eth", &fixtureChain{cfg: cfg, head: 14, dataset: 42, createHeight: 12, createHash: created.TxHash}))
	chain := rpc.DialInProc(server)
	t.Cleanup(chain.Close)
	for _, tc := range []struct {
		name      string
		status    int
		locations []string
	}{
		{name: "missing", status: http.StatusCreated},
		{name: "wrong route", status: http.StatusCreated, locations: []string{"/pdp/data-sets/41/pieces/added/" + hash.Hex()}},
		{name: "ambiguous", status: http.StatusCreated, locations: []string{op.statusPath(hash), op.statusPath(common.HexToHash("0xd"))}},
		{name: "wrong HTTP status", status: http.StatusOK, locations: []string{op.statusPath(hash)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/pdp/data-sets/42/pieces" {
					t.Errorf("unexpected submission request: %s %s", r.Method, r.URL.Path)
				}
				posts.Add(1)
				for _, location := range tc.locations {
					w.Header().Add("Location", location)
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(provider.Close)
			c := &Client{cfg: cfg, base: provider.URL, http: provider.Client(), chain: chain}
			if got, err := c.Submit(t.Context(), op, created); got != (common.Hash{}) || err == nil || posts.Load() != 1 {
				t.Fatalf("submission = %s, %v (%d requests)", got, err, posts.Load())
			}
		})
	}
}

func TestObservationHasNoSideEffectsWithoutSavedStatusHash(t *testing.T) {
	var client Client
	if got, err := client.Observe(t.Context(), Operation{}, common.Hash{}, nil, nil); got != (Observation{}) || err != nil {
		t.Fatalf("missing key observation = %+v, %v", got, err)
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
	add signerwire.AddPieces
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
	mu                    sync.Mutex
	cfg                   Config
	head, orphan, dataset uint64
	clientID              uint256.Int
	missing               uint64
	createHash            common.Hash
	createHeight          uint64
	reverted              bool
	listenerErr           error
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
	if s.missing != 0 && n == s.missing {
		return nil, nil
	}
	number, hash := hexutil.Uint64(n), fixtureBlockHash(n)
	var txs []common.Hash
	if at != "latest" && n == s.orphan {
		hash = common.HexToHash("0xdead")
	} else if n == s.createHeight {
		txs = []common.Hash{s.createHash}
	}
	return &chainevidence.Block{Hash: hash, Number: &number, Transactions: txs}, nil
}

func (s *fixtureChain) Call(call struct {
	To   common.Address
	Data hexutil.Bytes
}, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.BlockHash == nil || !at.RequireCanonical ||
		(*at.BlockHash != fixtureBlockHash(s.head) && *at.BlockHash != fixtureBlockHash(s.createHeight)) {
		return nil, errors.New("contract read was not pinned to canonical block")
	}
	pdp, fwss := contractevents.PDPABI, contractevents.FWSSABI
	listener, dataset := pdp.Methods["getDataSetListener"], fwss.Methods["getDataSet"]
	switch {
	case call.To == s.cfg.Verifier && bytes.HasPrefix(call.Data, listener.ID):
		if s.listenerErr != nil {
			return nil, s.listenerErr
		}
		return listener.Outputs.Pack(s.cfg.FWSS)
	case call.To == s.cfg.FWSS && bytes.HasPrefix(call.Data, dataset.ID):
		zero := new(big.Int)
		return dataset.Outputs.Pack(contractevents.DataSetInfoView{
			PdpRailId: uintBig(1), CacheMissRailId: zero, CdnRailId: zero,
			Payer: s.cfg.Payer, Payee: s.cfg.Payee, ServiceProvider: s.cfg.Payee,
			CommissionBps: zero, ClientDataSetId: s.clientID.Big(), PdpEndEpoch: zero, ProviderId: uintBig(1),
			PendingOneTimePayments: zero, LifecycleReserveBalance: zero, DataSetId: uintBig(s.dataset),
		})
	default:
		return nil, errors.New("unexpected contract call")
	}
}

type fixtureNotLive struct{}

func (fixtureNotLive) Error() string  { return "execution reverted" }
func (fixtureNotLive) ErrorCode() int { return 3 }
func (fixtureNotLive) ErrorData() any { return "0x5d946944" }

func (s *fixtureChain) GetTransactionReceipt(hash common.Hash) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if hash != s.createHash {
		return nil
	}
	status := "0x1"
	if s.reverted {
		status = "0x0"
	}
	return map[string]any{
		"transactionHash": hash, "blockHash": fixtureBlockHash(s.createHeight),
		"blockNumber": hexutil.Uint64(s.createHeight), "transactionIndex": "0x0", "status": status,
	}
}
