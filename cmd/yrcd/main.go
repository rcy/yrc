// Command yrcd is a headless IRC client: it holds IRC connections, logs
// everything to SQLite, and serves frontends over a WebSocket API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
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
	cfgPath := flag.String("config", "yrc.json", "path to config file")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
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

	var nets []*irc.Network
	for _, nc := range cfg.Networks {
		n := irc.New(nc)
		h, err := cr.AddNetwork(nc.Name, nc.Nick, n)
		if err != nil {
			log.Fatalf("network %s: %v", nc.Name, err)
		}
		n.Attach(h)
		nets = append(nets, n)
		go n.Run()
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

	for _, n := range nets {
		n.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}

func loadConfig(path string) (*config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &config{Listen: "127.0.0.1:8080", DB: "yrc.db"}
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("token is required")
	}
	for _, n := range cfg.Networks {
		if n.Name == "" || n.Addr == "" || n.Nick == "" {
			return nil, errors.New("each network needs name, addr and nick")
		}
	}
	return cfg, nil
}
