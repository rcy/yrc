package core

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
)

// handleConn is a Connection that only keeps its handle.
type handleConn struct{ h *NetHandle }

func (c *handleConn) Privmsg(string, string) error { return nil }
func (c *handleConn) Action(string, string) error  { return nil }
func (c *handleConn) Join(string) error            { return nil }
func (c *handleConn) Part(string, string) error    { return nil }
func (c *handleConn) Raw(string) error             { return nil }
func (c *handleConn) HasEcho() bool                { return true }
func (c *handleConn) Attach(h *NetHandle)          { c.h = h }
func (c *handleConn) Run()                         {}
func (c *handleConn) Close()                       {}

func TestLoginPassword(t *testing.T) {
	// A fake token endpoint: refresh token rN gets access token aN and
	// rotates to r(N+1); "bad" is rejected.
	var calls atomic.Int32
	var lastRefresh atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/validate" {
			w.Write([]byte(`{"login":"me","scopes":["chat:edit","chat:read"]}`))
			return
		}
		calls.Add(1)
		r.ParseForm()
		rt := r.PostForm.Get("refresh_token")
		lastRefresh.Store(rt)
		var n int
		if _, err := fmt.Sscanf(rt, "r%d", &n); err != nil {
			w.WriteHeader(400)
			w.Write([]byte(`{"status":400,"message":"Invalid refresh token"}`))
			return
		}
		fmt.Fprintf(w, `{"access_token":"a%d","refresh_token":"r%d","expires_in":14400}`, n, n+1)
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	c, err := New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	c.SetTwitchURLs(srv.URL+"/token", srv.URL+"/validate")
	conns := map[string]*handleConn{}
	c.SetConnector(func(s store.NetworkSettings) Connection {
		conns[s.Name] = &handleConn{}
		return conns[s.Name]
	})
	add := func(s store.NetworkSettings) (*NetHandle, *netState) {
		t.Helper()
		id, err := st.PutNetwork(s)
		if err != nil {
			t.Fatal(err)
		}
		s.ID = id
		if err := c.StartNetwork(s); err != nil {
			t.Fatal(err)
		}
		return conns[s.Name].h, c.nets[id]
	}
	login := func(h *NetHandle) string {
		t.Helper()
		pw, err := h.LoginPassword(context.Background())
		if err != nil {
			t.Fatalf("LoginPassword: %v", err)
		}
		return pw
	}

	// Without Twitch auth: the password as is, no refresh.
	h, _ := add(store.NetworkSettings{Name: "plain", Addr: "a:1", Nick: "me", Password: "pw"})
	if pw := login(h); pw != "pw" || calls.Load() != 0 {
		t.Fatalf("plain = %q, %d calls", pw, calls.Load())
	}

	// Unknown expiry: refresh first, and save what Twitch returned.
	h, n := add(store.NetworkSettings{Name: "tw", Addr: "t:1", Nick: "me",
		Twitch: store.TwitchAuth{ClientID: "cid", RefreshToken: "r1"}})
	if pw := login(h); pw != "oauth:a1" || calls.Load() != 1 {
		t.Fatalf("first = %q, %d calls", pw, calls.Load())
	}
	saved := func() store.NetworkSettings {
		all, _ := st.Networks()
		for _, s := range all {
			if s.Name == "tw" {
				return s
			}
		}
		return store.NetworkSettings{}
	}
	s := saved()
	if s.Password != "oauth:a1" || s.Twitch.RefreshToken != "r2" || s.Twitch.ClientID != "cid" ||
		s.Twitch.Expires < time.Now().Add(3*time.Hour).UnixMilli() || n.TokenExpires != s.Twitch.Expires {
		t.Fatalf("saved = %+v (network expires %d)", s, n.TokenExpires)
	}

	// Still valid: no refresh.
	if pw := login(h); pw != "oauth:a1" || calls.Load() != 1 {
		t.Fatalf("valid = %q, %d calls", pw, calls.Load())
	}

	// A rejected login refreshes, but not again right after a refresh.
	n.loginFailed = true
	if pw := login(h); pw != "oauth:a1" || calls.Load() != 1 {
		t.Fatalf("rejected right after a refresh = %q, %d calls", pw, calls.Load())
	}
	n.lastRefresh = time.Now().Add(-refreshEvery)
	if pw := login(h); pw != "oauth:a2" || calls.Load() != 2 || lastRefresh.Load() != "r2" || n.loginFailed {
		t.Fatalf("rejected = %q, %d calls with %v", pw, calls.Load(), lastRefresh.Load())
	}

	// About to expire: refresh.
	n.lastRefresh = time.Now().Add(-refreshEvery)
	n.settings.Twitch.Expires = time.Now().Add(refreshEarly / 2).UnixMilli()
	if pw := login(h); pw != "oauth:a3" || calls.Load() != 3 {
		t.Fatalf("expiring = %q, %d calls", pw, calls.Load())
	}

	// A refresh token Twitch rejects: an error (also in the server
	// buffer), and no retry until refreshEvery has passed.
	h, n = add(store.NetworkSettings{Name: "bad", Addr: "b:1", Nick: "me",
		Twitch: store.TwitchAuth{ClientID: "cid", RefreshToken: "nope"}})
	before := calls.Load()
	for i := range 2 {
		if _, err := h.LoginPassword(context.Background()); err == nil || !strings.Contains(err.Error(), "Invalid refresh token") {
			t.Fatalf("try %d: err = %v", i, err)
		}
	}
	if calls.Load() != before+1 {
		t.Fatalf("%d refresh calls for a bad token, want 1", calls.Load()-before)
	}
	evs, _ := st.History(n.buffers["*"].ID, 0, 10)
	if len(evs) == 0 || !strings.Contains(evs[len(evs)-1].Text, "couldn't renew the Twitch token") {
		t.Fatalf("server buffer = %+v", evs)
	}

	// Removing Twitch auth with net set keeps the current password.
	empty := ""
	if _, err := c.NetSet(saved().ID, NetChange{TwitchClientID: &empty}); err != nil {
		t.Fatal(err)
	}
	if s := saved(); s.Twitch.Enabled() || s.Password != "oauth:a3" {
		t.Fatalf("after --no-twitch-auth = %+v", s)
	}
}

// A connection that ends before registering, after the server spoke,
// counts as a rejected login; a network failure doesn't.
func TestLoginFailed(t *testing.T) {
	n := &netState{Network: Network{Enabled: true}}
	n.said = "Login authentication failed"
	n.connectionEnded()
	if !n.loginFailed {
		t.Fatal("rejected login not noticed")
	}
	n.connErr = "connection refused"
	n.connectionEnded()
	if n.loginFailed {
		t.Fatal("a network failure isn't a rejected login")
	}
	n.said, n.wasConnected = "Closing Link", true
	n.connectionEnded()
	if n.loginFailed {
		t.Fatal("losing a registered connection isn't a rejected login")
	}
}
