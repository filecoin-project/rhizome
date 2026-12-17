package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"gopkg.in/yaml.v3"
)

type config struct {
	databaseURL                    string
	httpAddr, adminAddr, signerURL string
	backend                        backendConfig
	providers                      []providerConfig
	clients                        []clientConfig
	exportTrace                    bool
	grantIssuer, grantKeyID        string
	grantSeed                      []byte
}

type clientConfig struct {
	rpcURL      string
	filecoinPay common.Address
	client      common.Address
	chain       evm.Config
}

type chainFile struct {
	ID                yaml.Node `yaml:"id"`
	RPCURL            string    `yaml:"rpc_url"`
	PDP               string    `yaml:"pdp"`
	FWSS              string    `yaml:"fwss"`
	FilecoinPay       string    `yaml:"filecoin_pay"`
	TrustFinalizedTag bool      `yaml:"trust_finalized_tag"`
}

type configFile struct {
	Deployments map[string]chainFile `yaml:"deployments"`
	Clients     []struct {
		Deployment string `yaml:"deployment"`
		Sender     string `yaml:"sender"`
		Payee      string `yaml:"payee"`
		Client     string `yaml:"client"`
	} `yaml:"clients"`
	Backend struct {
		Deployment    string `yaml:"deployment"`
		Payer         string `yaml:"payer"`
		CreationDepth uint64 `yaml:"creation_depth"`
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

func loadConfig(command string) (config, error) {
	serve, register := command == "serve", command == "register-backend-dataset"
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
	type deployment struct {
		id                int64
		rpcURL            string
		verifier          common.Address
		fwss              common.Address
		pay               common.Address
		trustFinalizedTag bool
	}
	deployments := make(map[string]deployment, len(file.Deployments))
	chainIDs := make(map[int64]string, len(file.Deployments))
	for name, ch := range file.Deployments {
		if name == "" {
			return c, errors.New("deployment name must not be empty")
		}
		id, err := strconv.ParseInt(ch.ID.Value, 10, 64)
		if ch.ID.Kind != yaml.ScalarNode || ch.ID.Tag != "!!str" || ch.ID.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) == 0 || err != nil || id <= 0 || strconv.FormatInt(id, 10) != ch.ID.Value {
			return c, fmt.Errorf("deployments.%s.id must be a quoted canonical positive int64", name)
		}
		if (serve || command == "migrate" || register && name == file.Backend.Deployment) && !validURL(ch.RPCURL, false) {
			return c, fmt.Errorf("deployments.%s requires a valid RPC URL", name)
		}
		if !validAddress(ch.PDP) || !validAddress(ch.FWSS) || !validAddress(ch.FilecoinPay) {
			return c, fmt.Errorf("deployments.%s requires valid contract addresses", name)
		}
		if previous, ok := chainIDs[id]; ok {
			return c, fmt.Errorf("deployments %q and %q configure the same chain ID %d", previous, name, id)
		}
		chainIDs[id] = name
		deployments[name] = deployment{id, ch.RPCURL, common.HexToAddress(ch.PDP), common.HexToAddress(ch.FWSS),
			common.HexToAddress(ch.FilecoinPay), ch.TrustFinalizedTag}
	}
	bc, ok := deployments[file.Backend.Deployment]
	if !ok {
		return c, fmt.Errorf("unknown backend deployment %q", file.Backend.Deployment)
	}
	if !validAddress(file.Backend.Payer) || file.Backend.CreationDepth == 0 {
		return c, errors.New("backend requires a valid payer and positive creation_depth")
	}
	c.backend = backendConfig{ChainID: bc.id, RPCURL: bc.rpcURL, Verifier: strings.ToLower(bc.verifier.Hex()), FWSS: strings.ToLower(bc.fwss.Hex()), FilecoinPay: strings.ToLower(bc.pay.Hex()), Payer: strings.ToLower(common.HexToAddress(file.Backend.Payer).Hex()), CreationDepth: file.Backend.CreationDepth}
	if len(file.Clients) == 0 {
		return c, errors.New("at least one client deployment is required")
	}
	selectors := make(map[string]bool)
	for _, entry := range file.Clients {
		d, ok := deployments[entry.Deployment]
		if !ok {
			return c, fmt.Errorf("unknown client deployment %q", entry.Deployment)
		}
		if selectors[entry.Deployment] {
			return c, errors.New("duplicate client deployment")
		}
		selectors[entry.Deployment] = true
		if serve && (!validAddress(entry.Sender) || !validAddress(entry.Payee) || !validAddress(entry.Client)) {
			return c, errors.New("client requires valid sender, payee and client addresses")
		}
		c.clients = append(c.clients, clientConfig{
			rpcURL: d.rpcURL, filecoinPay: d.pay, client: common.HexToAddress(entry.Client),
			chain: evm.Config{ChainID: d.id, Verifier: d.verifier, FWSS: d.fwss,
				Sender: common.HexToAddress(entry.Sender), Payee: common.HexToAddress(entry.Payee),
				TrustFinalizedTag: d.trustFinalizedTag},
		})
	}
	if !serve && !register {
		return c, nil
	}
	c.providers, err = loadProviders(file.Providers)
	if err != nil {
		return c, err
	}
	if !serve {
		return c, nil
	}
	if file.Grant.Issuer == "" {
		return c, errors.New("grant issuer is required")
	}
	c.grantIssuer = file.Grant.Issuer
	if !validURL(file.SignerURL, false) {
		return c, errors.New("signer_url must be an absolute HTTP(S) URL")
	}
	c.signerURL = file.SignerURL
	if file.Grant.KeyID == "" {
		return c, errors.New("grant key_id is required")
	}
	seed, err := readSecret(file.Grant.SigningSeedFile, "grant.signing_seed_file")
	if err != nil {
		return c, err
	}
	c.grantSeed, err = base64.StdEncoding.DecodeString(seed)
	if err != nil || len(c.grantSeed) != 32 {
		return c, errors.New("grant signing seed must encode a 32-byte Ed25519 seed as base64")
	}
	c.grantKeyID = file.Grant.KeyID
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
