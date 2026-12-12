package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"syscall"

	"github.com/rcy/yrc/internal/server"
	"github.com/rcy/yrc/internal/store"
)

// serverCmd runs the yrc server, which the other commands talk to.
type serverCmd struct {
	Start serverStartCmd `cmd:"" help:"Run the server in the foreground, until interrupted."`
}

type serverStartCmd struct {
	Listen string `env:"YRC_LISTEN" placeholder:"ADDR" help:"Address to listen on. Default: 127.0.0.1:8080, or :$PORT when PORT is set."`
	DB     string `env:"YRC_DB" default:"yrc.db" placeholder:"PATH" help:"SQLite database, created if missing. Default: yrc.db."`
}

const defaultListen = "127.0.0.1:8080"

// config works out the server's settings, with warnings about settings
// that are no longer read.
func (s *serverStartCmd) config(token string, getenv func(string) string, exists func(string) bool) (server.Config, []string) {
	cfg := server.Config{Listen: s.Listen, DB: s.DB, Token: token}
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
		if p := getenv("PORT"); p != "" {
			cfg.Listen = ":" + p
		}
	}
	if cfg.DB == "" {
		cfg.DB = "yrc.db"
	}
	var warnings []string
	if getenv("YRC_NETWORKS") != "" {
		warnings = append(warnings, `YRC_NETWORKS is no longer read; networks are kept in the database (add them with "yrc net add")`)
	}
	if exists("yrc.json") {
		warnings = append(warnings, "yrc.json is no longer read; the server is configured by environment variables and flags (yrc server start --help)")
	}
	return cfg, warnings
}

// defaultNetwork is what a server with no networks starts with: Libera,
// as a guest nick like yrc4821, so it can't clash with a nick the user
// (or someone else) already has. Rename with: yrc net set libera --nick.
func defaultNetwork(intn func(int) int) store.NetworkSettings {
	return store.NetworkSettings{Name: "libera", Addr: "irc.libera.chat:6697", TLS: true,
		Nick: fmt.Sprintf("yrc%04d", intn(10000))}
}

func (s *serverStartCmd) Run(g *cli) error {
	cfg, warnings := s.config(g.Token, os.Getenv, func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	})
	cfg.Default = defaultNetwork(rand.IntN)
	cfg.DefaultChannels = []string{"#yrc"} // somewhere to land and ask about yrc
	for _, w := range warnings {
		log.Printf("warning: %s", w)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, cfg)
}
