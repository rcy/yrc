package main

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/core"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestPrintBuffersMembersBeforeUnread(t *testing.T) {
	snap := core.Snapshot{
		Networks: []core.Network{{ID: 1, Name: "libera", Nick: "me", Status: "connected"}},
		Buffers: []core.BufferView{
			{ID: 1, Network: 1, Name: "#busy", Kind: "channel", Joined: true,
				Members: []core.Member{{Nick: "a"}, {Nick: "b"}}, Unread: 13, Highlights: 1},
			{ID: 2, Network: 1, Name: "#quiet", Kind: "channel", Joined: true,
				Members: []core.Member{{Nick: "a"}}},
			{ID: 5, Network: 1, Name: "#big", Kind: "channel", Joined: true,
				Members: make([]core.Member, 120), Unread: 7},
			{ID: 3, Network: 1, Name: "#gone", Kind: "channel", Unread: 2},
			{ID: 4, Network: 1, Name: "bob", Kind: "query", Unread: 1},
			{ID: 6, Network: 1, Name: "#noisy", Kind: "channel", Joined: true,
				Members: make([]core.Member, 3), Unread: 40, Highlights: 2, Notify: "none"},
			{ID: 7, Network: 1, Name: "#muted", Kind: "channel", Joined: true,
				Members: make([]core.Member, 1), Notify: "none"},
		},
	}
	var buf bytes.Buffer
	printBuffers(&buf, snap)
	lines := map[string]string{}
	for _, l := range strings.Split(ansiRE.ReplaceAllString(buf.String(), ""), "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			lines[f[0]] = l
		}
	}
	for name, want := range map[string]string{
		"#big":   "  #big    ● joined      120 members\t 7 unread",
		"#busy":  "  #busy   ● joined        2 members\t13 unread, 1 mention",
		"#quiet": "  #quiet  ● joined        1 members",
		"#gone":  "  #gone   ○ not joined   2 unread",
		"bob":    "  bob     ● private      1 unread",
		"#noisy": "  #noisy  ● joined        3 members\t40 unread (ignored)",
		"#muted": "  #muted  ● joined        1 members\tignored",
	} {
		if lines[name] != want {
			t.Errorf("%s line:\n got %q\nwant %q", name, lines[name], want)
		}
	}
	if strings.Contains(lines["#noisy"], "mention") {
		t.Errorf("an ignored channel shouldn't call out mentions: %q", lines["#noisy"])
	}
}

func TestUnreadBuffers(t *testing.T) {
	snap := core.Snapshot{
		Networks: []core.Network{{ID: 1, Name: "libera"}},
		Buffers: []core.BufferView{
			{ID: 1, Network: 1, Name: "libera", Kind: "server"},
			{ID: 2, Network: 1, Name: "#normal", Kind: "channel", Notify: "all"},
			{ID: 3, Network: 1, Name: "#noisy", Kind: "channel", Notify: "none"},
			{ID: 4, Network: 1, Name: "bob", Kind: "query", Notify: "none"},
			{ID: 5, Network: 1, Name: "#old", Kind: "channel"}, // older server: no level
		},
	}
	ids := func(bufs []core.BufferView) []int64 {
		var out []int64
		for _, b := range bufs {
			out = append(out, b.ID)
		}
		return out
	}
	if got := ids(unreadBuffers(snap, nil)); !slices.Equal(got, []int64{2, 5}) {
		t.Errorf("no target: got %v, want [2 5]", got)
	}
	if got := ids(unreadBuffers(snap, &snap.Buffers[2])); !slices.Equal(got, []int64{3}) {
		t.Errorf("ignored target: got %v, want [3]", got)
	}
	if got := ids(unreadBuffers(snap, &snap.Buffers[1])); !slices.Equal(got, []int64{2}) {
		t.Errorf("normal target: got %v, want [2]", got)
	}
}

func TestNotifyMessage(t *testing.T) {
	for _, tc := range []struct {
		level   string
		already bool
		want    string
	}{
		{"none", false, "ignoring #emb"},
		{"all", false, "no longer ignoring #emb"},
		{"none", true, "already ignoring #emb"},
		{"all", true, "not ignoring #emb"},
	} {
		if got := notifyMessage("#emb", tc.level, tc.already); got != tc.want {
			t.Errorf("notifyMessage(%q, %v) = %q, want %q", tc.level, tc.already, got, tc.want)
		}
	}
}
