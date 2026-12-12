package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"os/user"
	"strings"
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
// as whoever runs the server.
func defaultNetwork(login string) store.NetworkSettings {
	return store.NetworkSettings{Name: "libera", Addr: "irc.libera.chat:6697", TLS: true, Nick: loginNick(login, rand.IntN)}
}

// loginNick turns a login name into a nick IRC accepts: only nick
// characters, not starting with a digit or "-", at most 16 long (Libera's
// limit). Without a usable login (or as root, as in Docker) it's yrc and
// four random digits.
func loginNick(login string, intn func(int) int) string {
	if i := strings.LastIndexByte(login, '\\'); i >= 0 {
		login = login[i+1:] // Windows: DOMAIN\user
	}
	var b strings.Builder
	for _, r := range login {
		ok := r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_[]\\`^{}|", r))
		if ok && !(b.Len() == 0 && (r >= '0' && r <= '9' || r == '-')) {
			b.WriteRune(r)
		}
	}
	nick := b.String()
	if len(nick) > 16 {
		nick = nick[:16]
	}
	if nick == "" || nick == "root" {
		nick = fmt.Sprintf("yrc%04d", intn(10000))
	}
	return nick
}

func (s *serverStartCmd) Run(g *cli) error {
	cfg, warnings := s.config(g.Token, os.Getenv, func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	})
	login := os.Getenv("USER")
	if u, err := user.Current(); err == nil {
		login = u.Username
	}
	cfg.Default = defaultNetwork(login)
	for _, w := range warnings {
		log.Printf("warning: %s", w)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, cfg)
}
