package core

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
)

func snapBuffer(t *testing.T, c *Core, id int64) BufferView {
	t.Helper()
	snap, sub := c.Attach()
	c.Detach(sub)
	for _, b := range snap.Buffers {
		if b.ID == id {
			return b
		}
	}
	t.Fatalf("buffer %d not in snapshot", id)
	return BufferView{}
}

func TestSetNotify(t *testing.T) {
	c, st := newTestCore(t)
	h, err := c.AddNetwork("chat", "me", &plainConn{})
	if err != nil {
		t.Fatal(err)
	}
	var b *Buffer
	h.Do(func(tx *Tx) { b = tx.buffer("#c", "channel") })

	if v := snapBuffer(t, c, b.ID); v.Notify != store.NotifyAll {
		t.Fatalf("default notify = %q", v.Notify)
	}

	// Validation: unknown levels and buffers are rejected, nothing changes.
	if _, err := c.SetNotify(b.ID, "loud"); err == nil {
		t.Fatal("SetNotify accepted an unknown level")
	}
	if _, err := c.SetNotify(999, store.NotifyNone); err == nil {
		t.Fatal("SetNotify accepted an unknown buffer")
	}
	bufs, _ := st.Buffers(h.n.ID)
	for _, sb := range bufs {
		if sb.Notify != store.NotifyAll {
			t.Fatalf("stored notify changed to %q", sb.Notify)
		}
	}

	// Setting it publishes a "buffer" frame.
	_, sub := c.Attach()
	defer c.Detach(sub)
	v, err := c.SetNotify(b.ID, store.NotifyNone)
	if err != nil {
		t.Fatal(err)
	}
	if v.Notify != store.NotifyNone || v.ID != b.ID {
		t.Fatalf("returned view = %+v", v)
	}
	waitBufferFrame(t, sub, b.ID, store.NotifyNone)
	if v := snapBuffer(t, c, b.ID); v.Notify != store.NotifyNone {
		t.Fatalf("snapshot notify = %q", v.Notify)
	}

	// Unread still counts in an ignored buffer.
	h.Do(func(tx *Tx) { tx.Emit(b, store.Event{Kind: "privmsg", Nick: "bob", Text: "hi"}) })
	if b.unread != 1 {
		t.Fatalf("unread = %d, want 1", b.unread)
	}
	if v := snapBuffer(t, c, b.ID); v.Unread != 1 {
		t.Fatalf("snapshot unread = %d, want 1", v.Unread)
	}

	// A new Core over the same store keeps it.
	c2, err := New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.AddNetwork("chat", "me", &plainConn{}); err != nil {
		t.Fatal(err)
	}
	if v := snapBuffer(t, c2, b.ID); v.Notify != store.NotifyNone {
		t.Fatalf("after restart notify = %q", v.Notify)
	}
}

func waitBufferFrame(t *testing.T, sub *hub.Sub, id int64, notify string) {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case msg := <-sub.C:
			var f struct {
				Type string     `json:"type"`
				Data BufferView `json:"data"`
			}
			if err := json.Unmarshal(msg, &f); err != nil {
				t.Fatal(err)
			}
			if f.Type == "buffer" && f.Data.ID == id {
				if f.Data.Notify != notify {
					t.Fatalf("buffer frame notify = %q, want %q", f.Data.Notify, notify)
				}
				return
			}
		case <-timeout:
			t.Fatal("no buffer frame")
		}
	}
}
