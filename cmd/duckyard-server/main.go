package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"duckyard/internal/server"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		os.Exit(validate(os.Args[2:], os.Stdout, os.Stderr))
	}
	if err := run(); err != nil {
		slog.Error("duckyard-server", "error", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", env("DUCKYARD_LISTEN", "127.0.0.1:8443"), "HTTPS bind address")
	state := flag.String("state-dir", env("DUCKYARD_STATE_DIR", "var/server"), "private persistent controller state")
	catalog := flag.String("catalog-dir", env("DUCKYARD_CATALOG_DIR", "catalog"), "local App Package directory")
	gitConfig := flag.String("marketplace-git-config", env("DUCKYARD_MARKETPLACE_GIT_CONFIG", ""), "optional Git configuration for Marketplace reads")
	web := flag.String("web-dir", env("DUCKYARD_WEB_DIR", ""), "built Duckyard Web directory")
	names := flag.String("tls-names", env("DUCKYARD_TLS_NAMES", ""), "additional comma-separated DNS names and IP SANs for the built-in HTTPS certificate")
	cert := flag.String("tls-cert", env("DUCKYARD_TLS_CERT", ""), "optional HTTPS certificate chain")
	key := flag.String("tls-key", env("DUCKYARD_TLS_KEY", ""), "optional HTTPS certificate key")
	passwordFile := flag.String("admin-password-file", env("DUCKYARD_ADMIN_PASSWORD_FILE", ""), "file containing the administrator password")
	offline := flag.String("offline-after", env("DUCKYARD_OFFLINE_AFTER", "50s"), "age of heartbeat when a Host is marked offline")
	flag.Parse()

	threshold, err := time.ParseDuration(*offline)
	if err != nil {
		return fmt.Errorf("offline-after: %w", err)
	}
	password := os.Getenv("DUCKYARD_ADMIN_PASSWORD")
	if *passwordFile != "" {
		raw, err := os.ReadFile(*passwordFile)
		if err != nil {
			return fmt.Errorf("admin password file: %w", err)
		}
		password = strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	}
	var tlsNames []string
	if *names != "" {
		tlsNames = strings.Split(*names, ",")
	}
	app, err := server.Open(server.Config{
		StateDir: *state, CatalogDir: *catalog, WebDir: *web, Password: password,
		TLSNames: tlsNames, TLSCert: *cert, TLSKey: *key, OfflineAfter: threshold, MarketplaceGitConfig: *gitConfig,
	})
	if err != nil {
		return err
	}
	defer app.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	httpServer := &http.Server{
		Addr: *listen, Handler: app, TLSConfig: app.TLSConfig(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, IdleTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() {
		listener, err := net.Listen("tcp", *listen)
		if err != nil {
			done <- err
			return
		}
		slog.Info("Duckyard listening", "address", listener.Addr(), "ca", filepath.Join(*state, "ca.crt"))
		done <- httpServer.ServeTLS(listener, "", "")
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
