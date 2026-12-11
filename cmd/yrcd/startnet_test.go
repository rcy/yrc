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
	"yrc/internal/irc"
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
		id, _, err := st.PutNetwork(s, false)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	put(store.NetworkSettings{Name: "added", Addr: "a:1", Nick: "me", Enabled: true, Source: "yrc"})
	put(store.NetworkSettings{Name: "paused", Addr: "p:1", Nick: "me", Enabled: false, Source: "yrc"})
	st.RemoveNetwork(put(store.NetworkSettings{Name: "gone", Addr: "g:1", Nick: "me", Enabled: true, Source: "yrc"}))
	put(store.NetworkSettings{Name: "oldcfg", Addr: "o:1", Nick: "me", Enabled: true, Source: "config"}) // since dropped from config
	// A config network the user disconnected earlier stays disconnected.
	st.SetNetworkEnabled(put(store.NetworkSettings{Name: "cfgoff", Addr: "c:1", Nick: "me", Enabled: true, Source: "config"}), false)

	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	ran := &sync.Map{}
	cr.SetConnector(func(s store.NetworkSettings) core.Connection { return &stubConn{name: s.Name, ran: ran} })
	err = startNetworks(st, cr, []irc.Config{
		{Name: "libera", Addr: "irc.libera.chat:6697", TLS: true, Nick: "me", Channels: []string{"#a"}},
		{Name: "cfgoff", Addr: "c:2", Nick: "me"},
	})
	if err != nil {
		t.Fatal(err)
	}

	snap, sub := cr.Attach()
	cr.Detach(sub)
	var loaded []string
	byName := map[string]core.Network{}
	for _, n := range snap.Networks {
		loaded = append(loaded, n.Name)
		byName[n.Name] = n
	}
	sort.Strings(loaded)
	if got := strings.Join(loaded, " "); got != "added cfgoff libera paused" {
		t.Fatalf("loaded networks = %q", got)
	}
	if !byName["libera"].Managed || !byName["cfgoff"].Managed || byName["added"].Managed {
		t.Errorf("managed flags wrong: %+v", byName)
	}
	if byName["cfgoff"].Addr != "c:2" {
		t.Errorf("config settings not refreshed: %+v", byName["cfgoff"])
	}
	// Run is started in a goroutine: give the expected ones time to start.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		_, a := ran.Load("libera")
		_, b := ran.Load("added")
		if a && b {
			break
		}
	}
	cr.Shutdown()
	for name, want := range map[string]bool{"libera": true, "added": true, "paused": false, "cfgoff": false} {
		_, got := ran.Load(name)
		if got != want {
			t.Errorf("%s started = %v, want %v", name, got, want)
		}
	}
}
