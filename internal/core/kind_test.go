package core

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
)

// plainConn is a non-IRC backend's connection: no Raw.
type plainConn struct{ h *NetHandle }

func (c *plainConn) Privmsg(string, string) error { return nil }
func (c *plainConn) Action(string, string) error  { return nil }
func (c *plainConn) Join(string) error            { return nil }
func (c *plainConn) Part(string, string) error    { return nil }
func (c *plainConn) HasEcho() bool                { return true }
func (c *plainConn) Attach(h *NetHandle)          { c.h = h }
func (c *plainConn) Run()                         {}
func (c *plainConn) Close()                       {}

// failConn fails every connect, like a backend that can't log in.
type failConn struct{ plainConn }

func (c *failConn) Run() {
	c.h.Do(func(tx *Tx) {
		tx.SetStatus("connecting")
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "connect failed: bad token"})
		tx.SetStatus("disconnected")
	})
}

func newTestCore(t *testing.T) (*Core, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c, err := New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	return c, st
}

func TestChannelsNeedsLister(t *testing.T) {
	c, _ := newTestCore(t)
	h, err := c.AddNetwork("libera", "me", &plainConn{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Channels(h.n.ID); err == nil || !strings.Contains(err.Error(), "isn't supported on irc networks") {
		t.Fatalf("Channels = %v", err)
	}
}

// RemoteBuffer finds a backend's channel by its ID, adopting the buffer a
// join made by name, so renames don't split the history.
func TestRemoteBuffer(t *testing.T) {
	c, st := newTestCore(t)
	h, err := c.AddNetwork("chat", "me", &plainConn{})
	if err != nil {
		t.Fatal(err)
	}
	var joined, byID, renamed, other *Buffer
	h.Do(func(tx *Tx) {
		joined = tx.buffer("#a/general", "channel") // as Join makes it
		byID = tx.RemoteBuffer("200", "#a/general", "channel")
		renamed = tx.RemoteBuffer("200", "#a/general-chat", "channel")
		other = tx.RemoteBuffer("201", "#a/general", "channel") // same name, different channel
	})
	if byID != joined || renamed != joined || byID.RemoteID != "200" {
		t.Fatalf("not adopted: %+v %+v %+v", joined, byID, renamed)
	}
	if other == joined || other.Name != "#a/general~201" {
		t.Fatalf("clash = %+v", other)
	}
	bufs, _ := st.Buffers(h.n.ID)
	for _, b := range bufs {
		if b.ID == joined.ID && b.RemoteID != "200" {
			t.Fatalf("remote id not stored: %+v", b)
		}
	}
}

func TestRawNeedsRawSender(t *testing.T) {
	c, _ := newTestCore(t)
	h, err := c.AddNetwork("chat", "me", &plainConn{})
	if err != nil {
		t.Fatal(err)
	}
	h.n.Kind = "chat"
	err = c.Raw(h.n.ID, "PING x")
	if err == nil || !strings.Contains(err.Error(), "aren't supported on chat networks") {
		t.Fatalf("Raw = %v", err)
	}
}

// A backend that knows about mentions itself (e.g. Discord's mentions
// list) sets Highlight; Emit keeps it even if the text doesn't name us.
func TestEmitKeepsBackendHighlight(t *testing.T) {
	c, st := newTestCore(t)
	h, err := c.AddNetwork("chat", "me", &plainConn{})
	if err != nil {
		t.Fatal(err)
	}
	var b *Buffer
	h.Do(func(tx *Tx) {
		b = tx.TargetBuffer("#room")
		tx.Emit(b, store.Event{Kind: "privmsg", Nick: "bob", Text: "hi @you", Highlight: true})
		tx.Emit(b, store.Event{Kind: "privmsg", Nick: "bob", Text: "plain"})
	})
	evs, err := st.History(b.ID, 0, 10)
	if err != nil || len(evs) != 2 {
		t.Fatalf("history = %v, %v", evs, err)
	}
	if !evs[0].Highlight || evs[1].Highlight {
		t.Fatalf("highlights = %v, %v; want true, false", evs[0].Highlight, evs[1].Highlight)
	}
	if b.unread != 2 || b.highlights != 1 {
		t.Fatalf("unread %d, highlights %d", b.unread, b.highlights)
	}
}

// Another backend's settings aren't IRC's: no address or nick is needed.
// If it can't connect, the add is undone like an IRC one.
func TestNetAddOtherKind(t *testing.T) {
	c, st := newTestCore(t)
	c.SetConnector(func(store.NetworkSettings) Connection { return &failConn{} })

	_, err := c.NetAdd(store.NetworkSettings{Name: "bad", Kind: "chat", Config: map[string]string{"token": "x"}})
	if err == nil || !strings.Contains(err.Error(), "bad token") || strings.Contains(err.Error(), "TLS") {
		t.Fatalf("NetAdd = %v; want the backend's reason, without IRC advice", err)
	}
	nets, _ := st.Networks()
	for _, n := range nets {
		if n.Name == "bad" && !n.Removed {
			t.Fatalf("failed add left %+v", n)
		}
	}

	// One that connects is kept, with its kind and config.
	c.SetConnector(func(store.NetworkSettings) Connection { return &connectsConn{&plainConn{}} })
	n, err := c.NetAdd(store.NetworkSettings{Name: "good", Kind: "chat", Config: map[string]string{"token": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	if n.Kind != "chat" {
		t.Fatalf("network kind = %q", n.Kind)
	}
	nets, _ = st.Networks()
	var saved store.NetworkSettings
	for _, s := range nets {
		if s.Name == "good" {
			saved = s
		}
	}
	if saved.Kind != "chat" || saved.Config["token"] != "y" {
		t.Fatalf("saved = %+v", saved)
	}
	c.Shutdown()
}

// connectsConn connects at once.
type connectsConn struct{ *plainConn }

func (c *connectsConn) Run() {
	c.h.Do(func(tx *Tx) { tx.SetStatus("connected") })
}
