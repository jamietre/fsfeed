// Command fsfeed watches directory trees and serves what changed since a
// cursor, so consumers elsewhere can poll for changes instead of rescanning.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jamietre/fsfeed/internal/api"
	"github.com/jamietre/fsfeed/internal/config"
	"github.com/jamietre/fsfeed/internal/cursor"
	"github.com/jamietre/fsfeed/internal/ignore"
	"github.com/jamietre/fsfeed/internal/table"
	"github.com/jamietre/fsfeed/internal/watch"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, nil); err != nil {
		fmt.Fprintln(os.Stderr, "fsfeed:", err)
		os.Exit(1)
	}
}

// run is main without the process-level bits. ready, if set, is called with
// the listening address once the server accepts connections.
func run(ctx context.Context, args []string, out io.Writer, ready func(addr string)) error {
	fl := flag.NewFlagSet("fsfeed", flag.ContinueOnError)
	cfgPath := fl.String("config", "/etc/fsfeed/config.yaml", "config file")
	levelName := fl.String("log-level", "info", "debug, info, warn or error")
	showVersion := fl.Bool("version", false, "print the version and exit")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Fprintln(out, version)
		return nil
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*levelName)); err != nil {
		return fmt.Errorf("--log-level: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	tokens, err := config.LoadTokens(cfg.TokensFile)
	if err != nil {
		return fmt.Errorf("tokens: %w", err)
	}

	var seq atomic.Uint64
	specs := make([]watch.Spec, 0, len(cfg.Roots))
	for _, r := range cfg.Roots {
		specs = append(specs, watch.Spec{
			Name:   r.Name,
			Path:   r.Path,
			Ignore: ignore.New(r.IgnoreDirs, r.IgnoreFiles),
			Table:  table.New(&seq, cfg.MaxEntries),
		})
	}
	w, err := watch.New(log, &seq, specs)
	if err != nil {
		return err
	}
	defer w.Close()

	runID := cursor.NewRunID()
	log.Info("starting", "version", version, "run_id", runID, "roots", len(specs))
	w.Start(ctx)

	srv := &api.Server{Log: log, Src: w, Seq: &seq, RunID: runID, Version: version, Started: time.Now()}
	srv.SetTokens(tokens)

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				t, err := config.LoadTokens(cfg.TokensFile)
				if err != nil {
					log.Error("reloading tokens failed; keeping the old ones", "err", err)
					continue
				}
				srv.SetTokens(t)
				log.Info("tokens reloaded", "count", len(t))
			}
		}
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Info("listening", "addr", ln.Addr().String())
	if ready != nil {
		ready(ln.Addr().String())
	}
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
