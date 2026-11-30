// navcontrol is NavListen's operator-only enrollment API. Factory CA performs
// certificate signing separately; this process stores no CA private key.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"github.com/ptudor/navlistener/internal/renewal"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/control"
	"github.com/ptudor/navlistener/internal/identity"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	path := flag.String("authorities", "", "authority file shared with the collector (its authority_file)")
	listen := flag.String("listen", "127.0.0.1:5581", "loopback operator API address")
	dsnFile := flag.String("dsn-file", "", "private file containing the control-plane PostgreSQL DSN")
	operator := flag.String("operator", "", "audit identity of the authorized operator")
	hash := flag.String("operator-token-sha256", "", "SHA-256 of the operator's bearer token")
	check := flag.Bool("check", false, "validate the flags, authority file and DSN file, then exit without connecting")
	socket := flag.String("renewal-socket", "", "Unix socket shared with the collector for GPS renewal")
	flag.Parse()
	if *socket != "" {
		if !filepath.IsAbs(*socket) {
			return fmt.Errorf("renewal socket requires an absolute path")
		}
		dir, err := os.Stat(filepath.Dir(*socket))
		if err != nil {
			return err
		}
		if !dir.IsDir() || dir.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("renewal socket directory must be writable only by its owner")
		}
	}
	if !identity.ValidScopeID(*operator) {
		return fmt.Errorf("operator id is required")
	}
	b, err := hex.DecodeString(*hash)
	if err != nil || len(b) != 32 {
		return fmt.Errorf("operator token SHA-256 is required")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("operator API must bind a loopback IP; use an authenticated TLS reverse proxy for remote access")
	}
	authorities, err := config.LoadAuthorities(*path)
	if err != nil {
		return err
	}
	info, err := os.Stat(*dsnFile)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("DSN file must be private (0600)")
	}
	dsn, err := os.ReadFile(*dsnFile)
	if err != nil {
		return err
	}
	if _, err := pgxpool.ParseConfig(strings.TrimSpace(string(dsn))); err != nil {
		return fmt.Errorf("DSN file: %w", err)
	}
	if *check {
		fmt.Printf("navcontrol configuration valid: %d operational and %d manufacturer authorities\n",
			len(authorities.OperationalAuthorities), len(authorities.ManufacturerAuthorities))
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return err
	}
	defer db.Close()
	// Failures the API answers only in summary (a key file or registry it could
	// not read) log their detail here, on the operator host, never in a response.
	svc := &control.Service{DB: db, Authorities: authorities.Set, Manufacturers: authorities.ManufacturerAuthorities,
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	if err := svc.Initialize(ctx, authorities); err != nil {
		return err
	}
	srv := &http.Server{Addr: *listen, Handler: svc.Handler(*operator, *hash), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	if *socket != "" {
		// The directory owner controls the socket. Use a shared service group
		// with traversal permission for the collector.
		listener, err := net.Listen("unix", *socket)
		if err != nil {
			return err
		}
		defer listener.Close()
		if err = os.Chmod(*socket, 0660); err != nil {
			return err
		}
		device := &http.Server{Handler: renewal.Handler(svc.DeviceRenewal), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 4096}
		defer device.Close()
		go func() {
			if err := device.Serve(listener); err != nil && err != http.ErrServerClosed && !errors.Is(err, net.ErrClosed) {
				log.Printf("device renewal relay: %v", err)
				stop()
			}
		}()
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
