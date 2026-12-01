package main

import (
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
)

type config struct {
	databaseURL string
	httpAddr    string
	adminAddr   string
	rpcURL      string
	signerURL   string
	genesis     string
	filecoinPay common.Address
	backend     backendConfig
	providers   []providerConfig
	client      common.Address
	chain       evm.Config
	exportTrace bool
}

func loadConfig(serve bool) (config, error) {
	var c config
	var errs []error
	required := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
		return value
	}
	c.databaseURL = required("RHIZOME_DATABASE_URL")
	var err error
	c.backend, err = loadBackend()
	if err != nil {
		errs = append(errs, err)
	}
	c.chain.ChainID, _ = new(big.Int).SetString(required("RHIZOME_CHAIN_ID"), 10)
	if c.chain.ChainID == nil || c.chain.ChainID.Sign() <= 0 || !c.chain.ChainID.IsUint64() {
		errs = append(errs, errors.New("RHIZOME_CHAIN_ID must be a positive uint64"))
	}
	c.genesis = required("RHIZOME_CHAIN_GENESIS")
	if !validHash(c.genesis) {
		errs = append(errs, errors.New("RHIZOME_CHAIN_GENESIS must be a nonzero hash"))
	}
	address := func(name string) common.Address {
		value := required(name)
		if !common.IsHexAddress(value) || common.HexToAddress(value) == (common.Address{}) {
			errs = append(errs, fmt.Errorf("%s must be a nonzero EVM address", name))
		}
		return common.HexToAddress(value)
	}
	endpoint := func(name string) string {
		value := required(name)
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
			errs = append(errs, fmt.Errorf("%s must be an absolute HTTP(S) URL without credentials, query, or fragment", name))
		}
		return value
	}
	c.chain.Verifier = address("RHIZOME_PDP_ADDRESS")
	c.chain.FWSS = address("RHIZOME_FWSS_ADDRESS")
	c.filecoinPay = address("RHIZOME_FILECOIN_PAY_ADDRESS")
	c.rpcURL = endpoint("RHIZOME_RPC_URL")
	if !serve {
		return c, errors.Join(errs...)
	}
	c.providers, err = loadProviders()
	if err != nil {
		errs = append(errs, err)
	}
	c.chain.Sender = address("RHIZOME_SENDER_ADDRESS")
	c.chain.Payee = address("RHIZOME_PAYEE_ADDRESS")
	c.client = address("RHIZOME_CLIENT_ADDRESS")
	c.signerURL = endpoint("RHIZOME_SIGNER_URL")
	c.httpAddr = listenAddress("RHIZOME_HTTP_ADDR", 8080)
	c.adminAddr = listenAddress("RHIZOME_ADMIN_ADDR", 9090)
	c.exportTrace = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
	return c, errors.Join(errs...)
}

func listenAddress(name string, port int) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return ":" + strconv.Itoa(port)
}
