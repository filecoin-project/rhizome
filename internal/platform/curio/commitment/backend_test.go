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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	chain := &fixtureChain{cfg: cfg, head: createHeight + 1, dataset: dataset, clientID: registrationClientID}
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
	unregistered := *created
	unregistered.Finalized = false
	if _, err := client.PrepareAdd(ctx, &unregistered, addNonce, ordered); !errors.Is(err, ErrDatasetNotReady) {
		t.Fatalf("append was prepared without a registered creation: %v", err)
	}
	for _, tc := range []struct {
		name                  string
		head, orphan, missing uint64
		clientID              uint256.Int
		listenerErr           error
		want                  error
	}{
		{name: "orphaned creation", head: createHeight + 2, orphan: createHeight, want: ErrDatasetCreationLost},
		{name: "bound to a different client dataset", head: createHeight + 2, clientID: uint256.FromUint64(addNonce)},
		{name: "dataset no longer live", head: createHeight + 2, listenerErr: fixtureNotLive{}, want: ErrDatasetCreationLost},
		{name: "insufficient depth", head: createHeight + 1, want: ErrDatasetNotReady},
		{name: "node behind the creation height", head: createHeight - 1, want: ErrDatasetNotReady},
		{name: "node missing the creation block", head: createHeight + 2, missing: createHeight, want: ErrDatasetNotReady},
		{name: "RPC unavailable", head: createHeight + 2, listenerErr: errors.New("RPC unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain.mu.Lock()
			chain.head, chain.orphan, chain.missing, chain.listenerErr = tc.head, tc.orphan, tc.missing, tc.listenerErr
			chain.clientID = registrationClientID
			if tc.clientID != (uint256.Int{}) {
				chain.clientID = tc.clientID
			}
			chain.mu.Unlock()
			_, err := client.PrepareAdd(ctx, created, addNonce, ordered)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) ||
				tc.want == nil && (errors.Is(err, ErrDatasetCreationLost) || errors.Is(err, ErrDatasetNotReady)) || len(posts) != 0 {
				t.Fatalf("prepared append for an unusable dataset or got wrong error: %v, want %v", err, tc.want)
			}
		})
	}
	chain.mu.Lock()
	chain.head, chain.orphan, chain.missing, chain.clientID, chain.listenerErr = createHeight+2, 0, 0, registrationClientID, nil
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
	httpOnly := &Client{base: client.base, http: client.http}
	hash, err := httpOnly.Submit(ctx, frozen)
	must(t, err)
	if p := <-posts; hash != addOriginal || p.path != "/pdp/data-sets/42/pieces" || !bytes.Equal(p.body, appendOp.Body) {
		t.Fatalf("wrong append status key or submitted wire intent: %s %s %s", hash, p.path, p.body)
	}
}

func TestAddStatusCorrelatesOriginalTargetAndOrderedAssignments(t *testing.T) {
	original, replacement := common.HexToHash("0x42a"), common.HexToHash("0x42b")
	valid := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[0,1]}`, original.Hex(), replacement.Hex())
	terminal := fmt.Sprintf(`{"txHash":%q,"txStatus":"failed","dataSetId":42,"pieceCount":2,"addMessageOk":false,"piecesAdded":false}`, original.Hex())
	revert := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":2,"addMessageOk":false,"piecesAdded":false}`, original.Hex(), replacement.Hex())
	stale := fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"dataSetId":42,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,`, original.Hex(), replacement.Hex())
	op := Operation{DataSetID: 42, PieceCount: 2, Body: []byte("{}")}
	assigned := Observation{TxHash: replacement}

	for _, tc := range []struct {
		name        string
		body        string
		httpStatus  int
		want        Observation
		wantProblem bool
		timeout     bool
	}{
		{name: "correlated replacement without chain", body: valid, want: assigned},
		{name: "inferred confirmation lacks an explicit hash", body: strings.Replace(valid, fmt.Sprintf(`"confirmedTxHash":%q,`, replacement.Hex()), "", 1)},
		{name: "different original", body: strings.Replace(valid, original.Hex(), replacement.Hex(), 1), wantProblem: true},
		{name: "different dataset", body: strings.Replace(valid, `"dataSetId":42`, `"dataSetId":41`, 1), wantProblem: true},
		{name: "missing declared count", body: strings.Replace(valid, `"pieceCount":2,`, "", 1), wantProblem: true},
		{name: "wrong allocation count", body: strings.Replace(valid, "[0,1]", "[0]", 1), wantProblem: true},
		{name: "wrong allocation order", body: strings.Replace(valid, "[0,1]", "[1,0]", 1), wantProblem: true},
		{name: "duplicate assigned ID", body: strings.Replace(valid, "[0,1]", "[1,1]", 1), wantProblem: true},
		{name: "null is not piece zero", body: strings.Replace(valid, "[0,1]", "[null,1]", 1), wantProblem: true},
		{name: "max IDs", body: strings.Replace(valid, "[0,1]", "[18446744073709551614,18446744073709551615]", 1),
			want: Observation{TxHash: replacement, FirstID: math.MaxUint64 - 1}},
		{name: "no ID overflow", body: strings.Replace(valid, "[0,1]", "[18446744073709551615,0]", 1), wantProblem: true},
		{name: "status must be one 200 body", body: valid + `{}`, wantProblem: true},
		{name: "pending even with stale fields", body: strings.Replace(valid, `"confirmed"`, `"pending"`, 1)},
		{name: "confirmed but not applied", body: strings.Replace(valid, `"piecesAdded":true`, `"piecesAdded":false`, 1)},
		{name: "missing is not a reorg", httpStatus: http.StatusNotFound},
		{name: "HTTP error is not a reorg", httpStatus: http.StatusServiceUnavailable, wantProblem: true},
		{name: "status timeout is not a reorg", wantProblem: true, timeout: true},
		{name: "failed attempt", body: terminal, want: Observation{Failed: true}},
		{name: "confirmed revert", body: revert, want: Observation{Failed: true}},
		{name: "reorg with stale applied flags", body: stale + `"txStatus":"reorged"}`, want: Observation{Failed: true}},
		{name: "hashless reorg signals an audit", body: strings.Replace(stale, fmt.Sprintf(`"confirmedTxHash":%q,`, replacement.Hex()), "", 1) + `"txStatus":"reorged"}`, want: Observation{Failed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/pdp/data-sets/42/pieces/added/"+original.Hex() {
					t.Errorf("unexpected status request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if tc.timeout {
					<-r.Context().Done()
					return
				}
				if tc.httpStatus != 0 {
					w.WriteHeader(tc.httpStatus)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(provider.Close)
			httpClient := provider.Client()
			if tc.timeout {
				httpClient.Timeout = 50 * time.Millisecond
			}
			client := &Client{base: provider.URL, http: httpClient}
			got, err := client.Observe(t.Context(), op, original)
			if tc.timeout && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("observation error = %v, want deadline exceeded", err)
			}
			if got != tc.want || (err != nil) != tc.wantProblem {
				t.Fatalf("observation = %+v, %v, want %+v (error: %v)", got, err, tc.want, tc.wantProblem)
			}
		})
	}
}

func TestSubmitRequiresCreatedLocationForExactStatusRoute(t *testing.T) {
	hash := common.HexToHash("0xc42")
	op := Operation{DataSetID: 42, PieceCount: 1, Body: []byte("{}")}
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
			c := &Client{base: provider.URL, http: provider.Client()}
			if got, err := c.Submit(t.Context(), op); got != (common.Hash{}) || err == nil || posts.Load() != 1 {
				t.Fatalf("submission = %s, %v (%d requests)", got, err, posts.Load())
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
	if at != "latest" && n == s.orphan {
		hash = common.HexToHash("0xdead")
	}
	return &chainevidence.Block{Hash: hash, Number: &number}, nil
}

func (s *fixtureChain) Call(call struct {
	To   common.Address
	Data hexutil.Bytes
}, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.BlockHash == nil || !at.RequireCanonical || *at.BlockHash != fixtureBlockHash(s.head) {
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
