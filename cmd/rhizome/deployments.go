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
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/storage"
)

type backendConfig struct {
	ChainID, Genesis, FWSS, Verifier, FilecoinPay, Payer string
	RPCURL                                               string
	CreationDepth                                        uint64
}

func (c backendConfig) binding() storage.Binding {
	return storage.Binding{ChainID: c.ChainID, Genesis: c.Genesis, FWSS: c.FWSS, Verifier: c.Verifier, FilecoinPay: c.FilecoinPay, Payer: c.Payer}
}

func (c config) deployments() (client, backend chainevidence.Deployment) {
	client = chainevidence.Deployment{ChainID: c.chain.ChainID.String(), Genesis: common.HexToHash(c.genesis),
		Verifier: c.chain.Verifier, FWSS: c.chain.FWSS, FilecoinPay: c.filecoinPay}
	backend = chainevidence.Deployment{ChainID: c.backend.ChainID, Genesis: common.HexToHash(c.backend.Genesis),
		Verifier: common.HexToAddress(c.backend.Verifier), FWSS: common.HexToAddress(c.backend.FWSS),
		FilecoinPay: common.HexToAddress(c.backend.FilecoinPay)}
	return client, backend
}

type providerConfig struct {
	ID                                 string `yaml:"id"`
	BaseURL                            string `yaml:"base_url"`
	Audience                           string `yaml:"audience"`
	Payee                              string `yaml:"payee"`
	PDPURL, RetrievalURL, CreationURL  string `yaml:"-"`
	RefreshURL, PullURL, PullStatusURL string `yaml:"-"`
	MaxSize                            uint64 `yaml:"max_size"`
	Approved                           bool   `yaml:"approved"`
	Endorsed                           bool   `yaml:"endorsed"`
	AllowApprovedUpload                bool   `yaml:"allow_approved_upload"`
}

// Scope fences persisted work from being sent to a different provider
// service after reconfiguration. Key and signer transport rotation are allowed.
func (p providerConfig) scope() string {
	fields, _ := json.Marshal([]string{"rhizome-provider:v1", p.Audience,
		common.HexToAddress(p.Payee).Hex(), p.PDPURL, p.RetrievalURL, p.PullURL, p.PullStatusURL, p.RefreshURL})
	digest := sha256.Sum256(fields)
	return hex.EncodeToString(digest[:])
}

func loadProviders(providers []providerConfig) ([]providerConfig, error) {
	seen := make(map[string]bool, len(providers))
	for i := range providers {
		p := &providers[i]
		if p.ID == "" || seen[p.ID] || !validAddress(p.Payee) || p.Audience == "" {
			return nil, errors.New("provider requires unique ID, payee and audience")
		}
		seen[p.ID] = true
		u, err := url.Parse(p.BaseURL)
		if err != nil || !validURL(p.BaseURL, true) || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
			return nil, fmt.Errorf("provider %q requires an HTTPS origin as base_url", p.ID)
		}
		if p.MaxSize < 127 || p.MaxSize > devnetwitness.MaxRawSize {
			return nil, fmt.Errorf("provider %q requires a size limit in [127, %d]", p.ID, devnetwitness.MaxRawSize)
		}
		origin := strings.TrimSuffix(p.BaseURL, "/")
		p.PDPURL = p.BaseURL
		p.RetrievalURL = origin + "/public/"
		p.CreationURL = origin + "/tus"
		p.RefreshURL = origin + "/pdp/staging/refresh"
		p.PullURL = origin + "/pdp/pulls"
		p.PullStatusURL = origin + "/pdp/pulls/status"
	}
	return providers, nil
}

func loadGrantSigner(c config) (*staging.Signer, error) {
	return staging.NewSigner(c.grantIssuer, c.grantKeyID, ed25519.NewKeyFromSeed(c.grantSeed))
}

func validAddress(s string) bool {
	return common.IsHexAddress(s) && common.HexToAddress(s) != (common.Address{})
}

func validHash(s string) bool {
	var hash common.Hash
	return hash.UnmarshalText([]byte(s)) == nil && hash != (common.Hash{})
}

func validURL(s string, https bool) bool {
	u, err := url.Parse(s)
	return err == nil && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery &&
		(u.Scheme == "https" || !https && u.Scheme == "http")
}

func checkNetwork(ctx context.Context, endpoint, chainID, expected string) error {
	client, err := rpc.DialContext(ctx, endpoint)
	if err != nil {
		return err
	}
	defer client.Close()
	var observed hexutil.Big
	if err := client.CallContext(ctx, &observed, "eth_chainId"); err != nil {
		return err
	}
	if (*big.Int)(&observed).String() != chainID {
		return errors.New("chain RPC chain ID does not match configured identity")
	}
	block, err := chainevidence.ReadBlock(ctx, client, "0x0")
	if err != nil {
		return err
	}
	if block == nil || uint64(*block.Number) != 0 || block.Hash != common.HexToHash(expected) {
		return errors.New("chain RPC genesis does not match configured identity")
	}
	return nil
}
