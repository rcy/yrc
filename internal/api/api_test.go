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

	"github.com/rcy/yrc/internal/api"
	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/irc"
	"github.com/rcy/yrc/internal/store"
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
	lines := make(chan string, 100) // fresh per connection, so a reconnect works
	f.lines = lines
	go func() {
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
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
	f.handshake("me")
}

// handshake finishes registering an accepted connection as nick.
func (f *fakeIRC) handshake(nick string) {
	f.t.Helper()
	f.expect("USER ")
	f.send(":srv CAP * LS :echo-message")
	f.send(":srv CAP * ACK :echo-message")
	f.send(":srv CAP * NAK :server-time")
	f.send(":srv CAP * NAK :message-tags")
	f.send(":srv CAP * NAK :multi-prefix")
	f.send(":srv CAP * NAK :twitch.tv/membership")
	f.expect("CAP END")
	f.send(":srv 001 %s :Welcome", nick)
	f.send(":srv 005 %s CHANTYPES=# PREFIX=(ov)@+ CASEMAPPING=rfc1459 :are supported", nick)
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
	rememberChannels(t, st, "test", "#chan")
	net := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me"})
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

	// A client's liveness check.
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "ping", "id": "p"})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "p" })
	if string(f.Data) != `"pong"` || f.Error != "" {
		t.Fatalf("ping reply = %+v", f)
	}

	// History paging and search.
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "history", "id": "h", "buffer": chanID, "before": lastSeen, "limit": 1})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "h" })
	var hist []store.Event
	json.Unmarshal(f.Data, &hist)
	if len(hist) != 1 || hist[0].Text != "hello 1" {
		t.Fatalf("history = %+v", hist)
	}
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "history", "id": "hs", "buffer": chanID, "since_time": 1, "limit": 100})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "hs" })
	var since []store.Event
	json.Unmarshal(f.Data, &since)
	foundMissed2 := false
	for _, ev := range since {
		if ev.Text == "missed 2" {
			foundMissed2 = true
		}
	}
	if !foundMissed2 {
		t.Fatalf("history since 1 = %+v, want missed 2", since)
	}
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "history", "id": "hs2", "buffer": chanID, "since_time": time.Now().Add(time.Hour).UnixMilli(), "limit": 100})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "hs2" })
	var none []store.Event
	json.Unmarshal(f.Data, &none)
	if len(none) != 0 {
		t.Fatalf("history since future = %+v, want none", none)
	}
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "search", "id": "s", "query": "missed"})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "s" })
	var found []store.Event
	json.Unmarshal(f.Data, &found)
	if len(found) != 2 || found[0].Text != "missed 1" || found[1].Text != "missed 2" {
		t.Fatalf("search = %+v", found) // oldest first
	}
	// Scoped to the channel, and paged back with before.
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "search", "id": "s2", "query": "MISS", "buffer": chanID, "before": found[1].ID})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "s2" })
	var scoped []store.Event
	json.Unmarshal(f.Data, &scoped)
	if len(scoped) != 1 || scoped[0].Text != "missed 1" {
		t.Fatalf("scoped search = %+v", scoped)
	}
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "search", "id": "s3", "query": "missed", "buffer": 99999})
	f, _ = cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "s3" })
	if f.Error == "" {
		t.Fatalf("search in a missing buffer: %+v", f)
	}

	// Our own "hi there" already moved the marker to lastSeen. Reading up to
	// "missed 2" advances it and clears the unread count; it never moves back.
	latest := found[1].ID
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "mark_read", "id": "m1", "buffer": chanID, "event_id": latest})
	cl2.until(isUnread(chanID, 0, 0))
	wsjson.Write(context.Background(), cl2.c, map[string]any{"op": "mark_read", "id": "m2", "buffer": chanID, "event_id": 1})
	cl2.until(func(f frame) bool { return f.Type == "reply" && f.ID == "m2" })
	markers, _ := st.ReadMarkers()
	if markers[chanID] != latest {
		t.Fatalf("read marker = %d, want %d", markers[chanID], latest)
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
		n := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me"})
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

	// "Restart" against a fresh server: rejoins the joined channel, not the parted one.
	fake2 := newFakeIRC(t)
	_, n2, st2 := start(fake2)
	defer st2.Close()
	defer n2.Close()
	fake2.register()
	if l := fake2.expect("JOIN "); l != "JOIN #runtime" {
		t.Fatalf("join after restart = %q", l)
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
		return len(evs) == 1 && evs[0].Kind == "error" && evs[0].Text == "Cannot join channel (+i)"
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

// rememberChannels saves channels for a network to join when it connects,
// as joining them through yrc would have.
func rememberChannels(t *testing.T, st *store.Store, network string, channels ...string) {
	t.Helper()
	id, err := st.EnsureNetwork(network)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range channels {
		if err := st.SetAutojoin(id, strings.ToLower(ch), ch, true); err != nil {
			t.Fatal(err)
		}
	}
}

// startDaemon wires store, core, one network and the API server together.
func startDaemon(t *testing.T, dbPath string, fake *fakeIRC, channels ...string) (*core.Core, *store.Store, string, func()) {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	rememberChannels(t, st, "test", channels...)
	n := irc.New(irc.Config{Name: "test", Addr: fake.ln.Addr().String(), Nick: "me"})
	h, err := cr.AddNetwork("test", "me", n)
	if err != nil {
		t.Fatal(err)
	}
	n.Attach(h)
	go n.Run()
	srv := httptest.NewServer(&api.Server{Core: cr, Token: "secret"})
	stop := func() { srv.Close(); n.Close(); st.Close() }
	return cr, st, "ws" + strings.TrimPrefix(srv.URL, "http"), stop
}

type unreadPatch struct {
	Buffer     int64 `json:"buffer"`
	Unread     int   `json:"unread"`
	Highlights int   `json:"highlights"`
}

func isUnread(buf int64, unread, highlights int) func(frame) bool {
	return func(f frame) bool {
		if f.Type != "unread" {
			return false
		}
		var u unreadPatch
		json.Unmarshal(f.Data, &u)
		return u.Buffer == buf && u.Unread == unread && u.Highlights == highlights
	}
}

func TestUnreadTracking(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	fake := newFakeIRC(t)
	_, _, wsURL, stop := startDaemon(t, dbPath, fake, "#c")

	a := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	b := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	a.until(func(f frame) bool { return f.Type == "ready" })
	b.until(func(f frame) bool { return f.Type == "ready" })

	fake.register()
	fake.expect("JOIN #c")
	fake.send(":me!u@h JOIN #c")
	fake.send(":alice!a@h PRIVMSG #c :hello all")
	f, _ := a.until(isEvent("privmsg", "hello all"))
	var first store.Event
	json.Unmarshal(f.Data, &first)
	ch := first.BufferID
	a.until(isUnread(ch, 1, 0))

	fake.send(":bob!b@h JOIN #c")                // not a message: no change
	fake.send(":alice!a@h PRIVMSG #c :me: ping") // mentions our nick
	f, _ = a.until(isEvent("privmsg", "me: ping"))
	var mention store.Event
	json.Unmarshal(f.Data, &mention)
	if !mention.Highlight {
		t.Fatal("mention not flagged as highlight")
	}
	a.until(isUnread(ch, 2, 1))
	fake.send(":alice!a@h PRIVMSG #c :meeting at 3") // "me" inside a word: not a mention
	a.until(isUnread(ch, 3, 1))

	fake.send(":carol!c@h PRIVMSG me :psst") // private message: always a highlight
	f, _ = a.until(isEvent("privmsg", "psst"))
	var pm store.Event
	json.Unmarshal(f.Data, &pm)
	a.until(isUnread(pm.BufferID, 1, 1))

	// The unread op lists the unread messages themselves (not the join).
	wsjson.Write(context.Background(), a.c, map[string]any{"op": "unread", "id": "u", "buffer": ch})
	f, _ = a.until(func(f frame) bool { return f.Type == "reply" && f.ID == "u" })
	var unreadEvs []store.Event
	json.Unmarshal(f.Data, &unreadEvs)
	var texts []string
	for _, ev := range unreadEvs {
		texts = append(texts, ev.Text)
	}
	if strings.Join(texts, "|") != "hello all|me: ping|meeting at 3" {
		t.Fatalf("unread op = %v", texts)
	}

	// Client a reads up to the first message; b sees the counts drop too.
	wsjson.Write(context.Background(), a.c, map[string]any{"op": "mark_read", "id": "m", "buffer": ch, "event_id": first.ID})
	b.until(isUnread(ch, 2, 1))

	// Speaking in the channel marks everything before it read.
	wsjson.Write(context.Background(), a.c, map[string]any{"op": "send", "id": "s", "buffer": ch, "text": "on it"})
	fake.expect("PRIVMSG #c :on it")
	fake.send(":me!u@h PRIVMSG #c :on it")
	b.until(isUnread(ch, 0, 0))

	// Counts survive a restart and arrive in the snapshot.
	stop()
	fake2 := newFakeIRC(t)
	_, _, wsURL2, stop2 := startDaemon(t, dbPath, fake2, "#c")
	defer stop2()
	c := dial(t, wsURL2, map[string]any{"op": "hello", "token": "secret"})
	snapF := c.read()
	var snap core.Snapshot
	json.Unmarshal(snapF.Data, &snap)
	counts := map[int64][2]int{}
	for _, bv := range snap.Buffers {
		counts[bv.ID] = [2]int{bv.Unread, bv.Highlights}
	}
	if counts[ch] != [2]int{0, 0} || counts[pm.BufferID] != [2]int{1, 1} {
		t.Fatalf("counts after restart: channel %v, private %v", counts[ch], counts[pm.BufferID])
	}
}

// List unreads up to a cursor, let messages arrive while "processing", then
// mark up to the cursor: the late messages must stay unread.
func TestMarkReadUpToCursor(t *testing.T) {
	fake := newFakeIRC(t)
	_, _, wsURL, stop := startDaemon(t, filepath.Join(t.TempDir(), "test.db"), fake)
	defer stop()
	cl := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	cl.until(func(f frame) bool { return f.Type == "ready" })
	fake.register()

	ids := map[string]store.Event{}
	say := func(target, text string) {
		fake.send(":alice!a@h PRIVMSG %s :%s", target, text)
		f, _ := cl.until(isEvent("privmsg", text))
		var ev store.Event
		json.Unmarshal(f.Data, &ev)
		ids[text] = ev
	}
	// Patches and replies can arrive in either order, so remember frames
	// read while waiting for a reply and let waitUnread check them too.
	var pending []frame
	reply := func(id string, req map[string]any) frame {
		req["id"] = id
		wsjson.Write(context.Background(), cl.c, req)
		f, seen := cl.until(func(f frame) bool { return f.Type == "reply" && f.ID == id })
		pending = append(pending, seen...)
		if f.Error != "" {
			t.Fatalf("%s: %s", id, f.Error)
		}
		return f
	}
	waitUnread := func(buf int64, unread, highlights int) {
		t.Helper()
		match := isUnread(buf, unread, highlights)
		for _, f := range pending {
			if match(f) {
				pending = nil
				return
			}
		}
		pending = nil
		cl.until(match)
	}

	say("me", "early 1") // private chats, so no channel join is needed
	say("me", "early 2")
	cursor := ids["early 2"].ID // what a client sees when it connects
	say("me", "late")           // arrives while the client is processing

	f := reply("u", map[string]any{"op": "unread", "buffer": ids["late"].BufferID, "upto": cursor})
	var evs []store.Event
	json.Unmarshal(f.Data, &evs)
	if len(evs) != 2 || evs[1].Text != "early 2" {
		t.Fatalf("unread upto cursor = %+v", evs)
	}

	f = reply("m", map[string]any{"op": "mark_all_read", "upto": cursor})
	var used int64
	json.Unmarshal(f.Data, &used)
	if used != cursor {
		t.Fatalf("mark_all_read used %d, want %d", used, cursor)
	}
	waitUnread(ids["late"].BufferID, 1, 1) // only "late" remains

	// A cursor beyond the newest message is capped: future messages aren't pre-marked.
	f = reply("m2", map[string]any{"op": "mark_all_read", "upto": 1 << 40})
	json.Unmarshal(f.Data, &used)
	if used != ids["late"].ID {
		t.Fatalf("capped mark used %d, want newest %d", used, ids["late"].ID)
	}
	waitUnread(ids["late"].BufferID, 0, 0)
	say("me", "future")
	cl.until(isUnread(ids["future"].BufferID, 1, 1))
}

func isNetwork(name, status string, enabled bool) func(frame) bool {
	return func(f frame) bool {
		var n core.Network
		return f.Type == "network" && json.Unmarshal(f.Data, &n) == nil &&
			n.Name == name && n.Status == status && n.Enabled == enabled
	}
}

// Networks can be added, disconnected, reconnected and removed at runtime.
func TestNetworkLifecycle(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	cr.SetConnector(func(s store.NetworkSettings) core.Connection {
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, Nick: s.Nick, Password: s.Password})
	})
	defer cr.Shutdown()
	srv := httptest.NewServer(&api.Server{Core: cr, Token: "secret"})
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cl := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	cl.until(func(f frame) bool { return f.Type == "ready" })

	// Updates and replies can arrive in either order: keep what call reads
	// past, and let wait check that first.
	var pending []frame
	call := func(id string, req map[string]any) frame {
		req["id"] = id
		wsjson.Write(context.Background(), cl.c, req)
		f, seen := cl.until(func(f frame) bool { return f.Type == "reply" && f.ID == id })
		pending = append(pending, seen...)
		return f
	}
	wait := func(match func(frame) bool) {
		t.Helper()
		for i, f := range pending {
			if match(f) {
				pending = pending[i+1:]
				return
			}
		}
		pending = nil
		cl.until(match)
	}

	// net_add replies only once the server has accepted us, so the fake
	// server registers the client while the request is waiting.
	addAndRegister := func(id string, fake *fakeIRC, name string) frame {
		done := make(chan frame, 1)
		go func() {
			done <- call(id, map[string]any{"op": "net_add", "name": name, "addr": fake.ln.Addr().String(), "nick": "me"})
		}()
		fake.register()
		return <-done
	}
	fake := newFakeIRC(t)
	f := addAndRegister("add", fake, "oftc")
	var added core.Network
	json.Unmarshal(f.Data, &added)
	if f.Error != "" || added.ID == 0 || !added.Enabled {
		t.Fatalf("net_add = %+v, %q", added, f.Error)
	}
	if !strings.Contains(string(f.Data), `"kind":"irc"`) {
		t.Fatalf("network frame has no kind: %s", f.Data)
	}
	wait(isNetwork("oftc", "connected", true))

	for _, bad := range []map[string]any{
		{"op": "net_add", "name": "OFTC", "addr": "x:1", "nick": "me"},     // name taken
		{"op": "net_add", "name": "x/y", "addr": "x:1", "nick": "me"},      // name with /
		{"op": "net_add", "name": "other", "addr": "nohost", "nick": "me"}, // no port
		{"op": "net_add", "name": "other", "addr": "x:1", "nick": ""},      // no nick
	} {
		if f := call("bad", bad); f.Error == "" {
			t.Errorf("%v: expected an error", bad)
		}
	}

	// Disconnect sends QUIT and stays down.
	call("dc", map[string]any{"op": "net_disconnect", "network": added.ID})
	fake.expect("QUIT")
	wait(isNetwork("oftc", "disconnected", false))

	// Connect makes a fresh connection.
	call("c", map[string]any{"op": "net_connect", "network": added.ID})
	fake.register()
	wait(isNetwork("oftc", "connected", true))

	// Set: new settings are saved, and a connected network reconnects
	// with them (the old connection quits).
	f = call("set", map[string]any{"op": "net_set", "network": added.ID,
		"set": map[string]any{"nick": "me2", "password": "hunter2"}})
	var set core.Network
	json.Unmarshal(f.Data, &set)
	if f.Error != "" || set.Status != "connecting" || set.Nick != "me2" {
		t.Fatalf("net_set = %+v, %q", set, f.Error)
	}
	fake.expect("QUIT")
	fake.accept()
	if l := fake.expect("PASS "); l != "PASS hunter2" {
		t.Fatalf("after net_set: %q", l)
	}
	if l := fake.expect("NICK "); l != "NICK me2" {
		t.Fatalf("after net_set: %q", l)
	}
	fake.handshake("me2")
	wait(isNetwork("oftc", "connected", true))
	stored := func() store.NetworkSettings {
		all, _ := st.Networks()
		for _, s := range all {
			if s.ID == added.ID {
				return s
			}
		}
		t.Fatal("oftc not stored")
		return store.NetworkSettings{}
	}
	if s := stored(); s.Nick != "me2" || s.Password != "hunter2" || !s.Enabled {
		t.Fatalf("stored after net_set = %+v", s)
	}
	for _, bad := range []map[string]any{
		{"nick": "me2"},       // nothing changes
		{"addr": "nohost"},    // no port
		{"nick": "bad nick"},  // space
		{"sasl_user": "acct"}, // no password
		{"sasl_pass": "pw"},   // no account
	} {
		if f := call("badset", map[string]any{"op": "net_set", "network": added.ID, "set": bad}); f.Error == "" {
			t.Errorf("net_set %v: expected an error", bad)
		}
	}
	if f := call("badset", map[string]any{"op": "net_set", "network": 9999, "set": map[string]any{"nick": "x"}}); f.Error == "" {
		t.Error("net_set on an unknown network: expected an error")
	}

	// A disconnected network only saves: it uses the new address on connect.
	call("dc2", map[string]any{"op": "net_disconnect", "network": added.ID})
	fake.expect("QUIT")
	wait(isNetwork("oftc", "disconnected", false))
	moved := newFakeIRC(t)
	f = call("move", map[string]any{"op": "net_set", "network": added.ID,
		"set": map[string]any{"addr": moved.ln.Addr().String(), "password": ""}})
	json.Unmarshal(f.Data, &set)
	if f.Error != "" || set.Enabled || set.Status != "disconnected" || set.Addr != moved.ln.Addr().String() {
		t.Fatalf("net_set while disconnected = %+v, %q", set, f.Error)
	}
	if s := stored(); s.Password != "" || s.Enabled {
		t.Fatalf("stored after net_set while disconnected = %+v", s)
	}
	call("c2", map[string]any{"op": "net_connect", "network": added.ID})
	moved.accept()
	if l := moved.expect("NICK "); l != "NICK me2" { // and no PASS before it
		t.Fatalf("connect after net_set: %q", l)
	}
	moved.handshake("me2")
	wait(isNetwork("oftc", "connected", true))
	fake = moved // removal below quits this connection

	// Remove: QUIT, gone from the snapshot, settings forgotten, history kept.
	if f := call("rm", map[string]any{"op": "net_remove", "network": added.ID}); f.Error != "" {
		t.Fatal(f.Error)
	}
	fake.expect("QUIT")
	wait(func(f frame) bool { return f.Type == "network_removed" })
	snap, sub := cr.Attach()
	cr.Detach(sub)
	for _, n := range snap.Networks {
		if n.Name == "oftc" {
			t.Fatal("removed network still in snapshot")
		}
	}
	nets, _ := st.Networks()
	for _, n := range nets {
		if n.Name == "oftc" && (!n.Removed || n.Addr != "") {
			t.Fatalf("stored after remove: %+v", n)
		}
	}

	// Adding it back reuses the same ID, so its buffers return.
	fake3 := newFakeIRC(t)
	f = addAndRegister("readd", fake3, "oftc")
	var readded core.Network
	json.Unmarshal(f.Data, &readded)
	if readded.ID != added.ID {
		t.Fatalf("re-added id %d, want %d (%s)", readded.ID, added.ID, f.Error)
	}
	wait(isNetwork("oftc", "connected", true))
}

// A newly added network that can't connect is not kept: no retrying, and
// nothing stored. A removed network that fails to come back stays removed.
func TestNetAddFailureLeavesNothing(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	cr.SetConnector(func(s store.NetworkSettings) core.Connection {
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, Nick: s.Nick})
	})
	defer cr.Shutdown()

	// Nothing listening: refused.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	_, err = cr.NetAdd(store.NetworkSettings{Name: "dead", Addr: dead, Nick: "me"})
	if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("err = %v", err)
	}
	if nets, _ := st.Networks(); len(nets) != 0 {
		t.Fatalf("stored after failed add: %+v", nets)
	}
	snap, sub := cr.Attach()
	cr.Detach(sub)
	if len(snap.Networks) != 0 || len(snap.Buffers) != 0 {
		t.Fatalf("still in core after failed add: %+v", snap)
	}

	// The server rejects us with ERROR: that reason is reported.
	fake := newFakeIRC(t)
	go func() {
		fake.accept()
		fake.expect("USER ")
		fake.send("ERROR :Closing Link: banned")
		fake.conn.Close()
	}()
	if _, err := cr.NetAdd(store.NetworkSettings{Name: "banned", Addr: fake.ln.Addr().String(), Nick: "me"}); err == nil || !strings.Contains(err.Error(), "banned") {
		t.Fatalf("ERROR reason: %v", err)
	}
	if nets, _ := st.Networks(); len(nets) != 0 {
		t.Fatalf("stored after rejected add: %+v", nets)
	}

	// A Twitch-style rejection: a NOTICE, then the server hangs up. The
	// report includes what was tried, what the server said, and a hint.
	twitch := newFakeIRC(t)
	go func() {
		twitch.accept()
		twitch.expect("USER ")
		twitch.send(":tmi.twitch.tv NOTICE * :Login authentication failed")
		twitch.conn.Close()
	}()
	_, err = cr.NetAdd(store.NetworkSettings{Name: "twitch", Addr: twitch.ln.Addr().String(), Nick: "me"})
	for _, want := range []string{
		"couldn't connect to twitch",
		"tried: " + twitch.ln.Addr().String() + " without TLS, nick me (no server password, no SASL)",
		"the server said:\n  -tmi.twitch.tv- Login authentication failed",
		"try --server-password",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("twitch-style report missing %q:\n%v", want, err)
		}
	}

	// A removed network with history stays removed (history intact) if re-adding fails.
	old := newFakeIRC(t)
	go old.register()
	n, err := cr.NetAdd(store.NetworkSettings{Name: "old", Addr: old.ln.Addr().String(), Nick: "me"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cr.NetRemove(n.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := cr.NetAdd(store.NetworkSettings{Name: "old", Addr: dead, Nick: "me"}); err == nil {
		t.Fatal("re-add to a dead server should fail")
	}
	nets, _ := st.Networks()
	if len(nets) != 1 || nets[0].ID != n.ID || !nets[0].Removed {
		t.Fatalf("after failed re-add: %+v", nets)
	}
	if bufs, _ := st.Buffers(n.ID); len(bufs) == 0 {
		t.Fatal("history of the removed network was deleted")
	}
}

// When a connection drops, clients learn why from the network patch.
func TestNetworkLastError(t *testing.T) {
	fake := newFakeIRC(t)
	_, _, wsURL, stop := startDaemon(t, filepath.Join(t.TempDir(), "test.db"), fake)
	defer stop()
	a := dial(t, wsURL, map[string]any{"op": "hello", "token": "secret"})
	a.until(func(f frame) bool { return f.Type == "ready" })

	fake.register()
	a.until(isNetwork("test", "connected", true))
	fake.send("ERROR :Closing Link: me (Ping timeout)")
	fake.conn.Close()
	// The status change and the reason may arrive in either order.
	var n core.Network
	a.until(func(f frame) bool {
		n = core.Network{}
		return f.Type == "network" && json.Unmarshal(f.Data, &n) == nil && n.LastError != ""
	})
	if n.LastError != "connection lost: Closing Link: me (Ping timeout)" || n.Failures != 1 || n.LastErrorAt == 0 {
		t.Fatalf("after drop: %+v", n)
	}
	// (Clearing on reconnect is covered in core's TestLastError; yrcd's
	// 15s reconnect delay is too slow for this test.)
}

// A server that rejects the login before registration (as Twitch does with
// an expired token) never triggers the IRC library's disconnect callback,
// and it retries on its own; every attempt must still be counted, with
// the server's words as the reason.
func TestNetworkLastErrorRejectedLogin(t *testing.T) {
	fake := newFakeIRC(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	n := irc.New(irc.Config{Name: "tw", Addr: fake.ln.Addr().String(), Nick: "me", ReconnectDelay: 50 * time.Millisecond})
	h, err := cr.AddNetwork("tw", "me", n)
	if err != nil {
		t.Fatal(err)
	}
	n.Attach(h)
	srv := httptest.NewServer(&api.Server{Core: cr, Token: "secret"})
	defer func() { srv.Close(); n.Close(); st.Close() }()
	a := dial(t, "ws"+strings.TrimPrefix(srv.URL, "http"), map[string]any{"op": "hello", "token": "secret"})
	a.until(func(f frame) bool { return f.Type == "ready" })

	go n.Run()
	for range 3 {
		fake.accept()
		fake.expect("USER ")
		fake.send(":tmi.twitch.tv NOTICE * :Login authentication failed")
		fake.conn.Close()
	}
	var got core.Network
	a.until(func(f frame) bool {
		got = core.Network{}
		return f.Type == "network" && json.Unmarshal(f.Data, &got) == nil && got.Failures >= 3
	})
	if got.LastError != "Login authentication failed" || got.Status == "connected" || got.FailingSince == 0 || got.FailingSince > got.LastErrorAt {
		t.Fatalf("after 3 rejected logins: %+v", got)
	}

	// Registering clears it.
	fake.register()
	a.until(func(f frame) bool {
		got = core.Network{}
		return f.Type == "network" && json.Unmarshal(f.Data, &got) == nil && got.Status == "connected"
	})
	if got.LastError != "" || got.Failures != 0 {
		t.Fatalf("after connecting: %+v", got)
	}
}
