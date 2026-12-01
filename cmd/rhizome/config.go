package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"gopkg.in/yaml.v3"
)

type config struct {
	databaseURL                                     string
	httpAddr, adminAddr, rpcURL, signerURL, genesis string
	filecoinPay                                     common.Address
	backend                                         backendConfig
	providers                                       []providerConfig
	client                                          common.Address
	chain                                           evm.Config
	exportTrace                                     bool
	grantIssuer, grantKeyID                         string
	grantSeed                                       []byte
}

type chainFile struct {
	ID          yaml.Node `yaml:"id"`
	Genesis     string    `yaml:"genesis"`
	RPCURL      string    `yaml:"rpc_url"`
	PDP         string    `yaml:"pdp"`
	FWSS        string    `yaml:"fwss"`
	FilecoinPay string    `yaml:"filecoin_pay"`
}

type configFile struct {
	Client struct {
		Chain  chainFile `yaml:"chain"`
		Sender string    `yaml:"sender"`
		Payee  string    `yaml:"payee"`
		Client string    `yaml:"client"`
	} `yaml:"client"`
	Backend struct {
		Chain         chainFile `yaml:"chain"`
		Payer         string    `yaml:"payer"`
		CreationDepth uint64    `yaml:"creation_depth"`
	} `yaml:"backend"`
	SignerURL string           `yaml:"signer_url"`
	Providers []providerConfig `yaml:"providers"`
	Grant     struct {
		Issuer          string `yaml:"issuer"`
		KeyID           string `yaml:"key_id"`
		SigningSeedFile string `yaml:"signing_seed_file"`
	} `yaml:"grant"`
	Database struct {
		URLFile string `yaml:"url_file"`
	} `yaml:"database"`
	HTTPAddr  string `yaml:"http_addr"`
	AdminAddr string `yaml:"admin_addr"`
}

func loadConfig(serve bool) (config, error) {
	var c config
	path := os.Getenv("RHIZOME_CONFIG")
	if path == "" {
		path = "/etc/rhizome/config.yaml"
	}
	f, err := os.Open(path)
	if err != nil {
		return c, errors.New("cannot open configuration file")
	}
	defer f.Close()
	var file configFile
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil {
		return c, errors.New("invalid configuration YAML")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return c, errors.New("configuration must contain one YAML document")
	}
	readSecret := func(path, name string) (string, error) {
		if path == "" {
			return "", fmt.Errorf("%s is required", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("cannot read %s", name)
		}
		value := strings.TrimSpace(string(data))
		if value == "" {
			return "", fmt.Errorf("%s must not be empty", name)
		}
		return value, nil
	}
	c.databaseURL, err = readSecret(file.Database.URLFile, "database.url_file")
	if err != nil {
		return c, err
	}
	validateChain := func(ch chainFile, name string) (*big.Int, error) {
		id, ok := new(big.Int).SetString(ch.ID.Value, 10)
		if ch.ID.Kind != yaml.ScalarNode || ch.ID.Tag != "!!str" || ch.ID.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) == 0 || !ok || id.Sign() <= 0 || !id.IsUint64() || id.String() != ch.ID.Value {
			return nil, fmt.Errorf("%s.id must be a quoted canonical positive uint64", name)
		}
		if !validHash(ch.Genesis) || !validURL(ch.RPCURL, false) || !validAddress(ch.PDP) || !validAddress(ch.FWSS) || !validAddress(ch.FilecoinPay) {
			return nil, fmt.Errorf("%s requires a valid genesis, RPC URL and contract addresses", name)
		}
		return id, nil
	}
	clientID, err := validateChain(file.Client.Chain, "client.chain")
	if err != nil {
		return c, err
	}
	backendID, err := validateChain(file.Backend.Chain, "backend.chain")
	if err != nil {
		return c, err
	}
	if !validAddress(file.Backend.Payer) || file.Backend.CreationDepth == 0 {
		return c, errors.New("backend requires a valid payer and positive creation_depth")
	}
	cc, bc := file.Client.Chain, file.Backend.Chain
	c.chain.ChainID = clientID
	c.chain.Verifier, c.chain.FWSS = common.HexToAddress(cc.PDP), common.HexToAddress(cc.FWSS)
	c.genesis, c.rpcURL, c.filecoinPay = cc.Genesis, cc.RPCURL, common.HexToAddress(cc.FilecoinPay)
	c.backend = backendConfig{ChainID: backendID.String(), Genesis: strings.ToLower(bc.Genesis), RPCURL: bc.RPCURL, Verifier: strings.ToLower(common.HexToAddress(bc.PDP).Hex()), FWSS: strings.ToLower(common.HexToAddress(bc.FWSS).Hex()), FilecoinPay: strings.ToLower(common.HexToAddress(bc.FilecoinPay).Hex()), Payer: strings.ToLower(common.HexToAddress(file.Backend.Payer).Hex()), CreationDepth: file.Backend.CreationDepth}
	if !serve {
		return c, nil
	}
	if !validAddress(file.Client.Sender) || !validAddress(file.Client.Payee) || !validAddress(file.Client.Client) {
		return c, errors.New("client requires valid sender, payee and client addresses")
	}
	if !validURL(file.SignerURL, false) {
		return c, errors.New("signer_url must be an absolute HTTP(S) URL")
	}
	c.chain.Sender, c.chain.Payee, c.client = common.HexToAddress(file.Client.Sender), common.HexToAddress(file.Client.Payee), common.HexToAddress(file.Client.Client)
	c.signerURL = file.SignerURL
	c.providers, err = loadProviders(file.Providers)
	if err != nil {
		return c, err
	}
	if file.Grant.Issuer == "" || file.Grant.KeyID == "" {
		return c, errors.New("grant issuer and key_id are required")
	}
	seed, err := readSecret(file.Grant.SigningSeedFile, "grant.signing_seed_file")
	if err != nil {
		return c, err
	}
	c.grantSeed, err = base64.StdEncoding.DecodeString(seed)
	if err != nil || len(c.grantSeed) != 32 {
		return c, errors.New("grant signing seed must encode a 32-byte Ed25519 seed as base64")
	}
	c.grantIssuer, c.grantKeyID = file.Grant.Issuer, file.Grant.KeyID
	c.httpAddr, c.adminAddr = file.HTTPAddr, file.AdminAddr
	if c.httpAddr == "" {
		c.httpAddr = ":8080"
	}
	if c.adminAddr == "" {
		c.adminAddr = ":9090"
	}
	c.exportTrace = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
	return c, nil
}
