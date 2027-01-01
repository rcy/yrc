package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// A database from before the autojoin table existed gets it seeded from the
// log: rejoin channels whose latest self join/part was a join.
func TestAutojoinBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE autojoin`); err != nil { // simulate the old schema
		t.Fatal(err)
	}
	net, _ := s.EnsureNetwork("n")
	ev := func(name, kind string, self bool) {
		b, _, err := s.EnsureBuffer(net, name, name, "channel")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.InsertEvent(&Event{BufferID: b.ID, Time: 1, Kind: kind, Nick: "x", Self: self}); err != nil {
			t.Fatal(err)
		}
	}
	ev("#stay", "join", true)
	ev("#stay", "join", false) // someone else joining doesn't matter
	ev("#left", "join", true)
	ev("#left", "part", true)
	ev("#back", "part", true)
	ev("#back", "join", true)
	ev("#never", "join", false)
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Autojoin(net)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "#back" || got[1] != "#stay" {
		t.Fatalf("autojoin = %v, want [#back #stay]", got)
	}

	// Reopening doesn't re-run the backfill (a /part sticks).
	s.SetAutojoin(net, "#stay", "#stay", false)
	s.Close()
	s, _ = Open(path)
	got, _ = s.Autojoin(net)
	if len(got) != 1 || got[0] != "#back" {
		t.Fatalf("after part+reopen autojoin = %v, want [#back]", got)
	}
}

func TestUnreadCounts(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	net, _ := s.EnsureNetwork("n")
	b, _, _ := s.EnsureBuffer(net, "#c", "#c", "channel")
	other, _, _ := s.EnsureBuffer(net, "#other", "#other", "channel")
	add := func(buf int64, kind string, self, hl bool) int64 {
		e := &Event{BufferID: buf, Time: 1, Kind: kind, Nick: "x", Text: "t", Self: self, Highlight: hl}
		if err := s.InsertEvent(e); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	first := add(b.ID, "privmsg", false, false)
	add(b.ID, "join", false, false)   // not a message
	add(b.ID, "privmsg", true, false) // our own
	add(b.ID, "notice", false, false)
	add(b.ID, "action", false, true)
	add(other.ID, "privmsg", false, true) // other buffer

	check := func(after int64, wantU, wantH int) {
		t.Helper()
		u, h, err := s.UnreadCounts(b.ID, after)
		if err != nil {
			t.Fatal(err)
		}
		if u != wantU || h != wantH {
			t.Fatalf("UnreadCounts(after %d) = %d, %d; want %d, %d", after, u, h, wantU, wantH)
		}
	}
	check(0, 3, 1)
	check(first, 2, 1)
	check(1<<62, 0, 0)

	evs, _ := s.History(b.ID, 0, 10)
	if !evs[len(evs)-1].Highlight || evs[0].Highlight {
		t.Fatalf("highlight flag not round-tripped: %+v", evs)
	}
}

func TestHistorySince(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	net, _ := s.EnsureNetwork("n")
	b, _, _ := s.EnsureBuffer(net, "#c", "#c", "channel")
	add := func(ms int64, text string) *Event {
		e := &Event{BufferID: b.ID, Time: ms, Kind: "privmsg", Nick: "x", Text: text}
		if err := s.InsertEvent(e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	add(100, "old")
	mid := add(300, "mid")
	add(200, "between")
	newest := add(400, "new")

	texts := func(evs []Event) []string {
		var out []string
		for _, e := range evs {
			out = append(out, e.Text)
		}
		return out
	}
	got, err := s.HistorySince(b.ID, 0, 250, 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"mid", "new"}; strings.Join(texts(got), ",") != strings.Join(want, ",") {
		t.Fatalf("HistorySince(250) = %v, want %v", texts(got), want)
	}
	got, err = s.HistorySince(b.ID, newest.ID, 250, 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"mid"}; strings.Join(texts(got), ",") != strings.Join(want, ",") {
		t.Fatalf("HistorySince(before newest) = %v, want %v", texts(got), want)
	}
	got, err = s.HistorySince(b.ID, 0, 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"between", "new"}; strings.Join(texts(got), ",") != strings.Join(want, ",") {
		t.Fatalf("HistorySince(limit 2) = %v, want %v", texts(got), want)
	}
	got, err = s.HistorySince(b.ID, mid.ID, 250, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("HistorySince(before mid) = %v, want none", texts(got))
	}
}

// Pre-highlight databases get the column, with old private messages from
// others marked as highlights.
func TestHighlightMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	net, _ := s.EnsureNetwork("n")
	ch, _, _ := s.EnsureBuffer(net, "#c", "#c", "channel")
	q, _, _ := s.EnsureBuffer(net, "bob", "bob", "query")
	if _, err := s.db.Exec(`ALTER TABLE events DROP COLUMN highlight`); err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct {
		buf  int64
		kind string
		self int
	}{{ch.ID, "privmsg", 0}, {q.ID, "privmsg", 0}, {q.ID, "privmsg", 1}, {q.ID, "join", 0}} {
		if _, err := s.db.Exec(`INSERT INTO events (buffer_id, time, kind, self) VALUES (?, 1, ?, ?)`, e.buf, e.kind, e.self); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, hCh, _ := s.UnreadCounts(ch.ID, 0)
	uQ, hQ, _ := s.UnreadCounts(q.ID, 0)
	if hCh != 0 || uQ != 1 || hQ != 1 {
		t.Fatalf("after migration: channel highlights %d, query unread %d highlights %d; want 0, 1, 1", hCh, uQ, hQ)
	}
}

func TestNetworkSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A network created the old way (name only) reads as enabled.
	old, _ := s.EnsureNetwork("libera")
	nets, _ := s.Networks()
	if len(nets) != 1 || nets[0].ID != old || !nets[0].Enabled || nets[0].Removed {
		t.Fatalf("legacy row = %+v", nets)
	}

	id, err := s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "irc.oftc.net:6697", TLS: true, Nick: "me",
		SASLUser: "me", SASLPass: "pw", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// Remove forgets settings and credentials but keeps the row (and ID).
	if err := s.RemoveNetwork(id); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, _ = Open(path) // survives reopening
	defer s.Close()
	nets, _ = s.Networks()
	var o NetworkSettings
	for _, n := range nets {
		if n.Name == "oftc" {
			o = n
		}
	}
	if !o.Removed || o.Enabled || o.Addr != "" || o.SASLPass != "" || o.SASLUser != "" || o.ID != id {
		t.Fatalf("removed = %+v", o)
	}
	// Adding it again restores the same row, so history reattaches.
	id2, _ := s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "irc.oftc.net:6697", Nick: "me", Enabled: true})
	nets, _ = s.Networks()
	if id2 != id || !nets[len(nets)-1].Enabled || nets[len(nets)-1].Removed {
		t.Fatalf("re-add: id %d (want %d), %+v", id2, id, nets)
	}
}

// Every network has a kind, irc unless it says otherwise; a non-IRC one's
// settings live in Config, which is wiped with the other credentials.
func TestNetworkKind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.EnsureNetwork("libera") // the old way: name only
	s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "irc.oftc.net:6697", Nick: "me"})
	id, err := s.PutNetwork(NetworkSettings{Name: "chat", Kind: "discord", Config: map[string]string{"token": "t"}})
	if err != nil {
		t.Fatal(err)
	}
	byName := func() map[string]NetworkSettings {
		nets, err := s.Networks()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]NetworkSettings{}
		for _, n := range nets {
			m[n.Name] = n
		}
		return m
	}
	m := byName()
	for _, name := range []string{"libera", "oftc"} {
		if m[name].Kind != "irc" || m[name].Config != nil || !m[name].IsIRC() {
			t.Errorf("%s = kind %q, config %v", name, m[name].Kind, m[name].Config)
		}
	}
	if c := m["chat"]; c.Kind != "discord" || c.Config["token"] != "t" || c.IsIRC() {
		t.Fatalf("chat = %+v", c)
	}

	if err := s.RemoveNetwork(id); err != nil {
		t.Fatal(err)
	}
	if c := byName()["chat"]; c.Config != nil || c.Kind != "discord" {
		t.Fatalf("removed chat = %+v; want its config wiped", c)
	}
}

// Buffers can carry a backend's own channel ID, unique per network, and
// the newest backend message ID recorded is found for catching up.
func TestBufferRemoteID(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	net, _ := s.EnsureNetwork("chat")
	a, _, _ := s.EnsureBuffer(net, "#a", "#a", "channel")
	b, _, _ := s.EnsureBuffer(net, "#b", "#b", "channel")
	if a.RemoteID != "" {
		t.Fatalf("new buffer has remote id %q", a.RemoteID)
	}
	if err := s.SetBufferRemoteID(a.ID, "200"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBufferRemoteID(b.ID, "200"); err == nil {
		t.Fatal("two buffers got the same remote id")
	}
	bufs, _ := s.Buffers(net)
	if bufs[0].RemoteID != "200" || bufs[1].RemoteID != "" {
		t.Fatalf("buffers = %+v", bufs)
	}

	if id, err := s.LatestMessageID(a.ID); id != 0 || err != nil {
		t.Fatalf("no messages: %d, %v", id, err)
	}
	for _, msgid := range []string{"999", "1000", "998"} { // numeric, not text, order
		s.InsertEvent(&Event{BufferID: a.ID, Time: 1, Kind: "privmsg", Text: "x", Data: map[string]string{"msgid": msgid}})
	}
	s.InsertEvent(&Event{BufferID: a.ID, Time: 1, Kind: "join"})
	if id, err := s.LatestMessageID(a.ID); id != 1000 || err != nil {
		t.Fatalf("latest = %d, %v", id, err)
	}
	// Events 1..3 have msgids 999, 1000, 998; event 4 has none.
	if id, _ := s.EventIDForMessage(a.ID, 999); id != 3 { // 998 and 999 are at most 999; newest event is 3
		t.Errorf("event for 999 = %d, want 3", id)
	}
	if id, _ := s.EventIDForMessage(a.ID, 5); id != 0 {
		t.Errorf("event for 5 = %d, want 0", id)
	}
	if m, _ := s.MessageIDAt(a.ID, 1); m != 999 {
		t.Errorf("msgid at 1 = %d", m)
	}
	if m, _ := s.MessageIDAt(a.ID, 4); m != 1000 {
		t.Errorf("msgid at 4 = %d", m)
	}
}

// Networks that came from yrcd's old config file become ordinary ones, and
// the channels they were in (known only from the log) are kept for autojoin.
func TestMigrateConfigNetworks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := s.PutNetwork(NetworkSettings{Name: "libera", Addr: "a:1", Nick: "me", Enabled: true})
	added, _ := s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "b:1", Nick: "me", Enabled: true})
	s.db.Exec(`UPDATE networks SET source = 'config' WHERE id = ?`, cfg)
	self := func(network int64, channel, kind string) {
		b, _, err := s.EnsureBuffer(network, strings.ToLower(channel), channel, "channel")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.InsertEvent(&Event{BufferID: b.ID, Kind: kind, Nick: "me", Self: true}); err != nil {
			t.Fatal(err)
		}
	}
	self(cfg, "#Config", "join")   // joined from the config: kept
	self(cfg, "#left", "join")     // joined, then parted: not kept
	self(cfg, "#left", "part")     //
	self(cfg, "#runtime", "join")  // already in autojoin: kept once
	self(added, "#parted", "join") // a non-config network isn't touched
	s.SetAutojoin(cfg, "#runtime", "#runtime", true)
	s.Close()

	for range 2 { // reopening again changes nothing
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := s.Autojoin(cfg)
		if strings.Join(got, " ") != "#Config #runtime" {
			t.Fatalf("config network autojoin = %v", got)
		}
		if got, _ := s.Autojoin(added); len(got) != 0 {
			t.Fatalf("other network autojoin = %v", got)
		}
		var n int
		s.db.QueryRow(`SELECT COUNT(*) FROM networks WHERE source = 'config'`).Scan(&n)
		if n != 0 {
			t.Fatalf("%d config networks left", n)
		}
		s.Close()
	}
}

func TestDeleteNetwork(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	keep, _ := s.EnsureNetwork("keep")
	drop, _ := s.EnsureNetwork("drop")
	kb, _, _ := s.EnsureBuffer(keep, "#k", "#k", "channel")
	db, _, _ := s.EnsureBuffer(drop, "#d", "#d", "channel")
	for _, e := range []*Event{
		{BufferID: kb.ID, Time: 1, Kind: "privmsg", Text: "needle kept"},
		{BufferID: db.ID, Time: 1, Kind: "privmsg", Text: "needle dropped"},
		{BufferID: db.ID, Time: 1, Kind: "status", Text: "connect failed: nope"},
	} {
		if err := s.InsertEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	s.SetReadMarker(db.ID, 1)
	s.SetAutojoin(drop, "#d", "#d", true)

	if err := s.DeleteNetwork(drop); err != nil {
		t.Fatal(err)
	}
	nets, _ := s.Networks()
	if len(nets) != 1 || nets[0].ID != keep {
		t.Fatalf("networks = %+v", nets)
	}
	if bufs, _ := s.Buffers(drop); len(bufs) != 0 {
		t.Fatalf("buffers left: %+v", bufs)
	}
	found, err := s.Search(0, 0, "needle", 10)
	if err != nil || len(found) != 1 || found[0].Text != "needle kept" {
		t.Fatalf("search after delete = %+v, %v", found, err)
	}
	// The external-content FTS index must still match the events table.
	if _, err := s.db.Exec(`INSERT INTO events_fts (events_fts) VALUES ('integrity-check')`); err != nil {
		t.Fatalf("fts integrity: %v", err)
	}
	if aj, _ := s.Autojoin(drop); len(aj) != 0 {
		t.Fatalf("autojoin left: %v", aj)
	}
}

func TestSearch(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	net, _ := s.EnsureNetwork("n")
	emb, _, _ := s.EnsureBuffer(net, "#emb", "#emb", "channel")
	other, _, _ := s.EnsureBuffer(net, "#other", "#other", "channel")
	add := func(b Buffer, kind, text string) int64 {
		e := &Event{BufferID: b.ID, Time: 1, Kind: kind, Nick: "bob", Text: text}
		if err := s.InsertEvent(e); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	first := add(emb, "privmsg", "the Kernel panicked")
	add(emb, "action", "reboots the kernel")
	add(emb, "quit", "kernel upgrade") // not a message
	add(other, "privmsg", "kernel news")
	add(emb, "privmsg", "kernels everywhere")
	add(emb, "privmsg", "nothing to see")
	last := add(emb, "notice", "NEAR(kernel) \"quoted\" -x *")

	texts := func(evs []Event) []string {
		var out []string
		for _, e := range evs {
			out = append(out, e.Text)
		}
		return out
	}
	check := func(name string, got []Event, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if g := texts(got); strings.Join(g, "|") != strings.Join(want, "|") {
			t.Fatalf("%s: got %q, want %q", name, g, want)
		}
	}

	// One buffer, messages only, oldest first, case aside, prefixes match.
	got, err := s.Search(emb.ID, 0, "kernel", 10)
	check("emb", got, err, "the Kernel panicked", "reboots the kernel", "kernels everywhere", "NEAR(kernel) \"quoted\" -x *")
	got, err = s.Search(0, 0, "kernel news", 10)
	check("all buffers, every word", got, err, "kernel news")
	got, err = s.Search(emb.ID, 0, "KERN pan", 10)
	check("prefixes", got, err, "the Kernel panicked")

	// Paging: the newest limit, then older ones before the oldest seen.
	got, err = s.Search(emb.ID, 0, "kernel", 2)
	check("page 1", got, err, "kernels everywhere", "NEAR(kernel) \"quoted\" -x *")
	got, err = s.Search(emb.ID, got[0].ID, "kernel", 2)
	check("page 2", got, err, "the Kernel panicked", "reboots the kernel")
	got, err = s.Search(emb.ID, first, "kernel", 2)
	check("before the first", got, err)

	// FTS syntax in the query is just text.
	for _, q := range []string{`NEAR(kernel)`, `"quoted"`, `-x`, `*`, `kernel OR nothing`} {
		if _, err := s.Search(emb.ID, 0, q, 10); err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
	}
	got, err = s.Search(emb.ID, 0, `"quoted"`, 10)
	if err != nil || len(got) != 1 || got[0].ID != last {
		t.Fatalf(`"quoted": %v %v`, texts(got), err)
	}
	got, err = s.Search(emb.ID, 0, "   ", 10)
	check("blank", got, err)
}
