package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"

	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/server"
	"github.com/ptudor/navlistener/internal/store"
)

func collectorNode(c config.Collector) string {
	node := c.NodeID
	if node == "" {
		// Keep private hostnames out of observability responses. Operators
		// should name each slot explicitly on multi-process hosts.
		host, _ := os.Hostname()
		sum := sha256.Sum256([]byte(host))
		node = fmt.Sprintf("host-%x", sum[:8])
	}
	return node
}

func processIdentity(c config.Collector) server.Process {
	var id [16]byte
	rand.Read(id[:])
	return server.Process{InstanceID: c.InstanceID, NodeID: collectorNode(c), ProcessID: hex.EncodeToString(id[:])}
}

// A standby holds no pool slots, device state files, data listeners or dial
// connections. Each promotion attempt is explicit, even after lock loss on
// another host. The operator must first fence that host and its supervisor.
func activate(ctx context.Context, cfg *config.Config, obs *server.Server, stop, control <-chan os.Signal, fatal <-chan error, log *slog.Logger) (*store.Owner, error) {
	if !cfg.Collector.Standby {
		if cfg.Store.DSN == "" {
			return nil, nil
		}
		return store.ClaimOwner(ctx, cfg.Store)
	}
	obs.SetPhase(server.Standby)
	log.Info("standby awaiting explicit promotion")
	for {
		select {
		case <-stop:
			return nil, context.Canceled
		case err := <-fatal:
			return nil, err
		case sig := <-control:
			if sig != syscall.SIGUSR2 {
				continue
			}
			owner, err := store.ClaimOwner(ctx, cfg.Store)
			if err != nil {
				log.Warn("standby promotion refused", "error", err)
				continue
			}
			obs.SetPhase(server.Starting)
			log.Info("standby acquired collector ownership")
			return owner, nil
		}
	}
}

func awaitShutdown(obs *server.Server, stop, control <-chan os.Signal, fatal <-chan error, log *slog.Logger) int {
	defer obs.SetPhase(server.Draining)
	for {
		select {
		case sig := <-stop:
			log.Info("shutdown signal", "signal", sig.String())
			return 0
		case err := <-fatal:
			log.Error("shutting down after required component failed", "error", err)
			return 1
		case sig := <-control:
			switch sig {
			case syscall.SIGUSR1:
				obs.SetPhase(server.Draining)
				log.Info("draining new traffic while established streams remain active")
			case syscall.SIGUSR2:
				obs.SetPhase(server.Accepting)
				log.Info("resumed traffic admission")
			}
		}
	}
}

// Before the producers start, an interrupted activation needs no data drain.
func interrupted(stop <-chan os.Signal, fatal <-chan error) error {
	select {
	case <-stop:
		return context.Canceled
	case err := <-fatal:
		return err
	default:
		return nil
	}
}

func activationExit(err error, log *slog.Logger) int {
	if errors.Is(err, context.Canceled) {
		log.Info("shutdown during activation")
		return 0
	}
	log.Error("collector activation failed", "error", err)
	return 1
}
