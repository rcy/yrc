package main

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/rcy/yrc/internal/core"
)

func TestServerAddr(t *testing.T) {
	tests := []struct {
		in         string
		tls, noTLS bool
		want       string
		wantTLS    bool
		wantErr    string
	}{
		{in: "irc.oftc.net", want: "irc.oftc.net:6697", wantTLS: true},
		{in: "irc.oftc.net:6697", want: "irc.oftc.net:6697", wantTLS: true},
		{in: "irc.oftc.net:6667", want: "irc.oftc.net:6667", wantTLS: false}, // plain-text port
		{in: "irc.oftc.net:6667", tls: true, want: "irc.oftc.net:6667", wantTLS: true},
		{in: "irc.oftc.net", noTLS: true, want: "irc.oftc.net:6667", wantTLS: false},
		{in: "irc.oftc.net:7000", want: "irc.oftc.net:7000", wantTLS: true},
		{in: "irc.oftc.net:7000", noTLS: true, want: "irc.oftc.net:7000", wantTLS: false},
		{in: "[::1]:6697", want: "[::1]:6697", wantTLS: true},
		{in: "x", tls: true, noTLS: true, wantErr: "contradict"},
		{in: "", wantErr: "isn't a server address"},
		{in: "irc.example.net/foo", wantErr: "isn't a server address"},
	}
	for _, tt := range tests {
		got, gotTLS, err := serverAddr(tt.in, tt.tls, tt.noTLS)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("serverAddr(%q): err = %v, want %q", tt.in, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want || gotTLS != tt.wantTLS {
			t.Errorf("serverAddr(%q, tls=%v, no-tls=%v) = %q %v %v; want %q %v", tt.in, tt.tls, tt.noTLS, got, gotTLS, err, tt.want, tt.wantTLS)
		}
	}
}

func TestDefaultNick(t *testing.T) {
	if n, err := defaultNick([]core.Network{{Nick: "rcy"}, {Nick: "rcy"}}); n != "rcy" || err != nil {
		t.Errorf("same nick: %q %v", n, err)
	}
	if _, err := defaultNick([]core.Network{{Nick: "a"}, {Nick: "b"}}); err == nil || !strings.Contains(err.Error(), "different") {
		t.Errorf("different nicks: %v", err)
	}
	if _, err := defaultNick(nil); err == nil || !strings.Contains(err.Error(), "no other networks") {
		t.Errorf("no networks: %v", err)
	}
}

func TestNetGrammar(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	parse := func(args ...string) (*cli, string) {
		t.Helper()
		var c cli
		ctx, err := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL}).Parse(args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return &c, ctx.Command()
	}
	if _, cmd := parse("net"); cmd != "net ls" {
		t.Errorf("yrc net = %q, want net ls", cmd)
	}
	c, cmd := parse("net", "add", "oftc", "irc.oftc.net", "--nick", "me", "--sasl", "me", "--no-tls")
	if cmd != "net add <name> <addr>" || c.Net.Add.Name != "oftc" || c.Net.Add.Addr != "irc.oftc.net" ||
		c.Net.Add.Nick != "me" || c.Net.Add.SASL != "me" || !c.Net.Add.NoTLS {
		t.Errorf("net add: %q %+v", cmd, c.Net.Add)
	}
	if c, _ := parse("net", "add", "twitch", "irc.chat.twitch.tv", "--twitch-auth", "abc"); c.Net.Add.Twitch != "abc" {
		t.Errorf("net add --twitch-auth: %+v", c.Net.Add)
	}
	if c, cmd := parse("net", "remove", "oftc"); cmd != "net rm <network>" || c.Net.Rm.Network != "oftc" {
		t.Errorf("net remove alias: %q", cmd)
	}
	for _, v := range []string{"connect", "disconnect"} {
		if _, cmd := parse("net", v, "oftc"); cmd != "net "+v+" <network>" {
			t.Errorf("net %s: %q", v, cmd)
		}
	}
}

func TestNetSetChange(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	parse := func(args ...string) netSetCmd {
		t.Helper()
		var c cli
		ctx, err := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL}).Parse(append([]string{"net", "set"}, args...))
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if ctx.Command() != "net set <network>" {
			t.Fatalf("%v: command %q", args, ctx.Command())
		}
		return c.Net.Set
	}
	tlsNet := core.Network{Name: "oftc", Addr: "irc.oftc.net:6697", TLS: true}
	plainNet := core.Network{Name: "old", Addr: "irc.old.net:6667"}
	cases := []struct {
		args    []string
		cur     core.Network
		want    string // the change as JSON
		wantErr string
	}{
		{args: []string{"oftc", "--nick", "rcy"}, cur: tlsNet, want: `{"nick":"rcy"}`},
		// No port: the network's TLS setting picks it.
		{args: []string{"oftc", "--addr", "irc2.oftc.net"}, cur: tlsNet, want: `{"addr":"irc2.oftc.net:6697","tls":true}`},
		{args: []string{"old", "--addr", "irc2.old.net"}, cur: plainNet, want: `{"addr":"irc2.old.net:6667","tls":false}`},
		// A port doesn't change TLS either (unlike net add); the flags do.
		{args: []string{"old", "--addr", "x.net:7000"}, cur: plainNet, want: `{"addr":"x.net:7000","tls":false}`},
		{args: []string{"oftc", "--addr", "x.net:6667"}, cur: tlsNet, want: `{"addr":"x.net:6667","tls":true}`},
		{args: []string{"oftc", "--addr", "x.net:6667", "--no-tls"}, cur: tlsNet, want: `{"addr":"x.net:6667","tls":false}`},
		{args: []string{"old", "--addr", "x.net", "--tls"}, cur: plainNet, want: `{"addr":"x.net:6697","tls":true}`},
		// TLS alone leaves the address be.
		{args: []string{"old", "--tls"}, cur: plainNet, want: `{"tls":true}`},
		{args: []string{"oftc", "--no-tls"}, cur: tlsNet, want: `{"tls":false}`},
		{args: []string{"oftc", "--no-sasl", "--no-server-password"}, cur: tlsNet, want: `{"password":"","sasl_user":""}`},
		{args: []string{"oftc", "--no-twitch-auth"}, cur: tlsNet, want: `{"twitch_client_id":""}`},
		{args: []string{"oftc"}, cur: tlsNet, wantErr: "nothing to change"},
		{args: []string{"oftc", "--twitch-auth", "cid", "--no-twitch-auth"}, cur: tlsNet, wantErr: "contradict"},
		{args: []string{"oftc", "--twitch-auth", "cid", "--server-password"}, cur: tlsNet, wantErr: "contradict"},
		{args: []string{"oftc", "--tls", "--no-tls"}, cur: tlsNet, wantErr: "contradict"},
		{args: []string{"oftc", "--sasl", "me", "--no-sasl"}, cur: tlsNet, wantErr: "contradict"},
		{args: []string{"oftc", "--server-password", "--no-server-password"}, cur: tlsNet, wantErr: "contradict"},
		{args: []string{"oftc", "--addr", "a/b"}, cur: tlsNet, wantErr: "isn't a server address"},
	}
	for _, c := range cases {
		cmd := parse(c.args...)
		set, err := cmd.change(c.cur)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%v: err = %v, want %q", c.args, err, c.wantErr)
			}
			continue
		}
		got, _ := json.Marshal(set)
		if err != nil || string(got) != c.want {
			t.Errorf("%v: change = %s, %v; want %s", c.args, got, err, c.want)
		}
	}
}

func TestFailureText(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 30, 0, 0, time.Local)
	at := func(h, m int) int64 { return time.Date(2026, 12, 11, h, m, 0, 0, time.Local).UnixMilli() }
	cases := []struct {
		n    core.Network
		want string
	}{
		{core.Network{Status: "connected", LastError: "stale"}, ""},
		{core.Network{Status: "disconnected"}, ""},
		{core.Network{Status: "disconnected", LastError: "connection lost: Ping timeout", Failures: 1, LastErrorAt: at(14, 54), FailingSince: at(14, 54)},
			"connection lost: Ping timeout (at 14:54)"},
		{core.Network{Status: "connecting", LastError: "Login authentication failed", Failures: 86, LastErrorAt: at(15, 29), FailingSince: at(14, 54)},
			"Login authentication failed (86 tries since 14:54)"},
		{core.Network{Status: "disconnected", LastError: "x", Failures: 2, FailingSince: time.Date(2026, 12, 9, 8, 5, 0, 0, time.Local).UnixMilli()},
			"x (2 tries since Dec 9 08:05)"},
	}
	for _, c := range cases {
		if got := failureText(c.n, now); got != c.want {
			t.Errorf("failureText(%+v) = %q, want %q", c.n, got, c.want)
		}
	}
}

// Secrets piped in one per line each get their line, however many are read.
func TestReadTwitchAuthPiped(t *testing.T) {
	defer func(r *bufio.Reader) { stdin = r }(stdin)
	stdin = bufio.NewReader(strings.NewReader("sec\nr1\n"))
	got, err := readTwitchAuth("cid")
	if err != nil || got["twitch_client_id"] != "cid" || got["twitch_client_secret"] != "sec" || got["twitch_refresh_token"] != "r1" {
		t.Fatalf("readTwitchAuth = %v, %v", got, err)
	}
	// A public client: an empty secret line.
	stdin = bufio.NewReader(strings.NewReader("\nr1\n"))
	if got, err := readTwitchAuth("cid"); err != nil || got["twitch_client_secret"] != "" || got["twitch_refresh_token"] != "r1" {
		t.Fatalf("public client = %v, %v", got, err)
	}
	stdin = bufio.NewReader(strings.NewReader("sec\n\n"))
	if _, err := readTwitchAuth("cid"); err == nil {
		t.Fatal("an empty refresh token should fail")
	}
}

func TestTokenText(t *testing.T) {
	now := time.Date(2026, 12, 11, 15, 30, 0, 0, time.Local)
	for _, c := range []struct {
		exp  int64
		want string
	}{
		{0, "renewed on connect"},
		{now.Add(-time.Minute).UnixMilli(), "expired, renewed on connect"},
		{now.Add(4 * time.Hour).UnixMilli(), "valid until 19:30"},
	} {
		if got := tokenText(core.Network{TokenExpires: c.exp}, now); got != c.want {
			t.Errorf("tokenText(%d) = %q, want %q", c.exp, got, c.want)
		}
	}
}
