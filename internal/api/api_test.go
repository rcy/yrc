package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"yrc/internal/api"
	"yrc/internal/core"
	"yrc/internal/hub"
	"yrc/internal/irc"
	"yrc/internal/store"
)

// fakeIRC is a minimal scripted IRC server for one client connection.
type fakeIRC struct {
	t     *testing.T
	ln    net.Listener
	conn  net.Conn
	lines chan string
}

func newFakeIRC(t *testing.T) *fakeIRC {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return &fakeIRC{t: t, ln: ln, lines: make(chan string, 100)}
}

func (f *fakeIRC) accept() {
	c, err := f.ln.Accept()
	if err != nil {
		f.t.Fatal(err)
	}
	f.conn = c
	f.t.Cleanup(func() { c.Close() })
	go func() {
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			f.lines <- sc.Text()
		}
		close(f.lines)
	}()
}

func (f *fakeIRC) send(format string, args ...any) {
	fmt.Fprintf(f.conn, format+"\r\n", args...)
}

// expect waits for a line from the client starting with prefix.
func (f *fakeIRC) expect(prefix string) string {
	f.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-f.lines:
			if !ok {
				f.t.Fatalf("connection closed waiting for %q", prefix)
			}
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-timeout:
			f.t.Fatalf("timed out waiting for %q", prefix)
		}
	}
}

// register completes the handshake, ACKing only echo-message.
func (f *fakeIRC) register() {
	f.t.Helper()
	f.accept()
	f.expect("USER ")
	f.send(":srv CAP * LS :echo-message")
	f.send(":srv CAP * ACK :echo-message")
	f.send(":srv CAP * NAK :server-time")
	f.send(":srv CAP * NAK :message-tags")
	f.send(":srv CAP * NAK :multi-prefix")
	f.expect("CAP END")
	f.send(":srv 001 me :Welcome")
	f.send(":srv 005 me CHANTYPES=# PREFIX=(ov)@+ CASEMAPPING=rfc1459 :are supported")
}

type frame struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

type client struct {
	t *testing.T
	c *websocket.Conn
}

func dial(t *testing.T, url string, hello map[string]any) *client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if err := wsjson.Write(ctx, c, hello); err != nil {
		t.Fatal(err)
	}
	return &client{t: t, c: c}
}

func (cl *client) read() frame {
	cl.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var f frame
	if err := wsjson.Read(ctx, cl.c, &f); err != nil {
		cl.t.Fatalf("read: %v", err)
	}
	return f
}

// until reads frames until match returns true, returning the matching frame
// and all frames read (including it).
func (cl *client) until(match func(frame) bool) (frame, []frame) {
	cl.t.Helper()
	var seen []frame
	for {
		f := cl.read()
		seen = append(seen, f)
		if match(f) {
			return f, seen
		}
	}
}

func isEvent(kind, text string) func(frame) bool {
	return func(f frame) bool {
		if f.Type != "event" {
			return false
		}
		var ev store.Event
		json.Unmarshal(f.Data, &ev)
		return ev.Kind == kind && ev.Text == text
	}
}

func events(frames []frame) []store.Event {
	var out []store.Event
	for _, f := range frames {
		if f.Type == "event" {
			var ev store.Event
			json.Unmarshal(f.Data, &ev)
			out = append(out, ev)
		}
	}
	return out
}

func TestEndToEndResume(t *testing.T) {
	fake := newFakeIRC(t)

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	net := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me", Channels: []string{"#chan"}})
	h, err := cr.AddNetwork("test", "me", net)
	if err != nil {
		t.Fatal(err)
	}
	net.Attach(h)
	go net.Run()
	defer net.Close()

	srv := httptest.NewServer(&api.Server{Core: cr, Token: "secret"})
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Bad token is rejected.
	bad := dial(t, wsURL, map[string]any{"op": "hello", "token": "nope"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, err = bad.c.Read(ctx)
	cancel()
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("bad token: got %v, want policy violation close", err)
	}

	// Client attaches before IRC is even up, then watches everything arrive live.
	cl := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	if f := cl.read(); f.Type != "snapshot" {
		t.Fatalf("first frame = %s, want snapshot", f.Type)
	}
	if f := cl.read(); f.Type != "ready" {
		t.Fatalf("second frame = %s, want ready", f.Type)
	}

	fake.register()
	fake.expect("JOIN #chan")
	fake.send(":me!u@h JOIN #chan")
	fake.send(":srv 332 me #chan :the topic")
	fake.send(":srv 353 me = #chan :me @alice +bob")
	fake.send(":srv 366 me #chan :End of NAMES")
	fake.send(":alice!a@h PRIVMSG #chan :hello 1")

	f, _ := cl.until(isEvent("privmsg", "hello 1"))
	var hello store.Event
	json.Unmarshal(f.Data, &hello)
	chanID := hello.BufferID

	// Sending goes out to IRC, and comes back as an event via echo-message.
	wsjson.Write(context.Background(), cl.c, map[string]any{"op": "send", "id": "1", "buffer": chanID, "text": "hi there"})
	fake.expect("PRIVMSG #chan :hi there")
	fake.send(":me!u@h PRIVMSG #chan :hi there")
	f, _ = cl.until(isEvent("privmsg", "hi there"))
	var mine store.Event
	json.Unmarshal(f.Data, &mine)
	if !mine.Self || mine.Nick != "me" {
		t.Fatalf("echoed message: self=%v nick=%q", mine.Self, mine.Nick)
	}
	lastSeen := mine.ID

	// Client goes away; things happen while it's gone.
	cl.c.Close(websocket.StatusNormalClosure, "")
	fake.send(":alice!a@h PRIVMSG #chan :missed 1")
	fake.send(":bob!b@h QUIT :bye")
	fake.send(":alice!a@h PRIVMSG #chan :missed 2")
	waitFor(t, func() bool {
		evs, _ := st.History(chanID, 0, 10)
		return len(evs) > 0 && evs[len(evs)-1].Text == "missed 2"
	})

	// Resume from the cursor: exactly the missed events, in order.
	cl2 := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret", "since": lastSeen})
	snapF := cl2.read()
	if snapF.Type != "snapshot" {
		t.Fatalf("first frame = %s, want snapshot", snapF.Type)
	}
	_, frames := cl2.until(func(f frame) bool { return f.Type == "ready" })
	got := events(frames)
	var summary []string
	for _, ev := range got {
		summary = append(summary, ev.Kind+":"+ev.Nick+":"+ev.Text)
	}
	want := []string{"privmsg:alice:missed 1", "quit:bob:bye", "privmsg:alice:missed 2"}
	if strings.Join(summary, "|") != strings.Join(want, "|") {
		t.Fatalf("replay = %v, want %v", summary, want)
	}

	// Snapshot reflects current state: topic set, bob gone, alice still op.
	var snap core.Snapshot
	json.Unmarshal(snapF.Data, &snap)
	var ch *core.BufferView
	for i := range snap.Buffers {
		if snap.Buffers[i].ID == chanID {
			ch = &snap.Buffers[i]
		}
	}
	if ch == nil || !ch.Joined || ch.Topic != "the topic" {
		t.Fatalf("channel in snapshot = %+v", ch)
	}
	members := map[string]string{}
	for _, m := range ch.Members {
		members[m.Nick] = m.Prefix
	}
	if len(members) != 2 || members["alice"] != "@" || members["me"] != "" {
		t.Fatalf("members = %v", members)
	}

	// Mode change updates prefixes live.
	fake.send(":alice!a@h MODE #chan +v-o me alice")
	_, frames = cl2.until(isEvent("mode", "+v-o me alice"))
	var updates []string
	for _, f := range frames {
		if f.Type == "member" {
			var m map[string]string
			json.Unmarshal(f.Data, &m)
			updates = append(updates, m["nick"]+"="+m["prefix"])
		}
	}
	if strings.Join(updates, ",") != "me=+,alice=" {
		t.Fatalf("member updates = %v", updates)
	}

	// History paging and search.
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "history", "id": "h", "buffer": chanID, "before": lastSeen, "limit": 1})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "h" })
	var hist []store.Event
	json.Unmarshal(f.Data, &hist)
	if len(hist) != 1 || hist[0].Text != "hello 1" {
		t.Fatalf("history = %+v", hist)
	}
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "search", "id": "s", "query": "missed"})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "s" })
	var found []store.Event
	json.Unmarshal(f.Data, &found)
	if len(found) != 2 || found[0].Text != "missed 2" {
		t.Fatalf("search = %+v", found)
	}

	// Read markers sync and never move backwards.
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "mark_read", "id": "m1", "buffer": chanID, "event_id": lastSeen})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "read_marker" })
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "mark_read", "id": "m2", "buffer": chanID, "event_id": 1})
	cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "m2" })
	markers, _ := st.ReadMarkers()
	if markers[chanID] != lastSeen {
		t.Fatalf("read marker = %d, want %d", markers[chanID], lastSeen)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A channel joined through the API is rejoined after yrcd restarts, and one
// parted through the API is not.
func TestRuntimeJoinSurvivesRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	start := func(fake *fakeIRC) (*core.Core, *irc.Network, *store.Store) {
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		cr, err := core.New(st, hub.New())
		if err != nil {
			t.Fatal(err)
		}
		n := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me", Channels: []string{"#config"}})
		h, err := cr.AddNetwork("test", "me", n)
		if err != nil {
			t.Fatal(err)
		}
		n.Attach(h)
		go n.Run()
		return cr, n, st
	}

	fake := newFakeIRC(t)
	cr, n, st := start(fake)
	fake.register()
	fake.expect("JOIN #config")
	if _, err := cr.Join(1, "#runtime"); err != nil {
		t.Fatal(err)
	}
	if _, err := cr.Join(1, "#gone"); err != nil {
		t.Fatal(err)
	}
	fake.expect("JOIN #gone")
	fake.send(":me!u@h JOIN #gone")
	var gone int64
	waitFor(t, func() bool {
		snap, sub := cr.Attach()
		cr.Detach(sub)
		for _, b := range snap.Buffers {
			if b.Name == "#gone" && b.Joined {
				gone = b.ID
			}
		}
		return gone != 0
	})
	if err := cr.Part(gone, "bye now"); err != nil {
		t.Fatal(err)
	}
	if l := fake.expect("PART #gone"); l != "PART #gone :bye now" {
		t.Fatalf("part line = %q", l)
	}
	n.Close()
	st.Close()

	// "Restart" against a fresh server: rejoins config + runtime, not parted.
	fake2 := newFakeIRC(t)
	_, n2, st2 := start(fake2)
	defer st2.Close()
	defer n2.Close()
	fake2.register()
	var joins []string
	for len(joins) < 2 {
		joins = append(joins, fake2.expect("JOIN "))
	}
	if joins[0] != "JOIN #config" || joins[1] != "JOIN #runtime" {
		t.Fatalf("joins after restart = %v", joins)
	}
	// Everything the client sends before answering this PING must not be a JOIN.
	fake2.send(":srv PING :check")
	for {
		l := fake2.expect("")
		if strings.HasPrefix(l, "JOIN ") {
			t.Fatalf("unexpected %q after restart", l)
		}
		if strings.HasPrefix(l, "PONG") {
			break
		}
	}
}

// join creates the buffer immediately; a refused join explains itself in that
// buffer; open creates a query buffer without sending anything to IRC.
func TestJoinAndOpen(t *testing.T) {
	fake := newFakeIRC(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	n := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me"})
	h, err := cr.AddNetwork("test", "me", n)
	if err != nil {
		t.Fatal(err)
	}
	n.Attach(h)
	go n.Run()
	defer n.Close()
	fake.register()
	waitFor(t, func() bool {
		snap, sub := cr.Attach()
		cr.Detach(sub)
		return snap.Networks[0].Status == "connected"
	})

	b, err := cr.Join(1, "#locked")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID == 0 || b.Name != "#locked" || b.Kind != "channel" || b.Joined {
		t.Fatalf("join returned %+v", b)
	}
	fake.expect("JOIN #locked")
	fake.send(":srv 473 me #locked :Cannot join channel (+i)")
	waitFor(t, func() bool {
		evs, _ := st.History(b.ID, 0, 10)
		return len(evs) == 1 && evs[0].Kind == "error" && strings.Contains(evs[0].Text, "+i")
	})

	if _, err := cr.Join(1, "nochan"); err == nil {
		t.Fatal("join of a non-channel name should fail")
	}

	q, err := cr.Open(1, "Bob")
	if err != nil {
		t.Fatal(err)
	}
	if q.ID == 0 || q.Kind != "query" || q.Name != "Bob" {
		t.Fatalf("open returned %+v", q)
	}
	again, _ := cr.Open(1, "bob") // casefolded: same buffer
	if again.ID != q.ID {
		t.Fatalf("open bob = %d, want %d", again.ID, q.ID)
	}
	for _, bad := range []string{"", "#chan", "a b", "*"} {
		if _, err := cr.Open(1, bad); err == nil {
			t.Errorf("open(%q) should fail", bad)
		}
	}
}
