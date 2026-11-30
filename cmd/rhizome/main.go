package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/telemetry"
	"github.com/filecoin-project/rhizome/internal/txmanager"
	"github.com/jackc/pgx/v5/pgxpool"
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
		return errors.New("invalid RHIZOME_DATABASE_URL")
	}
	poolCfg.MaxConns = 12
	poolCfg.ConnConfig.ConnectTimeout = 4 * time.Second
	poolCfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	poolCfg.ConnConfig.RuntimeParams["lock_timeout"] = "2000"
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return errors.New("could not initialize PostgreSQL pool")
	}
	defer pool.Close()
	db := store.New(pool)
	if !serve {
		if err := db.Migrate(ctx); err != nil {
			return errors.New("PostgreSQL migration failed")
		}
		return nil
	}
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := db.Ready(startup); err != nil {
		return errors.New("PostgreSQL unavailable or migrations not applied")
	}
	signer, err := evm.DialSigner(startup, cfg.signerURL)
	if err != nil {
		return errors.New("could not initialize signer connection")
	}
	defer signer.Close()
	if err := signer.CheckScope(startup, cfg.chain); err != nil {
		return errors.New("signer unavailable or its transaction scope does not match configuration")
	}
	chain, err := evm.Dial(startup, cfg.rpcURL, cfg.chain, signer)
	if err != nil {
		return errors.New("could not verify configured devnet chain")
	}
	defer chain.Close()
	obs, flush, err := telemetry.New(startup, logger, cfg.exportTrace)
	if err != nil {
		return errors.New("could not initialize telemetry")
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := flush(flushCtx); err != nil {
			logger.Warn("trace flush failed")
		}
	}()
	api, err := clientservice.New(clientservice.Config{
		Chain: cfg.chain, Client: cfg.client, Token: cfg.token,
		ProviderServiceURL: cfg.curioPDP, ProviderRetrievalURL: cfg.curioRead,
	}, db, chain, obs)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, cfg, db, api, txmanager.New(db, chain, cfg.chain, obs, logger), obs, logger)
}

func serveHTTP(ctx context.Context, cfg config, db *store.Store, apiHandler http.Handler, worker *txmanager.Worker, obs *telemetry.Instruments, logger *slog.Logger) error {
	var draining atomic.Bool
	admin := http.NewServeMux()
	admin.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	admin.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), 600*time.Millisecond)
		defer cancel()
		if draining.Load() || db.Ready(probe) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	admin.Handle("GET /metrics", obs.Metrics())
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
	servers := []*http.Server{newServer(cfg.httpAddr, obs.Request(api)), newServer(cfg.adminAddr, admin)}
	listeners := make([]net.Listener, 0, len(servers))
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()
	for _, server := range servers {
		ln, err := net.Listen("tcp", server.Addr)
		if err != nil {
			return fmt.Errorf("could not listen on %s", server.Addr)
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
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.Run(claims, workerCtx)
	}()
	logger.Info("rhizome serving disposable devnet", "api", cfg.httpAddr, "admin", cfg.adminAddr)
	var err error
	select {
	case <-ctx.Done():
	case <-serverErr:
		err = errors.New("HTTP server stopped unexpectedly")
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
	case <-workerDone:
	case <-drain.Done():
		cancelWorker()
		<-workerDone
	}
	return err
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
}
