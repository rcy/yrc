package main

import (
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

func TestCLIGrammar(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	t.Setenv("YRC_URL", "")
	tests := []struct {
		args    []string
		command string
		target  string
		join    bool
		wantErr string
	}{
		{args: nil, command: "ls"}, // no args: the listing
		{args: []string{"ls"}, command: "ls"},
		{args: []string{"open", "emb"}, command: "open <target>", target: "emb"},
		{args: []string{"open", "-j", "emb"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"open", "emb", "-j"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"open", "--join", "emb"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"open", "@bob"}, command: "open <target>", target: "@bob"},
		{args: []string{"open", "libera/emb"}, command: "open <target>", target: "libera/emb"},
		{args: []string{"open", "ls"}, command: "open <target>", target: "ls"}, // a buffer named like a verb
		{args: []string{"open"}, wantErr: "expected \"<target>\""},
		{args: []string{"emb"}, wantErr: "unexpected argument emb"}, // the first word is always a verb
		{args: []string{"open", "emb", "extra"}, wantErr: "unexpected argument extra"},
		{args: []string{"ls", "-j"}, wantErr: "-j"},
	}
	for _, tt := range tests {
		var c cli
		k, err := kong.New(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL},
			kong.Exit(func(int) { t.Fatalf("%v: exited", tt.args) }))
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := k.Parse(tt.args)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%v: err = %v, want containing %q", tt.args, err, tt.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v: %v", tt.args, err)
			continue
		}
		if ctx.Command() != tt.command || c.Open.Target != tt.target || c.Open.Join != tt.join {
			t.Errorf("%v: command %q target %q join %v; want %q %q %v",
				tt.args, ctx.Command(), c.Open.Target, c.Open.Join, tt.command, tt.target, tt.join)
		}
		if c.URL != "ws://127.0.0.1:8080/ws" || c.Token != "tok" {
			t.Errorf("%v: url %q token %q", tt.args, c.URL, c.Token)
		}
	}
}

func TestCLITokenRequired(t *testing.T) {
	t.Setenv("YRC_TOKEN", "") // set but empty counts as missing
	var c cli
	k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
	if _, err := k.Parse([]string{"ls"}); err == nil || !strings.Contains(err.Error(), "missing token") {
		t.Fatalf("err = %v, want missing token", err)
	}
	if _, err := k.Parse([]string{"--token", "x", "ls"}); err != nil {
		t.Fatalf("--token flag: %v", err)
	}
	// Commands that don't talk to the server don't need one.
	if ctx, err := k.Parse([]string{"elisp"}); err != nil || ctx.Command() != "elisp" {
		t.Fatalf("elisp without a token: %v", err)
	}
}

func TestCLIVerbs(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	parse := func(args ...string) (*cli, string) {
		t.Helper()
		var c cli
		k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
		ctx, err := k.Parse(args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return &c, ctx.Command()
	}

	c, cmd := parse("send", "emb", "hello", "there")
	if cmd != "send <target> <text>" || c.Send.Target != "emb" || strings.Join(c.Send.Text, " ") != "hello there" || c.Send.Me {
		t.Errorf("send: %q %+v", cmd, c.Send)
	}
	// Flags go before the target; everything after it is message text.
	c, _ = parse("send", "--me", "emb", "waves")
	if !c.Send.Me || strings.Join(c.Send.Text, " ") != "waves" {
		t.Errorf("send --me: %+v", c.Send)
	}
	c, _ = parse("send", "emb", "-1", "is", "fine", "--me")
	if c.Send.Me || strings.Join(c.Send.Text, " ") != "-1 is fine --me" {
		t.Errorf("send with dashes in text: %+v", c.Send)
	}
	c, cmd = parse("send", "emb") // no text: read stdin
	if cmd != "send <target>" || len(c.Send.Text) != 0 {
		t.Errorf("send without text: %q %+v", cmd, c.Send)
	}

	c, cmd = parse("discord", "login")
	if cmd != "discord login" || c.Discord.Login.Name != "discord" {
		t.Errorf("discord login: %q %+v", cmd, c.Discord.Login)
	}
	if c, _ = parse("discord", "login", "--with-token"); !c.Discord.Login.WithToken {
		t.Errorf("discord login --with-token: %+v", c.Discord.Login)
	}
	if _, cmd = parse("discord", "dms"); cmd != "discord dms" {
		t.Errorf("discord dms: %q", cmd)
	}
	c, cmd = parse("discord", "channels", "rust", "-n", "work")
	if cmd != "discord channels <server>" || c.Discord.Channels.Server != "rust" || c.Discord.Channels.Network != "work" {
		t.Errorf("discord channels: %q %+v", cmd, c.Discord.Channels)
	}

	c, _ = parse("unread")
	if c.Unread.Target != "" || c.Unread.Mark || c.Unread.Limit != 100 {
		t.Errorf("unread: %+v", c.Unread)
	}
	c, _ = parse("unread", "--mark", "emb", "-n", "5", "--json")
	if c.Unread.Target != "emb" || !c.Unread.Mark || c.Unread.Limit != 5 || !c.Unread.JSON {
		t.Errorf("unread flags: %+v", c.Unread)
	}

	c, _ = parse("log", "-f", "emb", "-n", "20")
	if c.Log.Target != "emb" || !c.Log.Follow || c.Log.Lines != 20 {
		t.Errorf("log: %+v", c.Log)
	}
	c, _ = parse("log", "--since", "2h", "emb")
	if c.Log.Target != "emb" || c.Log.Since != "2h" {
		t.Errorf("log --since: %+v", c.Log)
	}

	c, cmd = parse("search", "emb", "kernel", "panic")
	if cmd != "search <target> <query>" || c.Search.Target != "emb" || c.Search.query() != "kernel panic" || c.Search.Limit != 50 {
		t.Errorf("search: %q %+v", cmd, c.Search)
	}
	// Like send: flags before the target, everything after it is the query.
	c, _ = parse("search", "-n", "5", "--json", "emb", "-x", "--json")
	if c.Search.Limit != 5 || !c.Search.JSON || c.Search.query() != "-x --json" {
		t.Errorf("search flags: %+v", c.Search)
	}
	{
		var c cli
		k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
		if _, err := k.Parse([]string{"search", "emb"}); err == nil {
			t.Error("search without a query should fail to parse")
		}
	}

	c, _ = parse("join", "emb")
	if c.Join.Channel != "emb" {
		t.Errorf("join: %+v", c.Join)
	}
	c, _ = parse("part", "emb", "see", "you")
	if c.Part.Channel != "emb" || strings.Join(c.Part.Reason, " ") != "see you" {
		t.Errorf("part: %+v", c.Part)
	}
	c, _ = parse("ls", "--json")
	if !c.Ls.JSON {
		t.Errorf("ls --json: %+v", c.Ls)
	}

	c, cmd = parse("ignore", "emb")
	if cmd != "ignore <target>" || c.Ignore.Target != "emb" {
		t.Errorf("ignore: %q %+v", cmd, c.Ignore)
	}
	c, cmd = parse("unignore", "libera/emb")
	if cmd != "unignore <target>" || c.Unignore.Target != "libera/emb" {
		t.Errorf("unignore: %q %+v", cmd, c.Unignore)
	}
	for _, verb := range []string{"ignore", "unignore"} {
		var c cli
		k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
		if _, err := k.Parse([]string{verb}); err == nil {
			t.Errorf("%s without a target should fail to parse", verb)
		}
	}
}

func TestOpenHint(t *testing.T) {
	t.Setenv("YRC_TOKEN", "tok")
	var c cli
	k := kong.Must(&c, kong.Name("yrc"), kong.Vars{"defaultURL": defaultURL})
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"emb"}, `unknown command "emb"; to open it: yrc open emb`},
		{[]string{"-j", "emb"}, `unknown command "emb"; to open it: yrc open -j emb`},
		{[]string{"emb", "-j"}, `unknown command "emb"; to open it: yrc open -j emb`},
		{[]string{"--url", "ws://x", "emb"}, `unknown command "emb"; to open it: yrc open emb`},
		{[]string{"#emb"}, `unknown command "#emb"; to open it: yrc open '#emb'`},
		{[]string{"@bob"}, `unknown command "@bob"; to open it: yrc open @bob`},
		{[]string{"open", "emb", "x"}, ""}, // a real verb: kong's own error applies
		{[]string{"ls", "-j"}, ""},
		{nil, ""},
	}
	for _, tt := range tests {
		if got := openHint(k, tt.args); got != tt.want {
			t.Errorf("openHint(%v) = %q, want %q", tt.args, got, tt.want)
		}
	}
}
