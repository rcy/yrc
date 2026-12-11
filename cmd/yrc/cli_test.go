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
		{args: nil, command: "open"}, // no args: listing (via open with no target)
		{args: []string{"emb"}, command: "open <target>", target: "emb"},
		{args: []string{"-j", "emb"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"emb", "-j"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"--join", "emb"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"@bob"}, command: "open <target>", target: "@bob"},
		{args: []string{"libera/emb"}, command: "open <target>", target: "libera/emb"},
		{args: []string{"#emb"}, command: "open <target>", target: "#emb"},
		{args: []string{"ls"}, command: "ls"},                                  // verbs win...
		{args: []string{"open", "ls"}, command: "open <target>", target: "ls"}, // ...open reaches a buffer named like one
		{args: []string{"open", "-j", "emb"}, command: "open <target>", target: "emb", join: true},
		{args: []string{"emb", "extra"}, wantErr: "unexpected argument"},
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
}
