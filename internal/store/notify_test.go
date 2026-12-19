package store

import (
	"path/filepath"
	"testing"
)

// A buffer's notify level defaults to "all", persists, and follows renames.
func TestBufferNotify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	net, _ := s.EnsureNetwork("n")
	b, _, err := s.EnsureBuffer(net, "#c", "#c", "channel")
	if err != nil {
		t.Fatal(err)
	}
	if b.Notify != NotifyAll {
		t.Fatalf("default notify = %q", b.Notify)
	}
	if err := s.SetBufferNotify(b.ID, NotifyNone); err != nil {
		t.Fatal(err)
	}
	check := func(step string) {
		t.Helper()
		bufs, err := s.Buffers(net)
		if err != nil || len(bufs) != 1 || bufs[0].Notify != NotifyNone {
			t.Fatalf("%s: Buffers = %+v, %v", step, bufs, err)
		}
		got, _, err := s.EnsureBuffer(net, bufs[0].Key, bufs[0].Name, "channel")
		if err != nil || got.Notify != NotifyNone {
			t.Fatalf("%s: EnsureBuffer = %+v, %v", step, got, err)
		}
	}
	check("set")
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check("reopen")

	if err := s.RenameBuffer(b, "#d", "#d"); err != nil {
		t.Fatal(err)
	}
	check("rename")
}

// Databases from before buffers.notify get it, with "all" for every buffer.
func TestBufferNotifyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	net, _ := s.EnsureNetwork("n")
	a, _, _ := s.EnsureBuffer(net, "#a", "#a", "channel")
	s.EnsureBuffer(net, "bob", "bob", "query")
	if _, err := s.db.Exec(`ALTER TABLE buffers DROP COLUMN notify`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bufs, err := s.Buffers(net)
	if err != nil || len(bufs) != 2 {
		t.Fatalf("Buffers = %+v, %v", bufs, err)
	}
	for _, b := range bufs {
		if b.Notify != NotifyAll {
			t.Fatalf("migrated notify = %q for %s", b.Notify, b.Name)
		}
	}
	if err := s.SetBufferNotify(a.ID, NotifyNone); err != nil {
		t.Fatal(err)
	}
	bufs, _ = s.Buffers(net)
	if bufs[0].ID != a.ID || bufs[0].Notify != NotifyNone {
		t.Fatalf("after set: %+v", bufs[0])
	}
}
