package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/providerio"
	"github.com/filecoin-project/rhizome/internal/storage"
	"github.com/filecoin-project/rhizome/internal/witness"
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
	ID, Audience, Payee, SignerURL          string
	PDPURL, RetrievalURL, CreationURL       string
	RefreshURL, PullURL, PullStatusURL      string
	MaxSize                                 uint64
	Approved, Endorsed, AllowApprovedUpload bool
}

func (p providerConfig) eligible() bool { return p.Approved || p.Endorsed }

func (p providerConfig) uploadEligible() bool {
	return p.CreationURL != "" && (p.Endorsed || p.Approved && p.AllowApprovedUpload)
}

// Scope fences persisted work from being sent to a different provider
// service after reconfiguration. Key and signer transport rotation are allowed.
func (p providerConfig) scope() string {
	fields, _ := json.Marshal([]string{"rhizome-provider:v1", p.Audience,
		common.HexToAddress(p.Payee).Hex(), p.PDPURL, p.RetrievalURL, p.PullURL, p.PullStatusURL, p.RefreshURL})
	digest := sha256.Sum256(fields)
	return hex.EncodeToString(digest[:])
}

func loadBackend() (backendConfig, error) {
	var c backendConfig
	if err := readJSONEnv("RHIZOME_BACKEND", &c); err != nil {
		return c, err
	}
	id, ok := new(big.Int).SetString(c.ChainID, 10)
	if !ok || id.Sign() <= 0 || !id.IsUint64() || id.String() != c.ChainID || !validHash(c.Genesis) || !validURL(c.RPCURL, false) || c.CreationDepth == 0 {
		return c, errors.New("RHIZOME_BACKEND requires a canonical chain ID, genesis hash, RPC URL and positive creation depth")
	}
	for _, addr := range []*string{&c.FWSS, &c.Verifier, &c.FilecoinPay, &c.Payer} {
		if !validAddress(*addr) {
			return c, errors.New("RHIZOME_BACKEND requires FWSS, verifier, Filecoin Pay and payer addresses")
		}
		*addr = strings.ToLower(common.HexToAddress(*addr).Hex())
	}
	c.Genesis = strings.ToLower(c.Genesis)
	return c, nil
}

func loadProviders() ([]providerConfig, error) {
	var providers []providerConfig
	if err := readJSONEnv("RHIZOME_PROVIDERS", &providers); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(providers))
	for _, p := range providers {
		if p.ID == "" || seen[p.ID] || !validAddress(p.Payee) || p.Audience == "" || !validURL(p.SignerURL, false) {
			return nil, errors.New("provider requires unique ID, payee, audience and signer endpoint")
		}
		seen[p.ID] = true
		for _, endpoint := range []string{p.PDPURL, p.RetrievalURL, p.RefreshURL, p.PullURL, p.PullStatusURL} {
			if !validURL(endpoint, true) {
				return nil, fmt.Errorf("provider %q requires HTTPS PDP, retrieval, refresh, pull and pull status endpoints", p.ID)
			}
		}
		if p.CreationURL != "" && (!validURL(p.CreationURL, true) || p.MaxSize < 127 || p.MaxSize > witness.MaxRawSize) {
			return nil, fmt.Errorf("provider %q requires HTTPS tus creation and a size limit in [127, %d]", p.ID, witness.MaxRawSize)
		}
	}
	return providers, nil
}

func loadGrantSigner() (*providerio.Signer, error) {
	seed, err := base64.StdEncoding.DecodeString(os.Getenv("RHIZOME_GRANT_SIGNING_SEED"))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("RHIZOME_GRANT_SIGNING_SEED must encode a 32-byte Ed25519 seed as base64")
	}
	return providerio.NewSigner(os.Getenv("RHIZOME_GRANT_ISSUER"), os.Getenv("RHIZOME_GRANT_KEY_ID"), ed25519.NewKeyFromSeed(seed))
}

func readJSONEnv(name string, dst any) error {
	if err := json.Unmarshal([]byte(os.Getenv(name)), dst); err != nil {
		return fmt.Errorf("%s must be valid JSON", name)
	}
	return nil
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
