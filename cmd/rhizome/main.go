package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/backend"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/fulfillment"
	"github.com/filecoin-project/rhizome/internal/fulfillmentstore"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, logger, os.Args[1:]); err != nil {
		logger.Error("rhizome stopped", "reason", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, args []string) error {
	serve := true
	if len(args) != 0 {
		if len(args) != 1 || (args[0] != "serve" && args[0] != "migrate") {
			return errors.New("usage: rhizome [serve|migrate]")
		}
		serve = args[0] == "serve"
	}
	cfg, err := loadConfig(serve)
	if err != nil {
		return err
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.databaseURL)
	if err != nil {
		return diagnostic("invalid RHIZOME_DATABASE_URL", err)
	}
	poolCfg.MaxConns = 12
	poolCfg.ConnConfig.ConnectTimeout = 4 * time.Second
	poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = "2000"
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return diagnostic("could not initialize PostgreSQL pool", err)
	}
	defer pool.Close()
	db := store.New(pool)
	workDB := fulfillmentstore.New(pool)
	if !serve {
		if err := db.Migrate(ctx); err != nil {
			return diagnostic("PostgreSQL migration failed", err)
		}
		if err := workDB.Migrate(ctx); err != nil {
			return diagnostic("fulfillment migration failed", err)
		}
		return nil
	}
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := db.Ready(startup); err != nil {
		return diagnostic("admission database not ready (check PostgreSQL and run rhizome migrate)", err)
	}
	if err := workDB.Ready(startup); err != nil {
		return diagnostic("fulfillment database not ready (check PostgreSQL and run rhizome migrate)", err)
	}
	signer, err := connectSigner(startup, cfg)
	if err != nil {
		return err
	}
	defer signer.Close()
	chain, err := evm.Dial(startup, cfg.rpcURL, cfg.chain, signer)
	if err != nil {
		return diagnostic("could not verify devnet chain (check RHIZOME_RPC_URL and chain ID)", err)
	}
	defer chain.Close()
	curio, err := backend.Open(startup, backend.Config{
		RPCURL: cfg.rpcURL, ServiceURL: cfg.curioPDP, ChainID: cfg.chain.ChainID,
		Verifier: cfg.chain.Verifier, FWSS: cfg.chain.FWSS, Payer: cfg.chain.Sender, Payee: cfg.curioPayee, Depth: cfg.backendDepth,
	}, signer)
	if err != nil {
		return diagnostic("could not initialize the Curio backend adapter", err)
	}
	defer curio.Close()
	proofRPC, err := rpc.DialContext(startup, cfg.rpcURL)
	if err != nil {
		return diagnostic("could not initialize proving chain access", err)
	}
	defer proofRPC.Close()
	prover, err := proving.New(proving.Config{Verifier: cfg.chain.Verifier, FWSS: cfg.chain.FWSS, Sender: cfg.chain.Sender}, proofRPC)
	if err != nil {
		// proving.New validates local configuration using literal errors.
		return err
	}
	if cfg.exportTrace {
		otel.SetLogger(logr.FromSlogHandler(telemetryLogHandler{logger.Handler()}))
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			logger.Warn("OpenTelemetry error", "reason", errorClass(err))
		}))
	}
	obs, flush, err := telemetry.New(startup, logger, cfg.exportTrace)
	if err != nil {
		return diagnostic("could not initialize telemetry", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := flush(flushCtx); err != nil {
			logger.Warn("trace flush failed", "reason", errorClass(err))
		}
	}()
	const providerID store.ProviderID = "devnet-curio"
	route := store.ProviderRoute{ServiceURL: cfg.curioPDP, RetrievalURL: cfg.curioRead}
	api, err := clientservice.New(clientservice.Config{
		Chain: cfg.chain, Client: cfg.client, Token: cfg.token,
		ProviderID: providerID, Route: route,
	}, db, chain, obs)
	if err != nil {
		return err
	}
	fulfill := fulfillment.New(workDB, db, chain, curio, prover, cfg.chain, providerID, obs, logger)
	return serveHTTP(ctx, cfg, db, workDB, api, txmanager.New(db, chain, cfg.chain, obs, logger), fulfill, obs, logger)
}

func connectSigner(ctx context.Context, cfg config) (*evm.RPCSigner, error) {
	signer, err := evm.DialSigner(ctx, cfg.signerURL)
	if err != nil {
		return nil, diagnostic("could not initialize signer connection", err)
	}
	if err := signer.CheckScope(ctx, cfg.chain, cfg.curioPayee); err != nil {
		signer.Close()
		return nil, diagnostic("signer scope check failed (check signer availability and configuration)", err)
	}
	return signer, nil
}

func serveHTTP(ctx context.Context, cfg config, db *store.Store, workDB *fulfillmentstore.Store, apiHandler http.Handler,
	worker *txmanager.Worker, fulfill *fulfillment.Worker, obs *telemetry.Instruments, logger *slog.Logger) error {
	var draining atomic.Bool
	admin := http.NewServeMux()
	admin.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), 600*time.Millisecond)
		defer cancel()
		if draining.Load() || db.Ready(probe) != nil || workDB.Ready(probe) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	admin.Handle("GET /metrics", obs.Metrics())
	admin.HandleFunc("GET /devnet/fulfillment", fulfill.Status)
	admit := make(chan struct{}, 64)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !draining.Load() {
			select {
			case admit <- struct{}{}:
				defer func() { <-admit }()
				apiHandler.ServeHTTP(w, r)
				return
			default:
			}
		}
		w.Header().Set("Retry-After", "1")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	})
	servers := []struct {
		*http.Server
		listenError string
	}{
		{newServer(cfg.httpAddr, obs.Request(api)), "could not listen on RHIZOME_HTTP_ADDR"},
		{newServer(cfg.adminAddr, admin), "could not listen on RHIZOME_ADMIN_ADDR"},
	}
	listeners := make([]net.Listener, 0, len(servers))
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	for _, server := range servers {
		ln, err := net.Listen("tcp", server.Addr)
		if err != nil {
			return diagnostic(server.listenError, err)
		}
		listeners = append(listeners, ln)
	}
	serverErr := make(chan error, len(servers))
	for i, server := range servers {
		go func() { serverErr <- server.Serve(listeners[i]) }()
	}
	claims, stopClaims := context.WithCancel(ctx)
	defer stopClaims()
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	defer cancelWorker()
	wgWorkers := make(chan struct{})
	go func() {
		txDone := make(chan struct{})
		go func() {
			defer close(txDone)
			worker.Run(claims, workerCtx)
		}()
		fulfill.Run(claims, workerCtx)
		<-txDone
		close(wgWorkers)
	}()
	logger.Info("rhizome serving disposable devnet", "api", listeners[0].Addr(), "admin", listeners[1].Addr())
	var err error
	select {
	case <-ctx.Done():
	case serveErr := <-serverErr:
		err = diagnostic("HTTP server stopped unexpectedly", serveErr)
	}
	draining.Store(true)
	stopClaims()
	drain, cancelDrain := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelDrain()
	for _, server := range servers {
		if server.Shutdown(drain) != nil {
			_ = server.Close()
		}
	}
	select {
	case <-wgWorkers:
	case <-drain.Done():
		cancelWorker()
		<-wgWorkers
	}
	return err
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
}
