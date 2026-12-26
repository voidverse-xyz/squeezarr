package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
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

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/httpapi"
	"squeezarr/v2/internal/remote"
	"squeezarr/v2/internal/scheduler"
	"squeezarr/v2/internal/store"
)

func main() {
	if engine.IsLauncher() {
		os.Exit(engine.Launch())
	}
	syscall.Umask(0077)
	if len(os.Args) == 2 && os.Args[1] == "health" {
		if !healthy() {
			os.Exit(1)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if len(os.Args) > 1 {
		if err := maintenance(ctx, os.Args[1:]); err != nil {
			slog.Error("maintenance stopped", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx); err != nil {
		slog.Error("Squeezarr stopped", "error", err)
		os.Exit(1)
	}
}

func maintenance(ctx context.Context, args []string) error {
	if len(args) > 0 && (args[0] == "enroll" || args[0] == "mappings") {
		return enrollment(args)
	}
	if len(args) != 3 {
		return errors.New("usage: squeezarr backup|restore SOURCE NEW_DIRECTORY")
	}
	var manifest store.Manifest
	var err error
	switch args[0] {
	case "backup":
		manifest, err = store.Backup(ctx, args[1], args[2])
	case "restore":
		manifest, err = store.Restore(ctx, args[1], args[2])
	default:
		return errors.New("unknown maintenance command")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(manifest)
}

func healthy() bool {
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	client := http.Client{Timeout: 3 * time.Second}
	scheme := "http"
	if os.Getenv("SQUEEZARR_TLS_CERT") != "" && os.Getenv("SQUEEZARR_RUNNER_URL") == "" && os.Getenv("HOST_IP") == "" {
		// Loopback liveness only. Never use this transport with a credential.
		scheme = "https"
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Get(scheme + "://127.0.0.1:" + port + "/api/v2/health")
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func run(ctx context.Context) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	if err := configureRoots(&c); err != nil {
		return err
	}
	if c.HomeLAN && c.AllowInsecure {
		slog.Warn("home LAN worker connections are unencrypted, use a trusted private network")
	}
	tools := engine.Engine{FFmpeg: c.FFmpeg, FFprobe: c.FFprobe}
	if c.RunnerURL != "" {
		var ready atomic.Bool
		listener, err := net.Listen("tcp", "127.0.0.1"+c.Address)
		if err != nil {
			return err
		}
		health := http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v2/health" {
				http.NotFound(w, r)
				return
			}
			if !ready.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		})}
		go health.Serve(listener)
		defer health.Close()
		runner := remote.RunnerConfig{
			URL: c.RunnerURL, ID: c.WorkerID, Name: c.NodeName, Version: version, Token: c.RunnerToken, SpoolDir: c.SpoolDir,
			Roots: c.Roots, Slots: c.RemoteSlots, AllowInsecure: c.AllowInsecure, Engine: tools, OnReady: ready.Store, Relay: c.HomeLAN,
		}
		if c.HomeLAN && c.AllowInsecure {
			runner.Transport = lanTransport()
		}
		err = remote.Run(ctx, runner)
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil
		}
		return err
	}
	db, err := store.Open(ctx, c.Directory)
	if err != nil {
		return fmt.Errorf("open local store: %w", err)
	}
	defer db.Close()
	defaults, err := json.Marshal(store.Defaults())
	if err != nil {
		return err
	}
	if err = db.Start(ctx, c.Roots, defaults); err != nil {
		return fmt.Errorf("initialize monitor: %w", err)
	}
	if db.ReviewOnly() && c.Publication != config.Disabled {
		return errors.New("catalog review requires publication disabled")
	}
	v, err := db.Settings(ctx)
	if err != nil {
		return err
	}
	if err = v.Validate(); err != nil {
		return err
	}
	monitor := scheduler.New(db, c.Roots, tools, c.NodeName, version)
	spool := c.SpoolDir
	if c.HomeLAN {
		spool = c.ScratchDir
	}
	pool, err := remote.NewPool(remote.PoolConfig{
		Token: c.RunnerToken, Version: version, SpoolDir: spool, Roots: c.Roots, AllowInsecure: c.AllowInsecure, Relay: c.HomeLAN,
		OnRegister: func(w remote.Worker) (bool, error) { return db.RegisterWorker(ctx, w.ID, w.Name, w.Version) },
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	monitor.Configure(c, pool)
	serviceCtx, stop := context.WithCancel(ctx)
	defer stop()
	handlers := http.NewServeMux()
	if !db.ReviewOnly() {
		var workerHandler http.Handler = pool
		if c.HomeLAN {
			workerHandler = privatePeer(pool)
		}
		handlers.Handle(remote.Path, workerHandler)
	}
	handlers.Handle("/", httpapi.New(serviceCtx, c, monitor, version))
	server := &http.Server{
		BaseContext: func(net.Listener) context.Context { return serviceCtx },
		Addr:        c.Address, Handler: handlers,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768,
	}
	if c.Passwordless {
		slog.Warn("passwordless mode grants admin access to anyone who can reach the monitor")
	}
	slog.Info("starting Squeezarr monitor", "version", version, "address", c.Address)
	done := make(chan error, 2)
	go func() { done <- monitor.Run(serviceCtx) }()
	go func() {
		var err error
		if c.TLSCert != "" {
			err = server.ListenAndServeTLS(c.TLSCert, c.TLSKey)
		} else {
			err = server.ListenAndServe()
		}
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
	}()
	remaining := 2
	select {
	case <-ctx.Done():
	case err = <-done:
		remaining--
	}
	stop()
	pool.Close()
	drain, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if e := server.Shutdown(drain); e != nil {
		return e
	}
	for range remaining {
		select {
		case e := <-done:
			err = errors.Join(err, e)
		case <-drain.Done():
			return drain.Err()
		}
	}
	return err
}
