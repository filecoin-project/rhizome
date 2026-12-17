package chainevidence_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
)

func TestIsAncestor(t *testing.T) {
	view := chainevidence.View{BlockHash: common.HexToHash("0xbeef"), BlockNumber: 20}
	ancestor := chainevidence.View{BlockHash: common.HexToHash("0xcafe"), BlockNumber: 8}
	mid, fork := common.HexToHash("0x10"), common.HexToHash("0x99")
	block := func(hash, parent common.Hash, number string) map[string]any {
		return map[string]any{"hash": hash, "parentHash": parent, "number": number}
	}
	byNumber := func(height string, result any) ancestryExchange {
		return ancestryExchange{"eth_getBlockByNumber", `["` + height + `",false]`, result}
	}
	byHash := func(hash common.Hash, result any) ancestryExchange {
		return ancestryExchange{"eth_getBlockByHash", `["` + hash.Hex() + `",false]`, result}
	}
	head := byNumber("0x14", block(view.BlockHash, mid, "0x14"))
	direct := byNumber("0x14", block(view.BlockHash, ancestor.BlockHash, "0x14"))
	switched := byNumber("0x14", block(fork, mid, "0x14"))
	unfinalized := byNumber("finalized", nil)
	finalized := byNumber("finalized", block(mid, ancestor.BlockHash, "0x10"))
	withAncestor := byHash(mid, block(mid, ancestor.BlockHash, "0x10"))
	belowTarget := byHash(mid, block(mid, common.Hash{}, "0x7"))
	wrongParent := byHash(mid, block(fork, ancestor.BlockHash, "0x10"))
	finalizedAncestor := byNumber("0x8", block(ancestor.BlockHash, common.Hash{}, "0x8"))
	const (
		ok          = ""
		unavailable = "unavailable"
		stale       = "noncanonical view"
	)
	for _, tt := range []struct {
		name    string
		target  chainevidence.View
		calls   []ancestryExchange
		want    bool
		failure string
	}{
		{"same block", view, []ancestryExchange{head}, true, ok},
		{"direct parent across skipped epochs", ancestor, []ancestryExchange{direct}, true, ok},
		{"linked unfinalized", ancestor, []ancestryExchange{head, unfinalized, withAncestor, head}, true, ok},
		{"linked without finalized tag", ancestor, []ancestryExchange{head, byNumber("finalized", errors.New("unsupported")), withAncestor, head}, true, ok},
		{"target epoch absent on branch", ancestor, []ancestryExchange{head, unfinalized, belowTarget, head}, false, ok},
		{"reused numeric target on other branch", ancestor, []ancestryExchange{head, unfinalized, byHash(mid, block(mid, fork, "0x8")), head}, false, ok},
		{"wrong parent response", ancestor, []ancestryExchange{head, unfinalized, wrongParent}, false, unavailable},
		{"unavailable parent", ancestor, []ancestryExchange{head, unfinalized, byHash(mid, nil)}, false, unavailable},
		{"pinned view read failed", ancestor, []ancestryExchange{byNumber("0x14", errors.New("RPC unavailable"))}, false, unavailable},
		{"pinned view switched before lookup", ancestor, []ancestryExchange{switched}, false, stale},
		{"pinned view switched during walk", ancestor, []ancestryExchange{head, unfinalized, withAncestor, switched}, false, stale},
		{"finalized creation avoids walk", ancestor, []ancestryExchange{head, finalized, finalizedAncestor, head}, true, ok},
		{"tip reported as finalized is not trusted", ancestor, []ancestryExchange{head, byNumber("finalized", head.result), withAncestor, head}, true, ok},
		{"pinned view switched during finalized read", ancestor, []ancestryExchange{head, finalized, finalizedAncestor, switched}, false, stale},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chainevidence.IsAncestor(t.Context(), dialAncestryRPC(t, tt.calls), view, tt.target)
			failure := ok
			switch {
			case errors.Is(err, chainevidence.ErrViewNotCanonical):
				failure = stale
			case err != nil:
				failure = unavailable
			}
			if got != tt.want || failure != tt.failure {
				t.Fatalf("ancestor = %t, %v; want %t with failure %q", got, err, tt.want, tt.failure)
			}
		})
	}
}

type ancestryExchange struct {
	method, params string
	result         any
}

func dialAncestryRPC(t *testing.T, calls []ancestryExchange) *rpc.Client {
	t.Helper()
	var mu sync.Mutex
	next := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode RPC request: %v", err)
			http.Error(w, "malformed request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if next == len(calls) {
			t.Errorf("unexpected RPC call %s %s", request.Method, request.Params)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		want := calls[next]
		next++
		params := string(request.Params)
		if want.params == "" && params == "[]" {
			params = ""
		}
		if request.Method != want.method || params != want.params {
			t.Errorf("RPC call %s %s; want %s %s", request.Method, request.Params, want.method, want.params)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		response := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		if err, ok := want.result.(error); ok {
			response["error"] = map[string]any{"code": -32000, "message": err.Error()}
		} else {
			response["result"] = want.result
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode RPC response: %v", err)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if next != len(calls) {
			t.Errorf("performed %d of %d expected RPC calls", next, len(calls))
		}
	})
	client, err := rpc.DialHTTP(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}
