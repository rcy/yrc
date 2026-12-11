package store

import (
	"path/filepath"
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
	// A network created the old way (name only) reads as config-sourced and enabled.
	old, _ := s.EnsureNetwork("libera")
	nets, _ := s.Networks()
	if len(nets) != 1 || nets[0].ID != old || nets[0].Source != "config" || !nets[0].Enabled || nets[0].Removed {
		t.Fatalf("legacy row = %+v", nets)
	}

	id, enabled, err := s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "irc.oftc.net:6697", TLS: true, Nick: "me",
		SASLUser: "me", SASLPass: "pw", Enabled: true, Source: "yrc"}, false)
	if err != nil || !enabled {
		t.Fatal(enabled, err)
	}
	// A disconnect sticks when settings are re-applied with keepEnabled
	// (as config networks are on every start)...
	s.SetNetworkEnabled(id, false)
	if _, enabled, _ = s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "x:1", Nick: "me", Enabled: true, Source: "yrc"}, true); enabled {
		t.Fatal("keepEnabled should keep the network disabled")
	}
	// ...but not without it.
	if _, enabled, _ = s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "x:1", Nick: "me", Enabled: true, Source: "yrc"}, false); !enabled {
		t.Fatal("explicit enable should stick")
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
	id2, enabled, _ := s.PutNetwork(NetworkSettings{Name: "oftc", Addr: "irc.oftc.net:6697", Nick: "me", Enabled: true, Source: "yrc"}, true)
	if id2 != id || !enabled {
		t.Fatalf("re-add: id %d (want %d) enabled %v", id2, id, enabled)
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
	found, err := s.Search("needle", 10)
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
