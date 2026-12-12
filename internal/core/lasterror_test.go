package core

import (
	"testing"

	"github.com/rcy/yrc/internal/store"
)

// status moves n to a new status the way the IRC side drives it: a
// connection ending is reported before the status changes, and reaching
// "connected" clears the failures (as Tx.SetStatus does).
func status(n *netState, s string) {
	if s == "disconnected" {
		n.connectionEnded()
	}
	n.Status = s
	if s == "connected" {
		n.clearFailures()
		n.wasConnected = true
	}
}

func TestLastError(t *testing.T) {
	n := &netState{Network: Network{Enabled: true, Status: "disconnected"}}
	check := func(step, wantErr string, wantFailures int) {
		t.Helper()
		if n.LastError != wantErr || n.Failures != wantFailures {
			t.Fatalf("%s: got %q ×%d, want %q ×%d", step, n.LastError, n.Failures, wantErr, wantFailures)
		}
	}

	// Twitch-style: a server notice, then the server hangs up. The notice is
	// the reason, not yrcd's generic "disconnected"; hostname-lookup
	// notices aren't reasons.
	// Reconnects happen inside the IRC library without going through
	// "connecting" again, so only the first attempt sets it.
	status(n, "connecting")
	for range 3 {
		n.noteServerEvent(store.Event{Kind: "notice", Text: "*** Looking up your hostname..."})
		n.noteServerEvent(store.Event{Kind: "notice", Nick: "tmi.twitch.tv", Text: "Login authentication failed"})
		n.noteServerEvent(store.Event{Kind: "status", Text: "disconnected"})
		status(n, "disconnected")
	}
	check("auth failures", "Login authentication failed", 3)
	since := n.FailingSince
	if since == 0 || n.LastErrorAt < since {
		t.Fatalf("times: since %d, last %d", since, n.LastErrorAt)
	}

	// A connection error with nothing from the server.
	status(n, "connecting")
	n.noteServerEvent(store.Event{Kind: "status", Text: "connect failed: dial tcp: connection refused"})
	status(n, "disconnected")
	check("refused", "dial tcp: connection refused", 4)
	if n.FailingSince != since {
		t.Fatal("a continuing streak keeps its start")
	}

	// An error numeric beats an earlier notice.
	status(n, "connecting")
	n.noteServerEvent(store.Event{Kind: "notice", Text: "please wait"})
	n.noteServerEvent(store.Event{Kind: "error", Text: "Password incorrect", Data: map[string]string{"numeric": "464"}})
	status(n, "disconnected")
	check("464", "Password incorrect", 5)

	// Connecting clears it all.
	status(n, "connecting")
	status(n, "connected")
	check("connected", "", 0)
	if n.FailingSince != 0 || n.LastErrorAt != 0 {
		t.Fatal("times not cleared")
	}

	// Once connected, chatter isn't a reason; the server's ERROR is.
	n.noteServerEvent(store.Event{Kind: "notice", Nick: "srv", Text: "server notice"})
	n.noteServerEvent(store.Event{Kind: "error", Text: "No such nick", Data: map[string]string{"numeric": "401"}})
	status(n, "disconnected")
	check("dropped", "connection lost: the connection closed", 1)
	status(n, "connecting")
	status(n, "connected")
	n.noteServerEvent(store.Event{Kind: "error", Text: "Closing Link: me (Ping timeout)"})
	status(n, "disconnected")
	check("ERROR", "connection lost: Closing Link: me (Ping timeout)", 1)

	// Disconnecting on purpose isn't a failure.
	n.Enabled = false
	n.clearFailures()
	status(n, "connecting")
	status(n, "disconnected")
	check("disabled", "", 0)
}
