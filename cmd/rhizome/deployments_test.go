package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func configFixture(t *testing.T, database string) string {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "database")
	seed := filepath.Join(dir, "seed")
	if err := os.WriteFile(db, []byte(database), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seed, []byte(base64.StdEncoding.EncodeToString(make([]byte, 32))), 0600); err != nil {
		t.Fatal(err)
	}
	genesis := "0x" + strings.Repeat("12", 32)
	address := "0x" + strings.Repeat("ab", 20)
	chain := fmt.Sprintf("    id: '1'\n    genesis: %q\n    rpc_url: http://127.0.0.1:18545\n    pdp: %q\n    fwss: %q\n    filecoin_pay: %q\n", genesis, address, address, address)
	return fmt.Sprintf("client:\n  chain:\n%s  sender: %q\n  payee: %q\n  client: %q\nbackend:\n  chain:\n%s  payer: %q\n  creation_depth: 2\nsigner_url: http://localhost:1234\nproviders:\n  - id: sp1\n    base_url: https://sp.example\n    audience: sp1\n    payee: %q\n    max_size: 127\ngrant:\n  issuer: issuer\n  key_id: key\n  signing_seed_file: %q\ndatabase:\n  url_file: %q\n", chain, address, address, address, chain, address, address, seed, db)
}

func writeConfig(t *testing.T, contents string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RHIZOME_CONFIG", path)
}

func TestProviderDerivedScope(t *testing.T) {
	p := providerConfig{ID: "sp1", BaseURL: "https://sp.example", Audience: "sp1", Payee: "0x1111111111111111111111111111111111111111", MaxSize: 127}
	providers, err := loadProviders([]providerConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	legacy := p
	legacy.PDPURL = "https://sp.example"
	legacy.RetrievalURL = "https://sp.example/public/"
	legacy.CreationURL = "https://sp.example/tus"
	legacy.RefreshURL = "https://sp.example/pdp/staging/refresh"
	legacy.PullURL = "https://sp.example/pdp/pulls"
	legacy.PullStatusURL = "https://sp.example/pdp/pulls/status"
	if providers[0].scope() != legacy.scope() || providers[0].CreationURL != legacy.CreationURL {
		t.Fatal("derived endpoints changed the existing scope")
	}
	p.BaseURL = "https://other.example"
	changed, err := loadProviders([]providerConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	if changed[0].scope() == legacy.scope() {
		t.Fatal("changed origin did not fence provider scope")
	}
	for _, invalid := range []string{"http://sp.example", "https://sp.example/path", "https://user@sp.example", "https://sp.example?x=1"} {
		p.BaseURL = invalid
		if _, err := loadProviders([]providerConfig{p}); err == nil {
			t.Fatalf("accepted base URL %q", invalid)
		}
	}
}

func TestConfigStrictAndSecrets(t *testing.T) {
	fixture := configFixture(t, "postgres://localhost/rhizome")
	writeConfig(t, fixture)
	c, err := loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	if c.databaseURL != "postgres://localhost/rhizome" || len(c.providers) != 1 {
		t.Fatal("configuration not loaded")
	}
	if _, err := loadGrantSigner(c); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		fixture + "unknown: true\n",
		strings.Replace(fixture, "id: '1'", "id: 1", 1),
		strings.Replace(fixture, "base_url: https://sp.example", "base_url: https://sp.example/path", 1),
		strings.Replace(fixture, "signing_seed_file:", "signing_seed_file: /nonexistent #", 1),
		fixture + "---\n{}\n",
	} {
		writeConfig(t, bad)
		if _, err := loadConfig(true); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
}

func TestMigrationDoesNotReadGrant(t *testing.T) {
	fixture := configFixture(t, "postgres://localhost/rhizome")
	fixture = strings.Replace(fixture, "signing_seed_file:", "signing_seed_file: /nonexistent #", 1)
	writeConfig(t, fixture)
	if _, err := loadConfig(false); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(true); err == nil {
		t.Fatal("serve accepted missing grant seed")
	}
}
