package main

import (
	"bytes"
	"regexp"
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
	} {
		if lines[name] != want {
			t.Errorf("%s line:\n got %q\nwant %q", name, lines[name], want)
		}
	}
}
