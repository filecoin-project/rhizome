package signerrpc

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/filecoin-project/rhizome/internal/evm"
)

const testKey = "0000000000000000000000000000000000000000000000000000000000000001"

func TestSignTransaction(t *testing.T) {
	h, cfg := newTestSigner(t)
	deposit := big.NewInt(100_000_000_000_000_000)
	dynamic := types.DynamicFeeTx{
		ChainID:   big.NewInt(31415926),
		Nonce:     17,
		GasFeeCap: big.NewInt(2),
		GasTipCap: big.NewInt(1),
		Gas:       100_000,
		To:        &cfg.Verifier,
		Value:     big.NewInt(0),
		Data:      addPiecesData(t, 1, common.Address{}),
	}
	combined := dynamic
	combined.Data = addPiecesData(t, 0, cfg.FWSS)
	combined.Value = deposit

	chain := hexutil.EncodeUint64(31415926)
	signer := types.NewLondonSigner(big.NewInt(31415926))
	var signedTx *types.Transaction
	for _, valid := range []types.DynamicFeeTx{dynamic, combined} {
		unsigned := types.NewTx(&valid)
		txJSON := encodeTx(t, unsigned)
		res := invoke(t, h, `{"jsonrpc":"2.0","id":"sign-17","method":"rhizome_signTransaction","params":["`+txJSON+`","`+chain+`"]}`)
		if res.Error != nil || string(res.ID) != `"sign-17"` || res.Version != "2.0" {
			t.Fatalf("unexpected RPC response: version=%q id=%s error=%+v", res.Version, res.ID, res.Error)
		}
		result, ok := res.Result.(string)
		if !ok {
			t.Fatalf("signed result is not hex: %v", res.Result)
		}
		raw, err := hexutil.Decode(result)
		if err != nil {
			t.Fatal(err)
		}
		var signed types.Transaction
		if err := signed.UnmarshalBinary(raw); err != nil {
			t.Fatal(err)
		}
		if signed.Type() != types.DynamicFeeTxType || signed.ChainId().Cmp(big.NewInt(31415926)) != 0 || signer.Hash(&signed) != signer.Hash(unsigned) {
			t.Fatal("signer changed the chain or transaction payload")
		}
		if got, err := types.Sender(signer, &signed); err != nil || got != cfg.Sender {
			t.Fatalf("signed by %s (%v), want %s", got, err, cfg.Sender)
		}
		signedTx = &signed
	}

	other := common.HexToAddress("0x5678")
	wrongTarget, creation, sendsValue := dynamic, dynamic, dynamic
	wrongTarget.To, creation.To, sendsValue.Value = &other, nil, big.NewInt(1)
	unknownMethod, appendListener, noDeposit, wrongDeposit, wrongListener := dynamic, dynamic, combined, combined, combined
	unknownMethod.Data = append([]byte(nil), dynamic.Data...)
	unknownMethod.Data[0] ^= 1
	appendListener.Data = addPiecesData(t, 1, cfg.FWSS)
	noDeposit.Value = big.NewInt(0)
	wrongDeposit.Value = new(big.Int).Add(deposit, big.NewInt(1))
	wrongListener.Data = addPiecesData(t, 0, other)
	legacy := types.NewTx(&types.LegacyTx{
		GasPrice: dynamic.GasFeeCap, Gas: dynamic.Gas, To: &cfg.Verifier, Data: dynamic.Data,
	})
	otherChain, withAccessList, excessiveTip := dynamic, dynamic, dynamic
	otherChain.ChainID = big.NewInt(1)
	withAccessList.AccessList = types.AccessList{{Address: other}}
	excessiveTip.GasTipCap = big.NewInt(3)
	for _, tc := range []struct {
		name  string
		tx    *types.Transaction
		chain string
	}{
		{"other chain parameter", types.NewTx(&dynamic), "0x1"},
		{"other embedded chain", types.NewTx(&otherChain), chain},
		{"nonempty access list", types.NewTx(&withAccessList), chain},
		{"tip above fee cap", types.NewTx(&excessiveTip), chain},
		{"unexpected recipient", types.NewTx(&wrongTarget), chain},
		{"contract creation", types.NewTx(&creation), chain},
		{"append with value", types.NewTx(&sendsValue), chain},
		{"append with listener", types.NewTx(&appendListener), chain},
		{"combined without deposit", types.NewTx(&noDeposit), chain},
		{"combined with excess deposit", types.NewTx(&wrongDeposit), chain},
		{"combined with other listener", types.NewTx(&wrongListener), chain},
		{"unknown method", types.NewTx(&unknownMethod), chain},
		{"signed input", signedTx, chain},
		{"legacy input", legacy, chain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := invoke(t, h, `{"jsonrpc":"2.0","id":1,"method":"rhizome_signTransaction","params":["`+encodeTx(t, tc.tx)+`","`+tc.chain+`"]}`)
			if res.Result != nil || res.Error == nil || res.Error.Code != -32602 {
				t.Fatalf("expected rejected signing request, got %+v", res)
			}
		})
	}
}

func TestSignerClientRejectsMisconfiguredScope(t *testing.T) {
	h, allowed := newTestSigner(t)
	server := httptest.NewServer(h)
	defer server.Close()
	signer, err := evm.DialSigner(t.Context(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer signer.Close()
	cfg := evm.Config{ChainID: big.NewInt(DevnetChainID), Sender: allowed.Sender, Verifier: allowed.Verifier, FWSS: allowed.FWSS}
	if err := signer.CheckScope(t.Context(), cfg, allowed.CurioPayee); err != nil {
		t.Fatal(err)
	}
	if err := signer.CheckScope(t.Context(), cfg, allowed.Sender); err == nil {
		t.Fatal("service would start with a signer configured for another Curio payee")
	}
	cfg.Verifier = common.HexToAddress("0x1235")
	if err := signer.CheckScope(t.Context(), cfg, allowed.CurioPayee); err == nil {
		t.Fatal("service would start with a signer configured for another verifier")
	}
}

func TestRejectMismatchedSender(t *testing.T) {
	_, cfg := newTestSigner(t)
	cfg.Sender = common.HexToAddress("0x5678")
	if _, err := New(testKey, cfg); err == nil {
		t.Fatal("accepted a signer for a different sender")
	}
}

func TestRejectOversizedRequest(t *testing.T) {
	h, _ := newTestSigner(t)
	w := post(h, strings.Repeat(" ", maxBodyBytes+1))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want %d", w.Code, http.StatusRequestEntityTooLarge)
	}
}

func newTestSigner(t *testing.T) (http.Handler, Config) {
	t.Helper()
	cfg := Config{
		Sender:            common.HexToAddress("0x7e5f4552091a69125d5dfcb7b8c2659029395bdf"),
		Verifier:          common.HexToAddress("0x1234"),
		FWSS:              common.HexToAddress("0x9abc"),
		CurioPayee:        common.HexToAddress("0xcafe"),
		CleanupDepositWei: "100000000000000000",
		MaxProofFeeWei:    "5000",
	}
	cfg.Chain = testChain(t, cfg)
	h, err := New("0x"+testKey, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h, cfg
}

func addPiecesData(t *testing.T, dataset int64, listener common.Address) []byte {
	t.Helper()
	parsed, err := abi.JSON(strings.NewReader(`[{"type":"function","name":"addPieces","inputs":[
		{"name":"setId","type":"uint256"},
		{"name":"listenerAddr","type":"address"},
		{"name":"pieceData","type":"tuple[]","components":[{"name":"data","type":"bytes"}]},
		{"name":"extraData","type":"bytes"}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := parsed.Pack("addPieces", big.NewInt(dataset), listener, []struct{ Data []byte }{{Data: []byte{1, 2, 3}}}, []byte{4, 5})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func encodeTx(t *testing.T, tx *types.Transaction) string {
	t.Helper()
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return hexutil.Encode(raw)
}

func invoke(t *testing.T, h http.Handler, body string) response {
	t.Helper()
	w := post(h, body)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected HTTP status %d: %s", w.Code, w.Body)
	}
	var res response
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func post(h http.Handler, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
