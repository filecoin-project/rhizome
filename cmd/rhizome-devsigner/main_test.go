package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListenAddress(t *testing.T) {
	for _, tc := range []struct {
		name, addr, want string
	}{
		{"default", "", "127.0.0.1:9091"},
		{"IPv4 loopback", "127.0.0.1:9100", "127.0.0.1:9100"},
		{"IPv6 loopback", "[::1]:9100", "[::1]:9100"},
		{"implicit wildcard", ":9100", ""},
		{"IPv4 wildcard", "0.0.0.0:9100", ""},
		{"IPv6 wildcard", "[::]:9100", ""},
		{"non-loopback IP", "192.0.2.1:9100", ""},
		{"hostname", "localhost:9100", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := listenAddress(tc.addr)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted unsafe listen address %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("listenAddress(%q) = %q, %v; want %q, nil", tc.addr, got, err, tc.want)
			}
		})
	}
}

func TestOpenChainDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"wrong chain", http.StatusOK, `"result":"0x1"`, "RPC chain ID does not match the disposable devnet chain ID (31415926)"},
		{"invalid result", http.StatusOK, `"result":"secret-chain-id"`, "could not read devnet RPC chain ID: unexpected JSON result type"},
		{"RPC rejection", http.StatusOK, `"error":{"code":-32601,"message":"secret-rpc-message","data":"secret-payload"}`, "could not read devnet RPC chain ID: JSON-RPC code -32601"},
		{"HTTP rejection", http.StatusUnauthorized, "secret-http-body", "could not read devnet RPC chain ID: HTTP status 401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ ID json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status != http.StatusOK {
					_, _ = io.WriteString(w, tc.body)
					return
				}
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, tc.body)
			}))
			defer server.Close()
			chain, err := openChain(t.Context(), server.URL)
			if chain != nil {
				chain.Close()
				t.Fatal("opened an unverified chain")
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("startup error = %v, want %q", err, tc.want)
			}
		})
	}
}
