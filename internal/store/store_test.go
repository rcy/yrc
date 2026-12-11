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
