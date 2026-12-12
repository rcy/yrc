package main

import (
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/core"
)

func TestResolve(t *testing.T) {
	one := core.Snapshot{
		Networks: []core.Network{{ID: 1, Name: "libera", Status: "connected"}},
		Buffers: []core.BufferView{
			{ID: 10, Network: 1, Name: "*", Kind: "server"},
			{ID: 11, Network: 1, Name: "#emb", Kind: "channel", Joined: true},
			{ID: 12, Network: 1, Name: "#bob", Kind: "channel"},
			{ID: 13, Network: 1, Name: "bob", Kind: "query"},
			{ID: 14, Network: 1, Name: "alice", Kind: "query"},
			{ID: 15, Network: 1, Name: "##go", Kind: "channel"},
		},
	}
	two := one
	two.Networks = append(append([]core.Network{}, one.Networks...), core.Network{ID: 2, Name: "oftc", Status: "connected"})
	two.Buffers = append(append([]core.BufferView{}, one.Buffers...), core.BufferView{ID: 21, Network: 2, Name: "#emb", Kind: "channel"})

	tests := []struct {
		snap     core.Snapshot
		arg      string
		join     bool
		wantBuf  int64  // existing buffer
		wantKind string // or: create this
		wantName string
		wantErr  string // or: fail with this
	}{
		// Bare names open existing buffers only, preferring the channel.
		{snap: one, arg: "emb", wantBuf: 11},
		{snap: one, arg: "EMB", wantBuf: 11},
		{snap: one, arg: "bob", wantBuf: 12}, // #bob and query bob both exist: channel wins
		{snap: one, arg: "alice", wantBuf: 14},
		{snap: one, arg: "libera/emb", wantBuf: 11},
		{snap: one, arg: "embb", wantErr: "yrc open -j embb"}, // typo: hint, don't join
		{snap: one, arg: "embb", wantErr: "yrc open @embb"},
		{snap: one, arg: "#emb", wantBuf: 11},
		{snap: one, arg: "##go", wantBuf: 15},
		{snap: one, arg: "##nope", wantErr: "yrc open -j '##nope'"}, // ## needs the full, quoted name
		{snap: one, arg: "&nope", wantErr: "yrc open -j '&nope'"},

		// @ means a nick, existing or new.
		{snap: one, arg: "@bob", wantBuf: 13},
		{snap: one, arg: "@carol", wantKind: "query", wantName: "carol"},
		{snap: one, arg: "@emb", wantKind: "query", wantName: "emb"},

		// -j means a channel, existing or new.
		{snap: one, arg: "emb", join: true, wantBuf: 11},
		{snap: one, arg: "bob", join: true, wantBuf: 12},
		{snap: one, arg: "new", join: true, wantKind: "channel", wantName: "#new"},
		{snap: one, arg: "#new", join: true, wantKind: "channel", wantName: "#new"},
		{snap: one, arg: "##new", join: true, wantKind: "channel", wantName: "##new"},
		{snap: one, arg: "&local", join: true, wantKind: "channel", wantName: "&local"},
		{snap: one, arg: "@bob", join: true, wantErr: "bob is a nick, not a channel; to talk to them: yrc open @bob"},

		{snap: one, arg: "@", wantErr: "empty"},
		{snap: one, arg: "#", join: true, wantErr: "empty"},

		// Several networks.
		{snap: two, arg: "emb", wantErr: "yrc open oftc/emb"},
		{snap: two, arg: "oftc/emb", wantBuf: 21},
		{snap: two, arg: "bob", wantBuf: 12}, // only on libera
		{snap: two, arg: "new", join: true, wantErr: "yrc open -j oftc/new"},
		{snap: two, arg: "OFTC/new", join: true, wantKind: "channel", wantName: "#new"},
		{snap: two, arg: "oftc/@bob", wantKind: "query", wantName: "bob"},
		{snap: two, arg: "nonet/x", join: true, wantErr: "several networks"}, // unknown prefix is part of the name
	}
	for _, tt := range tests {
		desc := tt.arg
		if tt.join {
			desc = "-j " + desc
		}
		got, err := resolve(tt.snap, tt.arg, tt.join, openHints(tt.join))
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("resolve(%s): err = %v, want containing %q", desc, err, tt.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolve(%s): unexpected error %v", desc, err)
			continue
		}
		if tt.wantBuf != 0 {
			if got.buf == nil || got.buf.ID != tt.wantBuf {
				t.Errorf("resolve(%s) = %+v, want existing buffer %d", desc, got, tt.wantBuf)
			}
			continue
		}
		if got.buf != nil || got.kind != tt.wantKind || got.name != tt.wantName {
			t.Errorf("resolve(%s) = buf:%v kind:%q name:%q, want new %s %q", desc, got.buf, got.kind, got.name, tt.wantKind, tt.wantName)
		}
	}
}

// Each verb phrases "nothing called" hints as its own corrected command.
func TestResolveHintsPerVerb(t *testing.T) {
	one := core.Snapshot{Networks: []core.Network{{ID: 1, Name: "libera", Status: "connected"}}}
	two := core.Snapshot{Networks: []core.Network{{ID: 1, Name: "libera"}, {ID: 2, Name: "oftc"}}}
	tests := []struct {
		name string
		snap core.Snapshot
		arg  string
		join bool
		h    hints
		want string
	}{
		{"send", one, "sabetts", false, (&sendCmd{Target: "sabetts", Text: []string{"hello", "from", "yrc"}}).hints(),
			`nothing called "sabetts"
  to join #sabetts: yrc join sabetts
  to talk to nick sabetts: yrc send @sabetts hello from yrc`},
		{"send --me, text needing quotes", one, "bob", false, (&sendCmd{Me: true, Text: []string{"it's", "*fine*"}}).hints(),
			`to talk to nick bob: yrc send --me @bob 'it'\''s' '*fine*'`},
		{"send, several networks", two, "@bob", false, (&sendCmd{Text: []string{"hi"}}).hints(),
			"yrc send libera/@bob hi\n  yrc send oftc/@bob hi"},
		{"open", one, "emb", false, openHints(false),
			"to join #emb: yrc open -j emb\n  to talk to nick emb: yrc open @emb"},
		{"log -f", one, "emb", false, (&logCmd{Follow: true}).hints(),
			"to join #emb: yrc join emb\n  to talk to nick emb: yrc log -f @emb"},
		{"unread --mark", one, "emb", false, (&unreadCmd{Mark: true}).hints(),
			"to talk to nick emb: yrc unread --mark @emb"},
		{"part: nothing to suggest", one, "emb", false, (&partCmd{}).hints(),
			`nothing called "emb"`},
		{"open -j @nick", one, "@bob", true, openHints(true),
			"bob is a nick, not a channel; to talk to them: yrc open @bob"},
	}
	for _, tt := range tests {
		_, err := resolve(tt.snap, tt.arg, tt.join, tt.h)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err =\n%v\nwant containing\n%s", tt.name, err, tt.want)
		}
		if tt.name == "part: nothing to suggest" && err != nil && strings.Contains(err.Error(), "\n") {
			t.Errorf("part: unexpected suggestions: %v", err)
		}
	}
}
