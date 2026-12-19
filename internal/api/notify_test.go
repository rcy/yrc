package api_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/coder/websocket/wsjson"

	"github.com/rcy/yrc/internal/core"
)

func TestSetNotify(t *testing.T) {
	fake := newFakeIRC(t)
	_, _, wsURL, _ := startDaemon(t, filepath.Join(t.TempDir(), "test.db"), fake, "#c")

	hello := map[string]any{"op": "hello", "token": "secret"}
	a := dial(t, wsURL, hello)
	a.until(func(f frame) bool { return f.Type == "ready" })
	b := dial(t, wsURL, hello)
	b.until(func(f frame) bool { return f.Type == "ready" })

	fake.register()
	fake.expect("JOIN #c")
	fake.send(":me!u@h JOIN #c")
	isBuffer := func(name string) func(frame) bool {
		return func(f frame) bool {
			var v core.BufferView
			return f.Type == "buffer" && json.Unmarshal(f.Data, &v) == nil && v.Name == name && v.Joined
		}
	}
	f, _ := a.until(isBuffer("#c"))
	b.until(isBuffer("#c"))
	var ch core.BufferView
	json.Unmarshal(f.Data, &ch)
	if ch.Notify != "all" {
		t.Fatalf("default notify = %q", ch.Notify)
	}

	call := func(id string, req map[string]any) frame {
		t.Helper()
		req["id"] = id
		wsjson.Write(context.Background(), a.c, req)
		f, _ := a.until(func(f frame) bool { return f.Type == "reply" && f.ID == id })
		return f
	}

	r := call("n1", map[string]any{"op": "set_notify", "buffer": ch.ID, "notify": "none"})
	if r.Error != "" {
		t.Fatalf("set_notify: %q", r.Error)
	}
	var v core.BufferView
	if err := json.Unmarshal(r.Data, &v); err != nil || v.ID != ch.ID || v.Notify != "none" {
		t.Fatalf("reply = %s, %v", r.Data, err)
	}

	// The other client sees it live.
	b.until(func(f frame) bool {
		var v core.BufferView
		return f.Type == "buffer" && json.Unmarshal(f.Data, &v) == nil && v.ID == ch.ID && v.Notify == "none"
	})

	if r := call("n2", map[string]any{"op": "set_notify", "buffer": ch.ID, "notify": "loud"}); r.Error == "" {
		t.Fatal("set_notify accepted a bad level")
	}
	if r := call("n3", map[string]any{"op": "set_notify", "buffer": 999, "notify": "none"}); r.Error == "" {
		t.Fatal("set_notify accepted an unknown buffer")
	}

	// A new client's snapshot has it.
	c := dial(t, wsURL, hello)
	f, _ = c.until(func(f frame) bool { return f.Type == "snapshot" })
	var snap core.Snapshot
	if err := json.Unmarshal(f.Data, &snap); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, bv := range snap.Buffers {
		if bv.ID == ch.ID {
			found = true
			if bv.Notify != "none" {
				t.Fatalf("snapshot notify = %q", bv.Notify)
			}
		}
	}
	if !found {
		t.Fatal("buffer not in snapshot")
	}
}
