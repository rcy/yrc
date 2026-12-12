// Package server is the yrc server (yrc server start): it holds IRC
// connections, logs everything to SQLite, and serves the yrc command and
// the web UI over a WebSocket API.
package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/rcy/yrc/internal/api"
	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/irc"
	"github.com/rcy/yrc/internal/store"
	"github.com/rcy/yrc/web"
)

// Config is what the server needs to run.
type Config struct {
	Listen string // address for the web UI and the WebSocket API
	DB     string // SQLite database path
	Token  string // clients must present it
}

// Run listens on cfg.Listen and serves until ctx is done.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Token == "" {
		return errors.New("a token is required")
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	return Serve(ctx, ln, cfg)
}

// Serve is Run on a listener that's already open. It closes ln.
func Serve(ctx context.Context, ln net.Listener, cfg Config) error {
	defer ln.Close()
	st, err := store.Open(cfg.DB)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer st.Close()

	cr, err := core.New(st, hub.New())
	if err != nil {
		return err
	}
	cr.SetConnector(func(s store.NetworkSettings) core.Connection {
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, TLS: s.TLS, Nick: s.Nick, User: s.User,
			RealName: s.RealName, Password: s.Password, SASLUser: s.SASLUser, SASLPass: s.SASLPass})
	})
	if err := StartNetworks(st, cr); err != nil {
		cr.Shutdown()
		return fmt.Errorf("networks: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/ws", &api.Server{Core: cr, Token: cfg.Token})
	mux.Handle("/", http.FileServerFS(web.FS))
	srv := &http.Server{Handler: mux}

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	log.Printf("listening on %s", ln.Addr())

	select {
	case <-ctx.Done():
		log.Printf("shutting down")
	case err = <-served:
	}
	cr.Shutdown() // QUIT every network
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// StartNetworks starts every network that hasn't been removed. Ones that
// were disconnected are registered but stay disconnected.
func StartNetworks(st *store.Store, cr *core.Core) error {
	all, err := st.Networks()
	if err != nil {
		return err
	}
	for _, s := range all {
		if s.Removed {
			continue
		}
		if err := cr.StartNetwork(s); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	return nil
}
