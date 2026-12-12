package main

import (
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

func TestServerStartConfig(t *testing.T) {
	env := func(kv map[string]string) func(string) string {
		return func(k string) string { return kv[k] }
	}
	none := func(string) bool { return false }
	parse := func(environ map[string]string, args ...string) (*cli, string) {
		t.Helper()
		for k, v := range environ {
			t.Setenv(k, v)
		}
		var c cli
		ctx, err := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL}).Parse(append([]string{"server", "start"}, args...))
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return &c, ctx.Command()
	}

	// The token is the one every yrc command uses.
	t.Setenv("YRC_TOKEN", "")
	var c cli
	if _, err := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL}).Parse([]string{"server", "start"}); err == nil ||
		!strings.Contains(err.Error(), "YRC_TOKEN") {
		t.Fatalf("no token: err = %v", err)
	}

	// Defaults.
	g, cmd := parse(map[string]string{"YRC_TOKEN": "secret", "YRC_LISTEN": "", "YRC_DB": ""})
	if cmd != "server start" {
		t.Fatalf("command = %q", cmd)
	}
	cfg, warnings := g.Server.Start.config(g.Token, env(nil), none)
	if cfg.Listen != "127.0.0.1:8080" || cfg.DB != "yrc.db" || cfg.Token != "secret" || len(warnings) != 0 {
		t.Fatalf("defaults = %+v, %v", cfg, warnings)
	}

	// The container case: PORT and YRC_DB.
	g, _ = parse(map[string]string{"YRC_TOKEN": "secret", "YRC_DB": "/data/yrc.db"})
	cfg, _ = g.Server.Start.config(g.Token, env(map[string]string{"PORT": "8080"}), none)
	if cfg.Listen != ":8080" || cfg.DB != "/data/yrc.db" {
		t.Fatalf("container config = %+v", cfg)
	}

	// YRC_LISTEN beats PORT, and flags beat the environment.
	g, _ = parse(map[string]string{"YRC_TOKEN": "t", "YRC_LISTEN": "0.0.0.0:2"})
	if cfg, _ = g.Server.Start.config(g.Token, env(map[string]string{"PORT": "9"}), none); cfg.Listen != "0.0.0.0:2" {
		t.Fatalf("YRC_LISTEN = %+v", cfg)
	}
	g, _ = parse(map[string]string{"YRC_TOKEN": "t", "YRC_LISTEN": "0.0.0.0:2"}, "--listen", "127.0.0.1:3", "--db", "x.db")
	if cfg, _ = g.Server.Start.config(g.Token, env(nil), none); cfg.Listen != "127.0.0.1:3" || cfg.DB != "x.db" {
		t.Fatalf("flags = %+v", cfg)
	}

	// Settings from before the config file was removed only warn.
	g, _ = parse(map[string]string{"YRC_TOKEN": "t"})
	_, warnings = g.Server.Start.config(g.Token, env(map[string]string{"YRC_NETWORKS": "[]"}), func(p string) bool { return p == "yrc.json" })
	if len(warnings) != 2 || !strings.Contains(warnings[0], "YRC_NETWORKS") || !strings.Contains(warnings[1], "yrc.json") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestLoginNick(t *testing.T) {
	four := func(int) int { return 42 }
	for login, want := range map[string]string{
		"rcy":                     "rcy",
		"Jane.Doe":                "JaneDoe",
		"1password-user":          "password-user",
		"-dash":                   "dash",
		"CORP\\jdoe":              "jdoe",
		"émile":                   "mile",
		"averyveryverylongname42": "averyveryverylon",
		"root":                    "yrc0042",
		"":                        "yrc0042",
		"..":                      "yrc0042",
	} {
		if got := loginNick(login, four); got != want {
			t.Errorf("loginNick(%q) = %q, want %q", login, got, want)
		}
	}
	if d := defaultNetwork("rcy"); d.Name != "libera" || d.Addr != "irc.libera.chat:6697" || !d.TLS || d.Nick != "rcy" {
		t.Errorf("defaultNetwork = %+v", d)
	}
}
