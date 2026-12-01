package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckNetworkRejectsSameChainIDDifferentGenesis(t *testing.T) {
	genesis := "0x" + strings.Repeat("12", 32)
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "eth_chainId":
			result = "0x314"
		case "eth_getBlockByNumber":
			result = map[string]any{"number": "0x0", "hash": genesis}
		default:
			t.Errorf("unexpected RPC method %q", req.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer rpc.Close()
	if err := checkNetwork(t.Context(), rpc.URL, "788", genesis); err != nil {
		t.Fatal(err)
	}
	if err := checkNetwork(t.Context(), rpc.URL, "788", "0x"+strings.Repeat("34", 32)); err == nil {
		t.Fatal("accepted different genesis on the configured chain ID")
	}
	if err := checkNetwork(t.Context(), rpc.URL, "789", genesis); err == nil {
		t.Fatal("accepted different chain ID with the configured genesis")
	}
}

func TestLoadProvidersWithoutSignerEndpoint(t *testing.T) {
	t.Setenv("RHIZOME_PROVIDERS", `[{"ID":"sp1","Audience":"sp1","Payee":"0x1111111111111111111111111111111111111111","PDPURL":"https://sp.example/pdp","RetrievalURL":"https://sp.example/retrieve","RefreshURL":"https://sp.example/refresh","PullURL":"https://sp.example/pull","PullStatusURL":"https://sp.example/status"}]`)
	providers, err := loadProviders()
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || providers[0].ID != "sp1" {
		t.Fatalf("unexpected providers: %+v", providers)
	}
}
