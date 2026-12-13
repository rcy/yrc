package main

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/rcy/yrc/internal/store"
)

func TestOSC7501(t *testing.T) {
	if got, want := osc7501("working"), "\x1b]7501;state=working:app=yrc\x1b\\"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAgentStateFor(t *testing.T) {
	for _, tc := range []struct {
		unread, highlights int
		want               string
	}{
		{0, 0, "idle"},
		{3, 0, "done"},
		{3, 1, "blocked"},
	} {
		if got := agentStateFor(tc.unread, tc.highlights); got != tc.want {
			t.Errorf("agentStateFor(%d, %d) = %q, want %q", tc.unread, tc.highlights, got, tc.want)
		}
	}
}

// rawOf runs cmd and returns the raw sequence it writes, or "" if none.
func rawOf(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		return ""
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		var out string
		for _, c := range b {
			out += rawOf(t, c)
		}
		return out
	}
	if r, ok := msg.(tea.RawMsg); ok {
		return r.Msg.(string)
	}
	return ""
}

func TestModelReportsAgentState(t *testing.T) {
	m := newModel(&client{}, "#chan", "channel")
	m.focused = false             // unfocused: nothing is marked read, so no client calls
	m.unread, m.highlights = 2, 0 // as opened
	if got := rawOf(t, m.Init()); got != osc7501("working")+osc7501("done") {
		t.Fatalf("init: got %q", got)
	}
	for _, step := range []struct {
		msg  unreadMsg
		want string
	}{
		{unreadMsg{3, 0}, ""}, // still done: not re-sent
		{unreadMsg{4, 1}, osc7501("blocked")},
		{unreadMsg{0, 0}, osc7501("idle")}, // read, here or in another client
		{unreadMsg{1, 0}, osc7501("working") + osc7501("done")},
		{unreadMsg{2, 1}, osc7501("blocked")},
		{unreadMsg{1, 0}, osc7501("done")}, // mention read, rest still unread
	} {
		_, cmd := m.Update(step.msg)
		if got := rawOf(t, cmd); got != step.want {
			t.Fatalf("%v: got %q, want %q", step.msg, got, step.want)
		}
	}
	// Messages and sending don't change the state by themselves.
	_, cmd := m.Update(eventMsg(store.Event{ID: 1, Kind: "privmsg", Nick: "bob", Highlight: true}))
	if got := rawOf(t, cmd); got != "" {
		t.Fatalf("event emitted %q", got)
	}
}

func TestModelSilentWhenNotReporting(t *testing.T) {
	m := newModel(&client{}, "#chan", "channel")
	m.focused = false // unfocused: nothing is marked read, so no client calls
	m.report = false
	if got := rawOf(t, m.Init()); got != "" {
		t.Fatalf("init emitted %q", got)
	}
	_, cmd := m.Update(unreadMsg{1, 1})
	if cmd != nil {
		t.Fatalf("unread returned a cmd")
	}
}
