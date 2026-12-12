// Command yrcd is a headless IRC client: it holds IRC connections, logs
// everything to SQLite, and serves frontends over a WebSocket API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"yrc/internal/api"
	"yrc/internal/core"
	"yrc/internal/hub"
	"yrc/internal/irc"
	"yrc/internal/store"
	"yrc/web"
)

type config struct {
	Listen string
	DB     string
	Token  string
}

const usage = `yrcd is a headless IRC client: it holds IRC connections, logs everything
to SQLite, and serves the yrc command and the web UI over a WebSocket API.

It is configured by environment variables:

  YRC_TOKEN    token clients must present (required)
  YRC_LISTEN   address to listen on (default 127.0.0.1:8080)
  PORT         listen on :PORT, if YRC_LISTEN isn't set
  YRC_DB       SQLite database path (default yrc.db)

Networks are kept in the database: add them with "yrc net add".
`

func main() {
	flag.Usage = func() { fmt.Fprint(flag.CommandLine.Output(), usage) }
	flag.Parse()
	if flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}

	cfg, warnings, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	for _, w := range warnings {
		log.Printf("warning: %s", w)
	}
	if _, err := os.Stat("yrc.json"); err == nil {
		log.Printf("warning: yrc.json is no longer read; yrcd is configured by environment variables (yrcd -h)")
	}

	st, err := store.Open(cfg.DB)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer st.Close()

	cr, err := core.New(st, hub.New())
	if err != nil {
		log.Fatalf("core: %v", err)
	}

	cr.SetConnector(func(s store.NetworkSettings) core.Connection {
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, TLS: s.TLS, Nick: s.Nick, User: s.User,
			RealName: s.RealName, Password: s.Password, SASLUser: s.SASLUser, SASLPass: s.SASLPass})
	})
	if err := startNetworks(st, cr); err != nil {
		log.Fatalf("networks: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/ws", &api.Server{Core: cr, Token: cfg.Token})
	mux.Handle("/", http.FileServerFS(web.FS))
	srv := &http.Server{Addr: cfg.Listen, Handler: mux}

	go func() {
		log.Printf("listening on %s", cfg.Listen)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Printf("shutting down")

	cr.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}

// startNetworks starts every network that hasn't been removed. Ones that
// were disconnected are registered but stay disconnected.
func startNetworks(st *store.Store, cr *core.Core) error {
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

// loadConfig reads yrcd's settings from the environment (see usage). It
// also returns warnings about settings that are no longer read.
func loadConfig(getenv func(string) string) (*config, []string, error) {
	cfg := &config{Listen: "127.0.0.1:8080", DB: "yrc.db"}
	if p := getenv("PORT"); p != "" {
		cfg.Listen = ":" + p
	}
	if v := getenv("YRC_LISTEN"); v != "" {
		cfg.Listen = v
	}
	if v := getenv("YRC_DB"); v != "" {
		cfg.DB = v
	}
	cfg.Token = getenv("YRC_TOKEN")
	if cfg.Token == "" {
		return nil, nil, errors.New("YRC_TOKEN is required")
	}
	var warnings []string
	if getenv("YRC_NETWORKS") != "" {
		warnings = append(warnings, `YRC_NETWORKS is no longer read; networks are kept in the database (add them with "yrc net add")`)
	}
	return cfg, warnings, nil
}
