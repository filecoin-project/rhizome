package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/txmanager"
)

type backendConfig struct {
	ChainID                            int64
	FWSS, Verifier, FilecoinPay, Payer string
	RPCURL                             string
	CreationDepth                      uint64
}

func (c backendConfig) binding() storage.Binding {
	return storage.Binding{ChainID: c.ChainID, FWSS: c.FWSS, Verifier: c.Verifier, FilecoinPay: c.FilecoinPay, Payer: c.Payer}
}

func (c clientConfig) deployment() chainevidence.Deployment {
	return chainevidence.Deployment{ChainID: c.chain.ChainID,
		Verifier: c.chain.Verifier, FWSS: c.chain.FWSS, FilecoinPay: c.filecoinPay}
}

func (c backendConfig) deployment() chainevidence.Deployment {
	return chainevidence.Deployment{ChainID: c.ChainID,
		Verifier: common.HexToAddress(c.Verifier), FWSS: common.HexToAddress(c.FWSS),
		FilecoinPay: common.HexToAddress(c.FilecoinPay)}
}

func requireDeployments(configured []clientConfig, required []clientservice.RequiredDeployment) error {
	available := make(map[clientservice.Deployment]clientConfig, len(configured))
	for _, c := range configured {
		available[clientservice.Deployment{ChainID: c.chain.ChainID, FWSS: strings.ToLower(c.chain.FWSS.Hex())}] = c
	}
	for _, d := range required {
		c, ok := available[d.Deployment]
		if !ok || c.client != common.HexToAddress(d.Client) || (d.Payee != "" && c.chain.Payee != common.HexToAddress(d.Payee)) {
			return fmt.Errorf("retained client deployment %d/%s and its client identity and admission payee must remain configured", d.ChainID, d.FWSS)
		}
	}
	return nil
}

func requireTransactionScopes(configured []clientConfig, required []txmanager.ExecutionScope) error {
	available := make(map[clientservice.Deployment]clientConfig, len(configured))
	for _, c := range configured {
		available[clientservice.Deployment{ChainID: c.chain.ChainID, FWSS: strings.ToLower(c.chain.FWSS.Hex())}] = c
	}
	for _, d := range required {
		c, ok := available[clientservice.Deployment{ChainID: d.ChainID, FWSS: d.FWSS}]
		if !ok || c.chain.Sender != common.HexToAddress(d.Sender) || c.chain.Verifier != common.HexToAddress(d.Target) {
			return fmt.Errorf("retained transaction scope for %d/%s must remain configured", d.ChainID, d.FWSS)
		}
	}
	return nil
}

type providerConfig struct {
	ID                                 string `yaml:"id"`
	RegistryID                         uint64 `yaml:"registry_id"`
	BaseURL                            string `yaml:"base_url"`
	Audience                           string `yaml:"audience"`
	Payee                              string `yaml:"payee"`
	PDPURL, RetrievalURL, CreationURL  string `yaml:"-"`
	RefreshURL, PullURL, PullStatusURL string `yaml:"-"`
	MaxSize                            uint64 `yaml:"max_size"`
	Approved                           bool   `yaml:"approved"`
	Endorsed                           bool   `yaml:"endorsed"`
	AllowApprovedUpload                bool   `yaml:"allow_approved_upload"`
	NativeDevnet                       bool   `yaml:"native_devnet"`
}

// Scope fences persisted work from being sent to a different provider
// service after reconfiguration. Key and signer transport rotation are allowed.
func (p providerConfig) scope(issuer string) string {
	profile := "tus"
	if p.NativeDevnet {
		profile = "native-devnet"
	}
	fields, _ := json.Marshal([]string{"rhizome-provider:v3", profile, issuer, p.Audience,
		strconv.FormatUint(p.RegistryID, 10), common.HexToAddress(p.Payee).Hex(),
		p.PDPURL, p.CreationURL, p.RetrievalURL, p.PullURL, p.PullStatusURL, p.RefreshURL})
	digest := sha256.Sum256(fields)
	return hex.EncodeToString(digest[:])
}

func loadProviders(providers []providerConfig) ([]providerConfig, error) {
	seen := make(map[string]bool, len(providers))
	seenRegistry := make(map[uint64]bool, len(providers))
	for i := range providers {
		p := &providers[i]
		if p.ID == "" || seen[p.ID] || p.RegistryID == 0 || seenRegistry[p.RegistryID] || !validAddress(p.Payee) || p.Audience == "" {
			return nil, errors.New("provider requires unique id and positive registry_id, payee and audience")
		}
		seen[p.ID] = true
		seenRegistry[p.RegistryID] = true
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
			return nil, fmt.Errorf("provider %q requires an origin as base_url", p.ID)
		}
		if p.NativeDevnet {
			if os.Getenv("RHIZOME_MODE") != "devnet" || !pdphttp.ValidLoopbackURL(p.BaseURL) {
				return nil, fmt.Errorf("provider %q: native Curio requires RHIZOME_MODE=devnet and a loopback HTTP origin", p.ID)
			}
		} else if !validURL(p.BaseURL, true) {
			return nil, fmt.Errorf("provider %q requires an HTTPS origin as base_url", p.ID)
		}
		if p.MaxSize < 127 || p.MaxSize > devnetwitness.MaxRawSize {
			return nil, fmt.Errorf("provider %q requires a size limit in [127, %d]", p.ID, devnetwitness.MaxRawSize)
		}
		origin := strings.TrimSuffix(p.BaseURL, "/")
		p.PDPURL = origin
		p.RetrievalURL = origin + "/public/"
		if p.NativeDevnet {
			p.CreationURL = origin + "/pdp/piece/uploads"
			p.PullURL = origin + "/pdp/piece/pull"
		} else {
			p.CreationURL = origin + "/tus"
			p.RefreshURL = origin + "/pdp/staging/refresh"
			p.PullURL = origin + "/pdp/pulls"
			p.PullStatusURL = origin + "/pdp/pulls/status"
		}
	}
	return providers, nil
}

func loadGrantSigner(c config) (*staging.Signer, error) {
	return staging.NewSigner(c.grantIssuer, c.grantKeyID, ed25519.NewKeyFromSeed(c.grantSeed))
}

func validAddress(s string) bool {
	return common.IsHexAddress(s) && common.HexToAddress(s) != (common.Address{})
}

func validURL(s string, https bool) bool {
	u, err := url.Parse(s)
	return err == nil && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery &&
		(u.Scheme == "https" || !https && u.Scheme == "http")
}

func checkNetwork(ctx context.Context, endpoint string, chainID int64) error {
	client, err := rpc.DialContext(ctx, endpoint)
	if err != nil {
		return err
	}
	defer client.Close()
	var observed hexutil.Big
	if err := client.CallContext(ctx, &observed, "eth_chainId"); err != nil {
		return err
	}
	if id := (*big.Int)(&observed); !id.IsInt64() || id.Int64() != chainID {
		return errors.New("chain RPC chain ID does not match configured identity")
	}
	return nil
}
