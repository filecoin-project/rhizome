package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/txmanager"
)

func TestMigrationVerifiesEachChainBeforePinning(t *testing.T) {
	var sharedProbes atomic.Int32
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method != "eth_chainId" {
			t.Errorf("unexpected chain startup request: %q, %v", req.Method, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result := "0x10000000000000002" // Overflow with low bits equal to chain 2.
		if r.URL.Path == "/shared" {
			sharedProbes.Add(1)
			result = "0x1"
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, req.ID, result)
	}))
	defer rpc.Close()
	fixture, _ := twoDeploymentFixture(t)
	fixture = strings.Replace(fixture, "http://127.0.0.1:18545", rpc.URL+"/shared", 1)
	writeConfig(t, strings.Replace(fixture, "http://127.0.0.1:18545", rpc.URL+"/overflow", 1))
	err := run(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), []string{"migrate"})
	if err == nil || err.Error() != "could not verify client network identity" || sharedProbes.Load() != 1 {
		t.Fatalf("migration error = %v, shared chain probes = %d", err, sharedProbes.Load())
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

func TestProviderOrigin(t *testing.T) {
	p := providerConfig{ID: "sp1", RegistryID: 1, BaseURL: "https://sp.example", Audience: "sp1", Payee: "0x1111111111111111111111111111111111111111", MaxSize: 127}
	providers, err := loadProviders([]providerConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	baseline := providers[0]
	if baseline.CreationURL != "https://sp.example/tus" {
		t.Fatalf("wrong creation route: %s", baseline.CreationURL)
	}
	p.BaseURL += "/"
	withSlash, err := loadProviders([]providerConfig{p})
	if err != nil || withSlash[0].CreationURL != baseline.CreationURL {
		t.Fatalf("equivalent origin changed the upload endpoint: %v", err)
	}
	p.BaseURL, p.ID = "https://new.example", "renamed"
	moved, err := loadProviders([]providerConfig{p})
	if err != nil || moved[0].CreationURL == baseline.CreationURL || moved[0].storageID() != baseline.storageID() {
		t.Fatalf("moving the SP changed its identity or kept the old route: %v", err)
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
	c, err := loadConfig("serve")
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
		if _, err := loadConfig("serve"); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
}

func twoDeploymentFixture(t *testing.T) (fixture, second string) {
	t.Helper()
	fixture = configFixture(t, "postgres://localhost/rhizome")
	primary := strings.SplitN(strings.TrimPrefix(fixture, "deployments:\n"), "clients:\n", 2)[0]
	second = strings.Replace(primary, "  primary:\n", "  second:\n", 1)
	second = strings.Replace(second, "id: '1'", "id: '2'", 1)
	fixture = strings.Replace(fixture, "clients:\n", second+"clients:\n", 1)
	client := strings.SplitN(strings.SplitN(fixture, "clients:\n", 2)[1], "backend:\n", 2)[0]
	return strings.Replace(fixture, "backend:\n", strings.Replace(client, "deployment: primary", "deployment: second", 1)+"backend:\n", 1), second
}

func TestClientDeployments(t *testing.T) {
	fixture, second := twoDeploymentFixture(t)
	writeConfig(t, fixture)
	c, err := loadConfig("serve")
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
	if _, err := loadConfig("serve"); err != nil {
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
		if _, err := loadConfig("serve"); err == nil {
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
			if _, err := loadConfig("serve"); err == nil {
				t.Fatal("accepted conflicting contract for the configured chain")
			}
		})
	}
}

func TestRetainedDeploymentsRequired(t *testing.T) {
	writeConfig(t, configFixture(t, "postgres://localhost/rhizome"))
	c, err := loadConfig("serve")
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

func TestOperatorAndMigrationConfigDependencies(t *testing.T) {
	fixture := configFixture(t, "postgres://localhost/rhizome")
	fixture = strings.Replace(fixture, "signing_seed_file:", "signing_seed_file: /nonexistent #", 1)
	writeConfig(t, fixture)
	if _, err := loadConfig("migrate"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig("serve"); err == nil {
		t.Fatal("serve accepted missing grant seed")
	}
	writeConfig(t, strings.ReplaceAll(fixture, "rpc_url: http://127.0.0.1:18545", `rpc_url: ""`))
	for _, command := range []string{"set-backend-dataset-eligible", "mark-backend-dataset-lost"} {
		if _, err := loadConfig(command); err != nil {
			t.Fatalf("%s depends on an RPC endpoint: %v", command, err)
		}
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
