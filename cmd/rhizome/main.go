package main

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/platform/postgres"
	"github.com/filecoin-project/rhizome/internal/platform/postgres/pgcodec"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/proving"

	"github.com/filecoin-project/rhizome/internal/platform/signer"

	"github.com/filecoin-project/rhizome/internal/storage"

	"github.com/filecoin-project/rhizome/internal/platform/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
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
	command := "serve"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	serve, migrate := command == "serve", command == "migrate"
	operator := command == "register-backend-dataset" || command == "set-backend-dataset-eligible" || command == "mark-backend-dataset-lost"
	if !serve && !migrate && !operator || (serve || migrate) && len(args) != 0 {
		return errors.New("usage: rhizome [serve|migrate|register-backend-dataset|set-backend-dataset-eligible|mark-backend-dataset-lost]")
	}
	cfg, err := loadConfigMode(serve, operator)
	if err != nil {
		return err
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.databaseURL)
	if err != nil {
		return diagnostic("invalid database.url_file", err)
	}
	poolCfg.MaxConns = 12
	poolCfg.ConnConfig.ConnectTimeout = 4 * time.Second
	poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = "2000"
	poolCfg.AfterConnect = pgcodec.AfterConnect
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return diagnostic("could not initialize PostgreSQL pool", err)
	}
	defer pool.Close()
	backendBinding := cfg.backend.binding()
	backendDeployment := cfg.backend.deployment()
	storageDB := storage.New(pool)
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !operator {
		if err := checkNetwork(startup, cfg.backend.RPCURL, cfg.backend.ChainID); err != nil {
			return diagnostic("could not verify backend network identity", err)
		}
		for _, client := range cfg.clients {
			if err := checkNetwork(startup, client.rpcURL, client.chain.ChainID); err != nil {
				return diagnostic("could not verify client network identity", err)
			}
		}
	}
	if migrate {
		if err := postgres.Install(startup, pool, func(ctx context.Context, tx pgx.Tx) error {
			for _, client := range cfg.clients {
				if err := chainevidence.InstallDeployment(ctx, tx, client.deployment()); err != nil {
					return err
				}
			}
			if err := chainevidence.InstallDeployment(ctx, tx, backendDeployment); err != nil {
				return err
			}
			return storageDB.InstallBinding(ctx, tx, backendBinding)
		}); err != nil {
			return diagnostic("PostgreSQL migration failed", err)
		}
	}
	if err := postgres.Ready(startup, pool); err != nil {
		return diagnostic("database not ready (check PostgreSQL and run rhizome migrate)", err)
	}
	if err := storageDB.VerifyBinding(startup, backendBinding); err != nil {
		return diagnostic("backend binding does not match the database", err)
	}
	if err := chainevidence.VerifyDeployment(startup, pool, backendDeployment); err != nil {
		return diagnostic("deployment does not match the database", err)
	}
	if operator {
		return runDatasetOperator(startup, pool, storageDB, cfg, command, args)
	}
	for _, client := range cfg.clients {
		if err := chainevidence.VerifyDeployment(startup, pool, client.deployment()); err != nil {
			return diagnostic("deployment does not match the database", err)
		}
	}
	if !serve {
		return nil
	}
	signer, err := connectSigner(startup, cfg)
	if err != nil {
		return err
	}
	defer signer.Close()
	var routes []clientservice.RouteDeployment
	var workers []*txmanager.Worker
	var proofWorkers []*proving.Worker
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
	transactions := txmanager.NewStore(pool, txmanager.Wakes{Dataset: proving.WakeDataset})
	admissions := clientservice.NewStore(pool, transactions, storageDB).
		WithProofWorkRegister(proving.RegisterDataset).WithProofWorkWake(proving.WakeDataset)
	workDB := proving.NewStore(pool)
	required, err := admissions.RequiredDeployments(startup)
	if err != nil {
		return diagnostic("could not load retained client deployments", err)
	}
	txRequired, err := transactions.RequiredScopes(startup)
	if err != nil {
		return diagnostic("could not load retained transaction scopes", err)
	}
	if err := requireTransactionScopes(cfg.clients, txRequired); err != nil {
		return err
	}
	if err := requireDeployments(cfg.clients, required); err != nil {
		return err
	}
	protectionCfg, clientCfg, closeProviders, err := configureProviders(startup, cfg, signer)
	defer closeProviders()
	if err != nil {
		return err
	}
	protectionCfg.Logger = logger
	protection, err := storage.NewWorker(storageDB, protectionCfg)
	if err != nil {
		return err
	}
	var eligibleProviders, eligibleScopes []string
	for _, p := range protectionCfg.Providers {
		if protectionCfg.Assessment.EligibleReplica(provider.ID(p.ID)) {
			eligibleProviders, eligibleScopes = append(eligibleProviders, p.ID), append(eligibleScopes, p.Scope)
		}
	}
	clientCfg.EligibleDestinations = func(ctx context.Context, profile string) (int, error) {
		return storageDB.EligibleDestinations(ctx, profile, eligibleProviders, eligibleScopes)
	}
	for _, client := range cfg.clients {
		clientSigner := signer.Bind(signerScope(client))
		chain, err := evm.Dial(startup, client.rpcURL, client.chain, clientSigner)
		if err != nil {
			return diagnostic("could not verify client chain", err)
		}
		defer chain.Close()
		proofRPC, err := rpc.DialContext(startup, client.rpcURL)
		if err != nil {
			return diagnostic("could not initialize proving chain access", err)
		}
		defer proofRPC.Close()
		prover, err := proving.NewAdapter(proving.Config{Verifier: client.chain.Verifier, FWSS: client.chain.FWSS, Sender: client.chain.Sender}, proofRPC)
		if err != nil {
			return err
		}
		routeConfig := clientCfg
		routeConfig.Chain, routeConfig.Client = client.chain, client.client
		routes = append(routes, clientservice.RouteDeployment{Config: routeConfig, Chain: chain})
		proofWorker := proving.NewWorker(workDB, admissions, protection.WitnessSources, transactions, prover, client.chain, obs, logger)
		proofWorkers = append(proofWorkers, proofWorker)
		workers = append(workers, txmanager.New(transactions, chain, client.chain, obs, logger, proofWorker))
	}
	api, err := clientservice.NewDeployments(routes, admissions, obs)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, cfg, pool, api, workers, proofWorkers, admissions, protection, obs, logger)
}

func connectSigner(ctx context.Context, cfg config) (*signer.Client, error) {
	client, err := signer.Dial(ctx, cfg.signerURL)
	if err != nil {
		return nil, diagnostic("could not initialize signer connection", err)
	}
	for _, deployment := range cfg.clients {
		if err := client.CheckScope(ctx, signerScope(deployment)); err != nil {
			client.Close()
			return nil, diagnostic("signer scope check failed (check signer availability and configuration)", err)
		}
	}
	return client, nil
}

func signerScope(cfg clientConfig) signer.Scope {
	return signer.Scope{
		ChainID: big.NewInt(cfg.chain.ChainID), Sender: cfg.chain.Sender, Verifier: cfg.chain.Verifier, FWSS: cfg.chain.FWSS,
	}
}

func serveHTTP(ctx context.Context, cfg config, pool *pgxpool.Pool, apiHandler http.Handler,
	worker []*txmanager.Worker, proofWorker []*proving.Worker, admissions *clientservice.Store,
	protection *storage.Worker, obs *telemetry.Instruments, logger *slog.Logger) error {
	var draining atomic.Bool
	admin := http.NewServeMux()
	admin.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), 600*time.Millisecond)
		defer cancel()
		if draining.Load() || postgres.Ready(probe, pool) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	admin.Handle("GET /metrics", obs.Metrics())
	admin.HandleFunc("GET /devnet/fulfillment", proofWorker[0].Status)
	admin.HandleFunc("GET /storage/protection/{pieceCID}", protectionStatus(protection))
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
		{newServer(cfg.httpAddr, obs.Request(api)), "could not listen on http_addr"},
		{newServer(cfg.adminAddr, admin), "could not listen on admin_addr"},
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
	var workers sync.WaitGroup
	for _, w := range worker {
		workers.Go(func() { w.Run(claims, workerCtx) })
	}
	for _, w := range proofWorker {
		workers.Go(func() { w.Run(claims, workerCtx) })
	}
	report := func(error) { logger.Warn("reconciliation worker interrupted") }
	workers.Go(func() { runClaims(claims, workerCtx, admissions.RunOutcomes, report) })
	workers.Go(func() {
		runClaims(claims, workerCtx, func(ctx context.Context) error { return protection.Run(ctx, workerCtx) }, report)
	})
	wgWorkers := make(chan struct{})
	go func() {
		workers.Wait()
		close(wgWorkers)
	}()
	logger.Info("rhizome serving", "api", listeners[0].Addr(), "admin", listeners[1].Addr())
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
