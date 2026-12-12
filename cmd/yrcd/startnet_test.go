package main

import (
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"yrc/internal/core"
	"yrc/internal/hub"
	"yrc/internal/store"
)

// stubConn records whether yrcd started it, without any IRC.
type stubConn struct {
	name string
	ran  *sync.Map
}

func (s *stubConn) Privmsg(string, string) error { return nil }
func (s *stubConn) Action(string, string) error  { return nil }
func (s *stubConn) Join(string) error            { return nil }
func (s *stubConn) Part(string, string) error    { return nil }
func (s *stubConn) Raw(string) error             { return nil }
func (s *stubConn) HasEcho() bool                { return true }
func (s *stubConn) Attach(*core.NetHandle)       {}
func (s *stubConn) Run()                         { s.ran.Store(s.name, true) }
func (s *stubConn) Close()                       {}

func TestStartNetworks(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	put := func(s store.NetworkSettings) int64 {
		id, err := st.PutNetwork(s)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	put(store.NetworkSettings{Name: "added", Addr: "a:1", Nick: "me", Enabled: true})
	put(store.NetworkSettings{Name: "paused", Addr: "p:1", Nick: "me", Enabled: false})
	st.RemoveNetwork(put(store.NetworkSettings{Name: "gone", Addr: "g:1", Nick: "me", Enabled: true}))

	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	ran := &sync.Map{}
	cr.SetConnector(func(s store.NetworkSettings) core.Connection { return &stubConn{name: s.Name, ran: ran} })
	if err := startNetworks(st, cr); err != nil {
		t.Fatal(err)
	}

	snap, sub := cr.Attach()
	cr.Detach(sub)
	var loaded []string
	for _, n := range snap.Networks {
		loaded = append(loaded, n.Name)
	}
	sort.Strings(loaded)
	if got := strings.Join(loaded, " "); got != "added paused" {
		t.Fatalf("loaded networks = %q", got)
	}
	// Run is started in a goroutine: give the expected one time to start.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, ok := ran.Load("added"); ok {
			break
		}
	}
	cr.Shutdown()
	for name, want := range map[string]bool{"added": true, "paused": false, "gone": false} {
		_, got := ran.Load(name)
		if got != want {
			t.Errorf("%s started = %v, want %v", name, got, want)
		}
	}
}
