package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/irc"
	"github.com/rcy/yrc/internal/store"
)

// Twitch auth end to end: net add gets a token before connecting, net set
// with a new refresh token reconnects with a fresh one, and a refresh token
// Twitch rejects shows up as the network's last error.
func TestTwitchTokenRenewal(t *testing.T) {
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/validate" {
			// Access tokens a900 and up were issued without chat scopes.
			var n int
			fmt.Sscanf(strings.TrimPrefix(r.Header.Get("Authorization"), "OAuth "), "a%d", &n)
			if n >= 900 {
				w.Write([]byte(`{"login":"me","scopes":["user:read:email"]}`))
			} else {
				w.Write([]byte(`{"login":"me","scopes":["chat:read","chat:edit"]}`))
			}
			return
		}
		r.ParseForm()
		var n int
		if r.PostForm.Get("client_id") != "cid" {
			w.WriteHeader(400)
			w.Write([]byte(`{"status":400,"message":"invalid client"}`))
			return
		}
		if _, err := fmt.Sscanf(r.PostForm.Get("refresh_token"), "r%d", &n); err != nil {
			w.WriteHeader(400)
			w.Write([]byte(`{"status":400,"message":"Invalid refresh token"}`))
			return
		}
		fmt.Fprintf(w, `{"access_token":"a%d","refresh_token":"r%d","expires_in":14400}`, n, n+1)
	}))
	defer tokens.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	cr.SetTwitchURLs(tokens.URL+"/token", tokens.URL+"/validate")
	cr.SetConnector(func(s store.NetworkSettings) core.Connection {
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, Nick: s.Nick, Password: s.Password})
	})
	defer cr.Shutdown()

	fake := newFakeIRC(t)
	type result struct {
		n   core.Network
		err error
	}
	added := make(chan result, 1)
	go func() {
		n, err := cr.NetAdd(store.NetworkSettings{Name: "twitch", Addr: fake.ln.Addr().String(), Nick: "me",
			Twitch: store.TwitchAuth{ClientID: "cid", ClientSecret: "sec", RefreshToken: "r1"}})
		added <- result{n, err}
	}()
	fake.accept()
	if l := fake.expect("PASS "); l != "PASS oauth:a1" {
		t.Fatalf("first login: %q", l)
	}
	fake.expect("CAP REQ twitch.tv/membership") // so Twitch lists other members
	fake.handshake("me")
	res := <-added
	if res.err != nil || !res.n.TwitchAuth || res.n.TokenExpires == 0 {
		t.Fatalf("net add = %+v, %v", res.n, res.err)
	}
	id := res.n.ID
	stored := func() store.NetworkSettings {
		nets, _ := st.Networks()
		for _, s := range nets {
			if s.ID == id {
				return s
			}
		}
		return store.NetworkSettings{}
	}
	if s := stored(); s.Password != "oauth:a1" || s.Twitch.RefreshToken != "r2" || s.Twitch.ClientSecret != "sec" {
		t.Fatalf("stored after add = %+v", s)
	}

	// A new refresh token: reconnect with a token from it.
	r10 := "r10"
	if _, err := cr.NetSet(id, core.NetChange{TwitchRefreshToken: &r10}); err != nil {
		t.Fatal(err)
	}
	fake.expect("QUIT")
	fake.accept()
	if l := fake.expect("PASS "); l != "PASS oauth:a10" {
		t.Fatalf("after net set: %q", l)
	}
	fake.handshake("me")
	waitFor(t, func() bool { return network(cr, id).Status == "connected" })

	// A refresh token Twitch rejects: no connection attempt, and the reason
	// is the network's last error.
	bad := "revoked"
	if _, err := cr.NetSet(id, core.NetChange{TwitchRefreshToken: &bad}); err != nil {
		t.Fatal(err)
	}
	fake.expect("QUIT")
	waitFor(t, func() bool { return strings.Contains(network(cr, id).LastError, "Invalid refresh token") })
	if s := stored(); s.Password != "oauth:a10" || s.Twitch.RefreshToken != "revoked" {
		t.Fatalf("stored after a rejected refresh = %+v", s)
	}

	// A token without chat scopes: said plainly, and no login attempt.
	r900 := "r900"
	if _, err := cr.NetSet(id, core.NetChange{TwitchRefreshToken: &r900}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return strings.Contains(network(cr, id).LastError, "lacks the chat:read and chat:edit scope")
	})
	if s := stored(); s.Twitch.RefreshToken != "r901" { // the replaced refresh token is kept
		t.Fatalf("stored after a scopeless token = %+v", s)
	}

	// net add whose token can't chat: Twitch replaced the refresh token,
	// so the network is kept, disconnected, with the new one.
	_, err = cr.NetAdd(store.NetworkSettings{Name: "twitch2", Addr: fake.ln.Addr().String(), Nick: "me",
		Twitch: store.TwitchAuth{ClientID: "cid", RefreshToken: "r950"}})
	if err == nil || !strings.Contains(err.Error(), "kept, disconnected") || !strings.Contains(err.Error(), "chat:read") {
		t.Fatalf("net add with a scopeless token: %v", err)
	}
	var kept store.NetworkSettings
	nets, _ := st.Networks()
	for _, s := range nets {
		if s.Name == "twitch2" {
			kept = s
		}
	}
	if kept.Removed || kept.Enabled || kept.Twitch.RefreshToken != "r951" {
		t.Fatalf("kept = %+v", kept)
	}
	if n := network(cr, kept.ID); n.Name != "twitch2" || n.Enabled || n.Status != "disconnected" {
		t.Fatalf("kept network = %+v", n)
	}
}

func network(cr *core.Core, id int64) core.Network {
	snap, sub := cr.Attach()
	cr.Detach(sub)
	for _, n := range snap.Networks {
		if n.ID == id {
			return n
		}
	}
	return core.Network{}
}
