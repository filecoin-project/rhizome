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

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/txmanager"
)

func TestCheckNetworkValidatesChainID(t *testing.T) {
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
			if r.URL.Path == "/overflow" {
				result = "0x10000000000000314"
			}
		case "eth_getBlockByNumber":
			t.Error("unexpected genesis block request")
			w.WriteHeader(http.StatusBadRequest)
			return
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
	if err := checkNetwork(t.Context(), rpc.URL, 788); err != nil {
		t.Fatal(err)
	}
	if err := checkNetwork(t.Context(), rpc.URL, 789); err == nil {
		t.Fatal("accepted different chain ID")
	}
	if err := checkNetwork(t.Context(), rpc.URL+"/overflow", 788); err == nil {
		t.Fatal("accepted a chain ID whose low bits match after narrowing")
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
	address := "0x" + strings.Repeat("ab", 20)
	chain := fmt.Sprintf("    id: '1'\n    rpc_url: http://127.0.0.1:18545\n    pdp: %q\n    fwss: %q\n    filecoin_pay: %q\n", address, "0x"+strings.Repeat("cd", 20), "0x"+strings.Repeat("ef", 20))
	return fmt.Sprintf("deployments:\n  primary:\n%sclients:\n  - deployment: primary\n    sender: %q\n    payee: %q\n    client: %q\nbackend:\n  deployment: primary\n  payer: %q\n  creation_depth: 2\nsigner_url: http://localhost:1234\nproviders:\n  - id: sp1\n    registry_id: 1\n    base_url: https://sp.example\n    audience: sp1\n    payee: %q\n    max_size: 127\ngrant:\n  issuer: issuer\n  key_id: key\n  signing_seed_file: %q\ndatabase:\n  url_file: %q\n", chain, address, address, address, address, address, seed, db)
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
	p := providerConfig{ID: "sp1", RegistryID: 1, BaseURL: "https://sp.example", Audience: "sp1", Payee: "0x1111111111111111111111111111111111111111", MaxSize: 127}
	providers, err := loadProviders([]providerConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "issuer"
	baseline := providers[0]
	if baseline.CreationURL != "https://sp.example/tus" {
		t.Fatalf("wrong creation route: %s", baseline.CreationURL)
	}
	p.BaseURL += "/"
	withSlash, err := loadProviders([]providerConfig{p})
	if err != nil || withSlash[0].scope(issuer) != baseline.scope(issuer) {
		t.Fatalf("equivalent origin changed provider scope: %v", err)
	}
	for _, bind := range []struct {
		name   string
		change func(*providerConfig)
	}{
		{"origin", func(p *providerConfig) { p.PDPURL = "https://other.example" }},
		{"audience", func(p *providerConfig) { p.Audience = "other" }},
		{"payee", func(p *providerConfig) { p.Payee = "0x2222222222222222222222222222222222222222" }},
		{"registry identity", func(p *providerConfig) { p.RegistryID++ }},
		{"profile", func(p *providerConfig) { p.NativeDevnet = true }},
	} {
		changed := baseline
		bind.change(&changed)
		if changed.scope(issuer) == baseline.scope(issuer) {
			t.Errorf("changed %s did not fence provider scope", bind.name)
		}
	}
	if baseline.scope("another-issuer") == baseline.scope(issuer) {
		t.Fatal("changed issuer did not fence provider scope")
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
		strings.Replace(fixture, "registry_id: 1", "registry_id: 0", 1),
		strings.Replace(fixture, "signing_seed_file:", "signing_seed_file: /nonexistent #", 1),
		fixture + "---\n{}\n",
	} {
		writeConfig(t, bad)
		if _, err := loadConfig(true); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
}

func TestClientDeployments(t *testing.T) {
	fixture := configFixture(t, "postgres://localhost/rhizome")
	primary := strings.SplitN(strings.TrimPrefix(fixture, "deployments:\n"), "clients:\n", 2)[0]
	second := strings.Replace(primary, "  primary:\n", "  second:\n", 1)
	second = strings.Replace(second, "id: '1'", "id: '2'", 1)
	fixture = strings.Replace(fixture, "clients:\n", second+"clients:\n", 1)
	client := strings.SplitN(strings.SplitN(fixture, "clients:\n", 2)[1], "backend:\n", 2)[0]
	fixture = strings.Replace(fixture, "backend:\n", strings.Replace(client, "deployment: primary", "deployment: second", 1)+"backend:\n", 1)
	writeConfig(t, fixture)
	c, err := loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.clients) != 2 || c.clients[0].chain.ChainID != 1 || c.clients[1].chain.ChainID != 2 ||
		c.clients[0].chain.FWSS != c.clients[1].chain.FWSS {
		t.Fatal("distinct chains with the same contract addresses were not loaded")
	}
	primaryClient := c.clients[0]
	if c.backend.deployment() != primaryClient.deployment() || c.backend.RPCURL != primaryClient.rpcURL {
		t.Fatal("client and backend roles do not share the named chain binding")
	}
	writeConfig(t, strings.Replace(fixture, "id: '1'", "id: '9223372036854775807'", 1))
	if _, err := loadConfig(true); err != nil {
		t.Fatalf("rejected maximum chain ID: %v", err)
	}
	for _, bad := range []string{
		strings.Replace(fixture, "deployment: second", "deployment: primary", 1),
		strings.Replace(fixture, "deployment: second", "deployment: missing", 1),
		strings.Replace(fixture, "backend:\n  deployment: primary", "backend:\n  deployment: missing", 1),
		strings.Replace(fixture, "  second:\n", "  primary:\n", 1),
		strings.Replace(fixture, "id: '2'", "id: '1'", 1),
		strings.Replace(fixture, "id: '1'", "id: '9223372036854775808'", 1),
		strings.Replace(fixture, "id: '1'", "id: '0'", 1),
		strings.Replace(fixture, "id: '1'", "id: '01'", 1),
	} {
		writeConfig(t, bad)
		if _, err := loadConfig(true); err == nil {
			t.Fatal("accepted invalid deployment configuration")
		}
	}

	for _, field := range []string{"pdp", "fwss", "filecoin_pay"} {
		t.Run("duplicate_chain_with_different_"+field, func(t *testing.T) {
			pinned := strings.Replace(second, "id: '2'", "id: '1'", 1)
			start := strings.Index(pinned, field+": ")
			end := strings.IndexByte(pinned[start:], '\n') + start
			conflict := pinned[:start] + fmt.Sprintf("%s: %q", field, "0x"+strings.Repeat("11", 20)) + pinned[end:]
			writeConfig(t, strings.Replace(fixture, second, conflict, 1))
			if _, err := loadConfig(true); err == nil {
				t.Fatal("accepted conflicting contract for the configured chain")
			}
		})
	}
}

func TestRetainedDeploymentsRequired(t *testing.T) {
	writeConfig(t, configFixture(t, "postgres://localhost/rhizome"))
	c, err := loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	d := clientservice.RequiredDeployment{Deployment: clientservice.Deployment{ChainID: 1, FWSS: strings.ToLower(c.clients[0].chain.FWSS.Hex())}, Client: c.clients[0].client.Hex(), Payee: c.clients[0].chain.Payee.Hex()}
	if err := requireDeployments(c.clients, []clientservice.RequiredDeployment{d}); err != nil {
		t.Fatal(err)
	}
	d.Payee = "0x1111111111111111111111111111111111111111"
	if err := requireDeployments(c.clients, []clientservice.RequiredDeployment{d}); err == nil {
		t.Fatal("accepted changed payee for a retained admission")
	}
	d.Payee = ""
	if err := requireDeployments(c.clients, []clientservice.RequiredDeployment{d}); err != nil {
		t.Fatal("retained upload unexpectedly required a payee", err)
	}
	d.Client = "0x1111111111111111111111111111111111111111"
	if err := requireDeployments(c.clients, []clientservice.RequiredDeployment{d}); err == nil {
		t.Fatal("accepted changed client identity")
	}
	d.ChainID = 2
	if err := requireDeployments(c.clients, []clientservice.RequiredDeployment{d}); err == nil {
		t.Fatal("accepted removal of a retained deployment")
	}
	tx := txmanager.ExecutionScope{ChainID: 1, FWSS: d.FWSS, Sender: c.clients[0].chain.Sender.Hex(), Target: c.clients[0].chain.Verifier.Hex()}
	if err := requireTransactionScopes(c.clients, []txmanager.ExecutionScope{tx}); err != nil {
		t.Fatal(err)
	}
	tx.Sender = "0x1111111111111111111111111111111111111111"
	if err := requireTransactionScopes(c.clients, []txmanager.ExecutionScope{tx}); err == nil {
		t.Fatal("accepted changed sender for retained transaction")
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

func TestNativeCurioRequiresExplicitLoopbackDevnet(t *testing.T) {
	p := providerConfig{ID: "skiff", RegistryID: 1, Audience: "skiff", BaseURL: "http://127.0.0.1:18080",
		Payee: "0x" + strings.Repeat("ab", 20), MaxSize: 1024, NativeDevnet: true}
	t.Setenv("RHIZOME_MODE", "")
	if _, err := loadProviders([]providerConfig{p}); err == nil {
		t.Fatal("enabled native Curio outside devnet mode")
	}
	t.Setenv("RHIZOME_MODE", "devnet")
	bad := p
	bad.BaseURL = "http://curio.example:18080"
	if _, err := loadProviders([]providerConfig{bad}); err == nil {
		t.Fatal("accepted a non-loopback native Curio origin")
	}
	got, err := loadProviders([]providerConfig{p})
	if err != nil || got[0].CreationURL != p.BaseURL+"/pdp/piece/uploads" ||
		got[0].PullURL != p.BaseURL+"/pdp/piece/pull" {
		t.Fatalf("wrong native Curio routes: %v", err)
	}
}
