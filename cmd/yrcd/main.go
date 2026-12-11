// Command yrcd is a headless IRC client: it holds IRC connections, logs
// everything to SQLite, and serves frontends over a WebSocket API.
package main

import (
	"context"
	"encoding/json"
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
	Listen   string       `json:"listen"`
	DB       string       `json:"db"`
	Token    string       `json:"token"`
	Networks []irc.Config `json:"networks"`
}

func main() {
	cfgPath := flag.String("config", "", "path to config file (default: yrc.json if it exists)")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath, os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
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
			RealName: s.RealName, Password: s.Password, SASLUser: s.SASLUser, SASLPass: s.SASLPass, Channels: s.Channels})
	})
	if err := startNetworks(st, cr, cfg.Networks); err != nil {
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

// loadConfig reads the config file, then applies environment overrides:
//
//	YRC_LISTEN     listen address (or PORT, as ":$PORT")
//	YRC_DB         SQLite database path
//	YRC_TOKEN      client token
//	YRC_NETWORKS   networks, as the JSON array the file's "networks" takes
//
// With no path, yrc.json is read if it exists, so a container can be
// configured entirely through the environment.
// startNetworks starts every remembered network. Networks in the config
// (or YRC_NETWORKS) are saved first and owned by it: their settings are
// refreshed on every start and clients can't edit or remove them. A
// "disconnect" still sticks across restarts. Networks added by clients are
// loaded from the database; ones dropped from the config aren't started.
func startNetworks(st *store.Store, cr *core.Core, configured []irc.Config) error {
	channels := map[string][]string{}
	for _, nc := range configured {
		channels[nc.Name] = nc.Channels
		s := store.NetworkSettings{Name: nc.Name, Addr: nc.Addr, TLS: nc.TLS, Nick: nc.Nick, User: nc.User,
			RealName: nc.RealName, Password: nc.Password, SASLUser: nc.SASLUser, SASLPass: nc.SASLPass,
			Enabled: true, Source: "config"}
		if _, _, err := st.PutNetwork(s, true); err != nil {
			return fmt.Errorf("%s: %w", nc.Name, err)
		}
	}
	all, err := st.Networks()
	if err != nil {
		return err
	}
	for _, s := range all {
		_, inConfig := channels[s.Name]
		if s.Removed || (s.Source == "config" && !inConfig) {
			continue
		}
		s.Channels = channels[s.Name]
		if err := cr.StartNetwork(s, s.Source == "config"); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	return nil
}

func loadConfig(path string, getenv func(string) string) (*config, error) {
	cfg := &config{Listen: "127.0.0.1:8080", DB: "yrc.db"}
	explicit := path != ""
	if !explicit {
		path = "yrc.json"
	}
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	case explicit || !errors.Is(err, os.ErrNotExist):
		return nil, err
	}

	if p := getenv("PORT"); p != "" {
		cfg.Listen = ":" + p
	}
	if v := getenv("YRC_LISTEN"); v != "" {
		cfg.Listen = v
	}
	if v := getenv("YRC_DB"); v != "" {
		cfg.DB = v
	}
	if v := getenv("YRC_TOKEN"); v != "" {
		cfg.Token = v
	}
	if v := getenv("YRC_NETWORKS"); v != "" {
		cfg.Networks = nil
		if err := json.Unmarshal([]byte(v), &cfg.Networks); err != nil {
			return nil, fmt.Errorf("YRC_NETWORKS: %w", err)
		}
	}

	if cfg.Token == "" {
		return nil, errors.New("token is required (config file or YRC_TOKEN)")
	}
	for _, n := range cfg.Networks {
		if n.Name == "" || n.Addr == "" || n.Nick == "" {
			return nil, errors.New("each network needs name, addr and nick")
		}
	}
	return cfg, nil
}
