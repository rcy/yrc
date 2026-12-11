package main

import (
	"testing"

	tea "charm.land/bubbletea/v2"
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
