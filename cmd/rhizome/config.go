package main

import (
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/evm"
)

type config struct {
	databaseURL  string
	httpAddr     string
	adminAddr    string
	rpcURL       string
	signerURL    string
	curioPDP     string
	curioRead    string
	curioPayee   common.Address
	backendDepth uint64
	client       common.Address
	token        string
	chain        evm.Config
	exportTrace  bool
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
	if !serve {
		return c, errors.Join(errs...)
	}
	if os.Getenv("RHIZOME_MODE") != "devnet" || os.Getenv("RHIZOME_CHAIN_ID") != "31415926" {
		errs = append(errs, errors.New("serving requires RHIZOME_MODE=devnet and RHIZOME_CHAIN_ID=31415926"))
	}
	c.chain.ChainID = big.NewInt(31415926)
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
	c.chain.Sender = address("RHIZOME_SENDER_ADDRESS")
	c.chain.Payee = address("RHIZOME_PAYEE_ADDRESS")
	c.curioPayee = address("RHIZOME_CURIO_PAYEE_ADDRESS")
	if c.curioPayee == c.chain.Sender {
		errs = append(errs, errors.New("the backend SP payee must differ from the MSP worker"))
	}
	c.backendDepth = 2
	if value := os.Getenv("RHIZOME_BACKEND_CONFIRMATIONS"); value != "" {
		depth, err := strconv.ParseUint(value, 10, 64)
		if err != nil || depth == 0 {
			errs = append(errs, errors.New("RHIZOME_BACKEND_CONFIRMATIONS must be a positive integer"))
		} else {
			c.backendDepth = depth
		}
	}
	c.client = address("RHIZOME_CLIENT_ADDRESS")
	c.token = required("RHIZOME_CLIENT_TOKEN")
	if len(c.token) < 16 || strings.ContainsAny(c.token, " \r\n\t") {
		errs = append(errs, errors.New("RHIZOME_CLIENT_TOKEN must contain at least 16 characters and no whitespace"))
	}
	c.rpcURL = endpoint("RHIZOME_RPC_URL")
	c.signerURL = endpoint("RHIZOME_SIGNER_URL")
	c.curioPDP = endpoint("RHIZOME_CURIO_SERVICE_URL")
	c.curioRead = endpoint("RHIZOME_CURIO_RETRIEVAL_URL")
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
