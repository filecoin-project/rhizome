package signerrpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/filecoin-project/rhizome/internal/platform/signer"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
)

func TestSignVerifierProofAndCancellation(t *testing.T) {
	h, cfg := newTestSigner(t)
	signer := dialTestSigner(t, h, cfg)
	pdp := contractevents.PDP
	proofs := []contractevents.IPDPTypesProof{
		{Leaf: [32]byte{1}, Proof: [][32]byte{{2}, {3}}},
		{Leaf: [32]byte{4}, Proof: [][32]byte{{5}, {6}, {7}}},
		{Leaf: [32]byte{8}, Proof: [][32]byte{{9}, {10}}},
		{Leaf: [32]byte{11}, Proof: [][32]byte{{12}, {13}}},
		{Leaf: [32]byte{14}, Proof: [][32]byte{{15}, {16}}},
	}
	id, epoch := big.NewInt(7), big.NewInt(100)
	advance := pdp.PackNextProvingPeriod(id, epoch, nil)
	possess := pdp.PackProvePossession(id, proofs)
	cancel := pdp.PackGetDataSetLeafCount(big.NewInt(12)) // No live dataset is needed to consume its nonce.
	aliased := bytes.Clone(possess)
	copy(aliased[4+4*32:4+5*32], aliased[4+3*32:4+4*32])
	overdeep := append([]contractevents.IPDPTypesProof(nil), proofs...)
	overdeep[0].Proof = make([][32]byte, 51)

	chainID := big.NewInt(31415926)
	london := types.NewLondonSigner(chainID)
	for _, tc := range []struct {
		name  string
		data  []byte
		value int64
		gas   uint64
		code  int
	}{
		{"advance", advance, 0, 150_000, 0},
		{"advance with value", advance, 1, 150_000, -32602},
		{"advance with extra data", pdp.PackNextProvingPeriod(id, epoch, []byte{1}), 0, 150_000, -32602},
		{"advance with unset epoch", pdp.PackNextProvingPeriod(id, new(big.Int), nil), 0, 150_000, -32602},
		{"advance on other verifier dataset", pdp.PackNextProvingPeriod(big.NewInt(8), epoch, nil), 0, 150_000, -32602},
		{"prove with fee cap", possess, 5000, 250_000, 0},
		{"prove with rounded down fee", possess, 0, 250_000, 0},
		{"proof value over cap", possess, 5001, 250_000, -32602},
		{"prove on other listener", pdp.PackProvePossession(big.NewInt(9), proofs), 23, 250_000, -32602},
		{"prove when scope cannot be read", pdp.PackProvePossession(big.NewInt(12), proofs), 23, 250_000, -32603},
		{"prove with truncated owner response", pdp.PackProvePossession(big.NewInt(13), proofs), 23, 250_000, -32603},
		{"empty proofs", pdp.PackProvePossession(id, nil), 0, 250_000, -32602},
		{"too few FWSS proofs", pdp.PackProvePossession(id, proofs[:4]), 0, 250_000, -32602},
		{"aliased proof", aliased, 0, 250_000, -32602},
		{"overdeep proof", pdp.PackProvePossession(id, overdeep), 0, 250_000, -32602},
		{"truncated proof", possess[:len(possess)-1], 0, 250_000, -32602},
		{"cancel", cancel, 0, 1_000_000_000, 0},
		{"cancel with excessive gas", cancel, 0, 1_000_000_001, -32602},
		{"cancel with value", cancel, 1, 250_000, -32602},
		{"cancel with invalid ID", pdp.PackGetDataSetLeafCount(new(big.Int).Lsh(big.NewInt(1), 64)), 0, 250_000, -32602},
		{"cancel with trailing bytes", append(bytes.Clone(cancel), 0), 0, 250_000, -32602},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsigned := types.NewTx(&types.DynamicFeeTx{
				ChainID: chainID, Nonce: 17, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2),
				Gas: tc.gas, To: &cfg.Verifier, Value: big.NewInt(tc.value), Data: tc.data,
			})
			signed, err := signer.SignTransaction(t.Context(), unsigned, chainID)
			if tc.code != 0 {
				requireRPCError(t, err, tc.code)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if from, err := types.Sender(london, signed); err != nil || from != cfg.Sender || london.Hash(signed) != london.Hash(unsigned) {
				t.Fatalf("signed payload or sender changed: %s, %v", from, err)
			}
		})
	}
}

func dialTestSigner(t *testing.T, h http.Handler, cfg Config) *signer.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client, err := signer.Dial(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client.Bind(signer.Scope{ChainID: big.NewInt(DevnetChainID), Sender: cfg.Sender, Verifier: cfg.Verifier, FWSS: cfg.FWSS, CurioPayee: &cfg.CurioPayees[0]})
}

func requireRPCError(t *testing.T, err error, code int) {
	t.Helper()
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != code {
		t.Fatalf("wanted RPC error %d, got %v", code, err)
	}
}

func testChain(t *testing.T, cfg Config) *rpc.Client {
	t.Helper()
	blockHash := common.HexToHash("0xf1")
	other := common.HexToAddress("0xbad1")
	pdp, fwss := contractevents.PDPABI.Methods, contractevents.FWSSABI.Methods
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "invalid RPC request", http.StatusBadRequest)
			return
		}
		res := response{Version: "2.0", ID: req.ID}
		switch req.Method {
		case "eth_getBlockByNumber":
			res.Result = map[string]common.Hash{"hash": blockHash}
		case "eth_call":
			var call struct {
				To   common.Address `json:"to"`
				Data hexutil.Bytes  `json:"data"`
			}
			var args []json.RawMessage
			var view rpc.BlockNumberOrHash
			if json.Unmarshal(req.Params, &args) != nil || len(args) != 2 || json.Unmarshal(args[0], &call) != nil ||
				json.Unmarshal(args[1], &view) != nil || view.BlockHash == nil || *view.BlockHash != blockHash ||
				!view.RequireCanonical || len(call.Data) != 36 {
				t.Errorf("dataset query must pin canonical state: %s", req.Params)
				http.Error(w, "invalid eth_call", http.StatusBadRequest)
				return
			}
			id, _ := wordUint64(call.Data[4:])
			switch {
			case call.To == cfg.Verifier && bytes.Equal(call.Data[:4], pdp["getDataSetListener"].ID):
				listener := cfg.FWSS
				if id == 9 {
					listener = other
				}
				if id == 12 {
					res.Error = &rpcError{-32000, "no dataset"}
				} else {
					res.Result = common.BytesToHash(listener[:])
				}
			case call.To == cfg.Verifier && bytes.Equal(call.Data[:4], pdp["getDataSetStorageProvider"].ID):
				owner := cfg.Sender
				if id == 8 {
					owner = other
				}
				data := [64]byte{}
				copy(data[12:32], owner[:])
				res.Result = hexutil.Bytes(data[:])
				if id == 13 {
					res.Result = hexutil.Bytes(data[:32])
				}
			case call.To == cfg.FWSS && bytes.Equal(call.Data[:4], fwss["getDataSet"].ID):
				payer, payee := cfg.Sender, cfg.CurioPayees[0]
				if id == 14 {
					payee = cfg.CurioPayees[1]
				}
				if id == 8 {
					payee = other
				}
				if id == 10 {
					payer = other
				}
				data := [13 * 32]byte{}
				data[31] = 1 // PDP rail
				copy(data[3*32+12:4*32], payer[:])
				copy(data[4*32+12:5*32], payee[:])
				if id != 14 {
					data[8*32-1] = 91 // FWSS client dataset ID
					data[7*32] = 0x80 // Preserve the full-width ID on the wire.
				}
				data[13*32-1] = byte(id)
				res.Result = hexutil.Bytes(data[:])
				if id == 13 {
					res.Result = hexutil.Bytes(data[:12*32])
				}
			default:
				t.Errorf("unexpected scope query: %s %x", call.To, call.Data)
				res.Error = &rpcError{-32601, "method not found"}
			}
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
			res.Error = &rpcError{-32601, "method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	chain, err := rpc.DialContext(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.Close)
	return chain
}
