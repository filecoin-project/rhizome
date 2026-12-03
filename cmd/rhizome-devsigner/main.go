// rhizome-devsigner holds only disposable devnet signing keys.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/filecoin-project/rhizome/internal/platform/signer/signerrpc"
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
	var curioPayees []common.Address
	for _, payee := range strings.Split(os.Getenv("RHIZOME_CURIO_PAYEE_ADDRESSES"), ",") {
		payee = strings.TrimSpace(payee)
		if !common.IsHexAddress(payee) || common.HexToAddress(payee) == (common.Address{}) {
			return errors.New("RHIZOME_CURIO_PAYEE_ADDRESSES must contain nonzero EVM addresses separated by commas")
		}
		curioPayees = append(curioPayees, common.HexToAddress(payee))
	}
	addr, err := listenAddress(os.Getenv("RHIZOME_SIGNER_ADDR"))
	if err != nil {
		return err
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
		CurioPayees:       curioPayees,
		CleanupDepositWei: deposit,
		MaxProofFeeWei:    os.Getenv("RHIZOME_SIGNER_MAX_PROOF_FEE_WEI"),
		Chain:             chain,
	})
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return diagnostic("could not listen on RHIZOME_SIGNER_ADDR", err)
	}
	defer listener.Close()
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
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case err := <-serveErr:
		return diagnostic("signer HTTP server stopped", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return diagnostic("signer HTTP shutdown failed", err)
		}
		return nil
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
		return nil, diagnostic("could not open devnet RPC", err)
	}
	var chainID hexutil.Uint64
	if err := chain.CallContext(ctx, &chainID, "eth_chainId"); err != nil {
		chain.Close()
		return nil, diagnostic("could not read devnet RPC chain ID", err)
	}
	if chainID != signerrpc.DevnetChainID {
		chain.Close()
		return nil, errors.New("RPC chain ID does not match the disposable devnet chain ID (31415926)")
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

// Only emit safe error classes and numeric protocol codes, never err.Error().
func diagnostic(stage string, err error) error {
	if reason := errorClass(err); reason != "" {
		return fmt.Errorf("%s: %s", stage, reason)
	}
	return errors.New(stage)
}

func errorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, syscall.EADDRINUSE):
		return "address already in use"
	case errors.Is(err, syscall.EACCES):
		return "permission denied"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, rpc.ErrNoResult):
		return "missing JSON-RPC result"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "incomplete response"
	}
	if httpErr, ok := errors.AsType[rpc.HTTPError](err); ok {
		return fmt.Sprintf("HTTP status %d", httpErr.StatusCode)
	}
	if rpcErr, ok := errors.AsType[rpc.Error](err); ok {
		return fmt.Sprintf("JSON-RPC code %d", rpcErr.ErrorCode())
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "invalid JSON response"
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return "unexpected JSON result type"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return "network timeout"
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return "HTTP transport failed"
	}
	if _, ok := errors.AsType[*net.AddrError](err); ok {
		return "invalid network address"
	}
	return ""
}
