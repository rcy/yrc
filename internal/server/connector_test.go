package server

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/discord"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/irc"
	"github.com/rcy/yrc/internal/store"
)

func TestConnectorByKind(t *testing.T) {
	for _, kind := range []string{"", "irc"} {
		if _, ok := connector(store.NetworkSettings{Kind: kind, Addr: "x:1", Nick: "me"}).(*irc.Network); !ok {
			t.Errorf("kind %q: not an IRC connection", kind)
		}
	}
	if _, ok := connector(store.NetworkSettings{Kind: "discord"}).(*discord.Network); !ok {
		t.Error("discord: not a Discord connection")
	}
	if _, ok := connector(store.NetworkSettings{Kind: "nope"}).(*unsupported); !ok {
		t.Fatal("unknown kind: want the unsupported stand-in")
	}
}

// A network of a kind this build doesn't know can't be added, and a stored
// one says why it's down.
func TestUnsupportedKind(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cr, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	cr.SetConnector(connector)
	defer cr.Shutdown()

	_, err = cr.NetAdd(store.NetworkSettings{Name: "x", Kind: "nope"})
	if err == nil || !strings.Contains(err.Error(), `unsupported network kind "nope"`) {
		t.Fatalf("NetAdd = %v", err)
	}

	// One already in the database, say from a newer yrc.
	id, _ := st.PutNetwork(store.NetworkSettings{Name: "future", Kind: "nope", Enabled: true})
	if err := cr.StartNetwork(store.NetworkSettings{ID: id, Name: "future", Kind: "nope", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		snap, sub := cr.Attach()
		cr.Detach(sub)
		for _, n := range snap.Networks {
			if n.Name == "future" && strings.Contains(n.LastError, "unsupported network kind") {
				if n.Kind != "nope" || n.Status != "disconnected" {
					t.Fatalf("future = %+v", n)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no unsupported error on the stored network: %+v", snap.Networks)
		}
	}
}
