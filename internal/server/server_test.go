package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
)

// stubConn records whether the server started it, without any IRC.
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
	if err := StartNetworks(st, cr); err != nil {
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

// Serve answers clients with the token, serves the web UI, and returns
// once its context is done.
func TestServe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, Config{DB: filepath.Join(t.TempDir(), "t.db"), Token: "secret"})
	}()
	base := "http://" + ln.Addr().String()

	var resp *http.Response
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, err = http.Get(base + "/"); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("web UI: %v %v", resp, err)
	}
	resp.Body.Close()

	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	c, _, err := websocket.Dial(wctx, "ws"+strings.TrimPrefix(base, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	wsjson.Write(wctx, c, map[string]any{"op": "hello", "token": "secret"})
	var f struct{ Type string }
	for f.Type != "ready" {
		if err := wsjson.Read(wctx, c, &f); err != nil {
			t.Fatalf("waiting for ready: %v", err)
		}
	}
	c.CloseNow()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return after its context was done")
	}
}

func TestRunNeedsToken(t *testing.T) {
	if err := Run(context.Background(), Config{Listen: "127.0.0.1:0", DB: filepath.Join(t.TempDir(), "t.db")}); err == nil {
		t.Fatal("Run without a token should fail")
	}
}

// A database with no networks at all gets the default one; any row, even
// a removed network's, means the user has set things up, so nothing is
// added.
func TestSeedNetwork(t *testing.T) {
	def := store.NetworkSettings{Name: "libera", Addr: "irc.libera.chat:6697", TLS: true, Nick: "rcy"}
	open := func() *store.Store {
		st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	names := func(st *store.Store) string {
		all, _ := st.Networks()
		var out []string
		for _, n := range all {
			out = append(out, fmt.Sprintf("%s:%s:%s:%v:%v", n.Name, n.Addr, n.Nick, n.TLS, n.Enabled))
		}
		return strings.Join(out, " ")
	}

	st := open()
	if err := SeedNetwork(st, store.NetworkSettings{}, nil); err != nil || names(st) != "" {
		t.Fatalf("no default: %v %q", err, names(st))
	}
	if err := SeedNetwork(st, def, []string{"#yrc"}); err != nil {
		t.Fatal(err)
	}
	if aj, _ := st.Autojoin(1); strings.Join(aj, " ") != "#yrc" {
		t.Fatalf("autojoin = %v", aj)
	}
	if got := names(st); got != "libera:irc.libera.chat:6697:rcy:true:true" {
		t.Fatalf("seeded = %q", got)
	}
	other := def
	other.Name = "other"
	SeedNetwork(st, other, []string{"#other"}) // already has one: no change
	if got := names(st); !strings.HasPrefix(got, "libera:") || strings.Contains(got, "other") {
		t.Fatalf("second seed = %q", got)
	}

	st = open()
	id, _ := st.PutNetwork(store.NetworkSettings{Name: "mine", Addr: "m:1", Nick: "me", Enabled: true})
	st.RemoveNetwork(id)
	SeedNetwork(st, def, []string{"#yrc"})
	if got := names(st); strings.Contains(got, "libera") {
		t.Fatalf("seeded although a removed network exists: %q", got)
	}
}

// Serve adds the default network to a new database, connects to it and
// joins the default channels.
func TestServeConnectsDefault(t *testing.T) {
	irc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer irc.Close()
	// A minimal IRC server: no capabilities, welcome, then report the JOIN.
	joined := make(chan string, 1)
	go func() {
		c, err := irc.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "CAP LS"):
				fmt.Fprintf(c, ":srv CAP * LS :\r\n")
			case strings.HasPrefix(line, "USER"):
				fmt.Fprintf(c, ":srv 001 yrc0042 :Welcome\r\n")
			case strings.HasPrefix(line, "JOIN"):
				joined <- line
				return
			}
		}
	}()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ln, Config{DB: filepath.Join(t.TempDir(), "t.db"), Token: "secret",
			Default:         store.NetworkSettings{Name: "libera", Addr: irc.Addr().String(), Nick: "yrc0042"},
			DefaultChannels: []string{"#yrc"}})
	}()
	select {
	case line := <-joined:
		if line != "JOIN #yrc" {
			t.Fatalf("joined with %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the default network didn't connect and join #yrc")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve = %v", err)
	}
}
