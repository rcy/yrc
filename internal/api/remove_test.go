package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

func TestRemoveBuffer(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	fake := newFakeIRC(t)
	cr, st, wsURL, stop := startDaemon(t, dbPath, fake, "#c", "#d")

	cl := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	cl.until(func(f frame) bool { return f.Type == "ready" })
	var seen []frame // frames read by the last call, the reply included
	call := func(id string, req map[string]any) frame {
		t.Helper()
		req["id"] = id
		wsjson.Write(context.Background(), cl.c, req)
		var f frame
		f, seen = cl.until(func(f frame) bool { return f.Type == "reply" && f.ID == id })
		return f
	}

	fake.register()
	fake.expect("JOIN #c")
	fake.send(":me!u@h JOIN #c")
	fake.send(":me!u@h JOIN #d")
	fake.send(":alice!a@h PRIVMSG #c :kernel panic here")
	f, _ := cl.until(isEvent("privmsg", "kernel panic here"))
	var msg store.Event
	json.Unmarshal(f.Data, &msg)
	ch := msg.BufferID
	fake.send(":carol!c@h PRIVMSG me :psst")
	f, _ = cl.until(isEvent("privmsg", "psst"))
	var pm store.Event
	json.Unmarshal(f.Data, &pm)

	bufID := func(name string) int64 {
		snap, sub := cr.Attach()
		cr.Detach(sub)
		for _, b := range snap.Buffers {
			if b.Name == name {
				return b.ID
			}
		}
		return 0
	}
	d, server := bufID("#d"), bufID("*")

	// Joined: refused.
	if r := call("r1", map[string]any{"op": "remove", "buffer": ch}); !strings.Contains(r.Error, "you're in #c; leave it first") {
		t.Fatalf("remove while joined: %q", r.Error)
	}
	if r := call("r2", map[string]any{"op": "remove", "buffer": server}); !strings.Contains(r.Error, "server buffer") {
		t.Fatalf("remove server buffer: %q", r.Error)
	}

	// Leave, then remove: the buffer and its history are gone.
	call("p", map[string]any{"op": "part", "buffer": ch})
	fake.expect("PART #c")
	fake.send(":me!u@h PART #c")
	cl.until(func(f frame) bool {
		var b core.BufferView
		return f.Type == "buffer" && json.Unmarshal(f.Data, &b) == nil && b.ID == ch && !b.Joined
	})
	if r := call("r3", map[string]any{"op": "remove", "buffer": ch}); r.Error != "" {
		t.Fatalf("remove after part: %q", r.Error)
	}
	// Published before the reply.
	removed := false
	for _, f := range seen {
		var r struct{ ID int64 }
		removed = removed || f.Type == "buffer_removed" && json.Unmarshal(f.Data, &r) == nil && r.ID == ch
	}
	if !removed {
		t.Fatal("no buffer_removed before the reply")
	}
	if evs, _ := st.History(ch, 0, 10); len(evs) != 0 {
		t.Fatalf("history left after remove: %v", evs)
	}
	if r := call("r4", map[string]any{"op": "remove", "buffer": ch}); r.Error != "no such buffer" {
		t.Fatalf("second remove: %q", r.Error)
	}

	// Private chats need no leaving.
	if r := call("r5", map[string]any{"op": "remove", "buffer": pm.BufferID}); r.Error != "" {
		t.Fatalf("remove private chat: %q", r.Error)
	}

	// Disconnected: #d isn't joined, but would be on reconnect, so it's refused
	// until parted (which, while disconnected, just stops the autojoin).
	if _, err := cr.NetDisconnect(1); err != nil {
		t.Fatal(err)
	}
	if r := call("r6", map[string]any{"op": "remove", "buffer": d}); !strings.Contains(r.Error, "#d is joined when test reconnects; leave it first") {
		t.Fatalf("remove autojoined channel: %q", r.Error)
	}
	if r := call("p2", map[string]any{"op": "part", "buffer": d}); r.Error != "" {
		t.Fatalf("part while disconnected: %q", r.Error)
	}
	if r := call("r7", map[string]any{"op": "remove", "buffer": d}); r.Error != "" {
		t.Fatalf("remove after disconnected part: %q", r.Error)
	}

	// Search still works (the full-text index stayed consistent) and the
	// removed buffers don't come back after a restart.
	stop()
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.CheckSearchIndex(); err != nil {
		t.Fatalf("search index: %v", err)
	}
	bufs, _ := st2.Buffers(1)
	st2.Close()
	var names []string
	for _, b := range bufs {
		names = append(names, b.Name)
	}
	if strings.Join(names, ",") != "*" {
		t.Fatalf("buffers after restart: %v", names)
	}
	if aj, _ := st2.Autojoins(1, "#d"); aj {
		t.Fatal("#d still autojoined")
	}
}
