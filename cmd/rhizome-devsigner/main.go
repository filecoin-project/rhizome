// rhizome-devsigner holds only disposable devnet signing keys.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/filecoin-project/rhizome/internal/signerrpc"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	if os.Getenv("RHIZOME_MODE") != "devnet" {
		return errors.New("RHIZOME_MODE=devnet is required")
	}
	if os.Getenv("RHIZOME_CHAIN_ID") != strconv.FormatUint(signerrpc.DevnetChainID, 10) {
		return errors.New("RHIZOME_CHAIN_ID must be 31415926")
	}
	sender := os.Getenv("RHIZOME_SENDER_ADDRESS")
	if !common.IsHexAddress(sender) {
		return errors.New("RHIZOME_SENDER_ADDRESS must be an EVM address")
	}
	verifier := os.Getenv("RHIZOME_PDP_ADDRESS")
	if !common.IsHexAddress(verifier) {
		return errors.New("RHIZOME_PDP_ADDRESS must be an EVM address")
	}
	fwss := os.Getenv("RHIZOME_FWSS_ADDRESS")
	if !common.IsHexAddress(fwss) {
		return errors.New("RHIZOME_FWSS_ADDRESS must be an EVM address")
	}
	curioPayee := os.Getenv("RHIZOME_CURIO_PAYEE_ADDRESS")
	if !common.IsHexAddress(curioPayee) {
		return errors.New("RHIZOME_CURIO_PAYEE_ADDRESS must be an EVM address")
	}
	chain, err := openChain(ctx, os.Getenv("RHIZOME_RPC_URL"))
	if err != nil {
		return err
	}
	defer chain.Close()
	deposit := os.Getenv("RHIZOME_SIGNER_CLEANUP_DEPOSIT_WEI")
	if deposit == "" {
		deposit = "100000000000000000" // Pinned PDP Fees.sol deposit: 0.1 FIL.
	}
	handler, err := signerrpc.New(os.Getenv("RHIZOME_SIGNER_PRIVATE_KEY"), signerrpc.Config{
		Sender:            common.HexToAddress(sender),
		Verifier:          common.HexToAddress(verifier),
		FWSS:              common.HexToAddress(fwss),
		CurioPayee:        common.HexToAddress(curioPayee),
		CleanupDepositWei: deposit,
		MaxProofFeeWei:    os.Getenv("RHIZOME_SIGNER_MAX_PROOF_FEE_WEI"),
		Chain:             chain,
	})
	if err != nil {
		return err
	}
	addr, err := listenAddress(os.Getenv("RHIZOME_SIGNER_ADDR"))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}

func openChain(ctx context.Context, endpoint string) (*rpc.Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("RHIZOME_RPC_URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	chain, err := rpc.DialContext(ctx, endpoint)
	if err != nil {
		return nil, errors.New("could not open devnet RPC")
	}
	var chainID hexutil.Uint64
	if err := chain.CallContext(ctx, &chainID, "eth_chainId"); err != nil || chainID != signerrpc.DevnetChainID {
		chain.Close()
		return nil, errors.New("RPC must report the disposable devnet chain ID")
	}
	return chain, nil
}

func listenAddress(addr string) (string, error) {
	if addr == "" {
		return "127.0.0.1:9091", nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return "", errors.New("RHIZOME_SIGNER_ADDR must be a loopback IP address and port")
	}
	return addr, nil
}
