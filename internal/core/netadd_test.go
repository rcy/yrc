package core

import (
	"errors"
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/store"
)

func TestNetAddFailureReport(t *testing.T) {
	s := store.NetworkSettings{Name: "x", Addr: "irc.example.net:6697", TLS: true, Nick: "me", SASLUser: "me", SASLPass: "pw"}
	got := netAddFailure(s, errors.New("SASL authentication failed"), []string{
		"NOTICE *** Looking up your hostname...",
		"904 SASL authentication failed",
		"connect failed: SASL authentication failed", // yrcd's own line: dropped
	})
	want := `couldn't connect to x: SASL authentication failed; nothing was saved
tried: irc.example.net:6697 with TLS, nick me (SASL as me, no server password)
the server said:
  NOTICE *** Looking up your hostname...
  904 SASL authentication failed`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	// Nothing said, no login given: say so, and hint.
	got = netAddFailure(store.NetworkSettings{Name: "y", Addr: "h:6667", Nick: "me"}, errors.New("timed out"), []string{"disconnected"})
	for _, w := range []string{"without TLS", "no server password, no SASL", "said nothing", "--server-password"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}
