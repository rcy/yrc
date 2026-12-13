package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/rcy/yrc/internal/store"
)

// A terminal paste arrives as one PasteMsg, not as key presses; it must
// reach the input. Line breaks can't go into an IRC message, so they become
// spaces, leaving the text in the input to review before sending.
func TestPasteGoesIntoInput(t *testing.T) {
	m := newModel(&client{}, "#chan", "channel")
	m.Init()
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m.Update(tea.PasteMsg{Content: "pasted\ntext"})
	if got, want := m.in.Value(), "apasted text"; got != want {
		t.Fatalf("input = %q, want %q", got, want)
	}
}

func dividerAt(m *model) int {
	for i, l := range strings.Split(m.vp.GetContent(), "\n") {
		if strings.Contains(l, " new ") && strings.Contains(l, "─") {
			return i
		}
	}
	return -1
}

func say(id int64, nick, text string) eventMsg {
	return eventMsg(store.Event{ID: id, Kind: "privmsg", Nick: nick, Text: text})
}

// Messages that arrive while the terminal is in the background get a "new"
// line above them when it comes back; a refocus with nothing new drops it.
func TestNewDividerOnFocus(t *testing.T) {
	m := newModel(&client{}, "#chan", "channel")
	m.focused = false // markSeen would call the (empty) client
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 20})
	m.Update(say(1, "bob", "old"))
	m.lastMarked = 1 // read before we left
	m.Update(tea.BlurMsg{})
	m.Update(say(2, "bob", "while away"))
	m.Update(say(3, "bob", "more"))

	m.cameBack() // FocusMsg, minus markSeen's client call
	if got := dividerAt(m); got != 1 {
		t.Fatalf("divider at line %d, want 1 (after the old message):\n%s", got, m.vp.GetContent())
	}

	m.lastMarked = 3 // marked read on focus
	m.Update(say(4, "bob", "while looking"))
	if got := dividerAt(m); got != 1 {
		t.Fatalf("divider moved to %d while viewing", got)
	}

	m.lastMarked = 4 // read while looking
	m.cameBack()     // left and came back with nothing new
	if got := dividerAt(m); got != -1 {
		t.Fatalf("divider still at %d after a quiet refocus", got)
	}

	m.divider = 3
	m.render()
	m.caughtUp()
	if got := dividerAt(m); got != -1 {
		t.Fatalf("divider still at %d after sending", got)
	}
}

func TestUnreadDivider(t *testing.T) {
	evs := []store.Event{
		{ID: 10, Kind: "privmsg", Nick: "bob"},
		{ID: 11, Kind: "privmsg", Nick: "carol"},
		{ID: 12, Kind: "join", Nick: "dave"},
		{ID: 13, Kind: "privmsg", Nick: "me", Self: true},
		{ID: 14, Kind: "privmsg", Nick: "bob"},
	}
	for _, tc := range []struct {
		unread int
		want   int64
	}{
		{0, 0},
		{1, 13}, // above 14
		{2, 10}, // above 11: self and joins don't count
		{3, 9},  // above 10
		{9, 9},  // more unread than loaded: above everything
	} {
		if got := unreadDivider(evs, tc.unread); got != tc.want {
			t.Errorf("unread %d: divider %d, want %d", tc.unread, got, tc.want)
		}
	}
}
