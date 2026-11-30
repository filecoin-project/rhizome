// rhizome-devsigner holds only disposable devnet signing keys.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"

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
	deposit := os.Getenv("RHIZOME_SIGNER_CLEANUP_DEPOSIT_WEI")
	if deposit == "" {
		deposit = "100000000000000000" // Pinned PDP Fees.sol deposit: 0.1 FIL.
	}
	handler, err := signerrpc.New(os.Getenv("RHIZOME_SIGNER_PRIVATE_KEY"), signerrpc.Config{
		Sender:            common.HexToAddress(sender),
		Verifier:          common.HexToAddress(verifier),
		FWSS:              common.HexToAddress(fwss),
		CleanupDepositWei: deposit,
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
