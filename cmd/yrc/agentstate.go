package main

import (
	tea "charm.land/bubbletea/v2"
)

// OSC 7501 is herdr's Program Status Protocol: a pane's program reports
// whether it is working, done or waiting on the user. The TUI uses it so a
// chat in a herdr pane shows its unread state like an agent: idle when all
// is read, done when there's unread, blocked when an unread message
// mentions us (or is a private message). It is always
// written: herdr doesn't reliably set HERDR_ENV in its panes, and terminals
// that don't know OSC 7501 ignore it, as they do any unknown OSC.

// osc7501 is the escape sequence reporting state to herdr.
func osc7501(state string) string {
	return "\x1b]7501;state=" + state + ":app=yrc\x1b\\"
}

// agentStateFor maps the server's unread counts for the buffer to a state.
// The counts are shared by every client, so reading the channel anywhere
// (web, Emacs, here) brings it back to idle.
func agentStateFor(unread, highlights int) string {
	switch {
	case highlights > 0:
		return "blocked"
	case unread > 0:
		return "done"
	default:
		return "idle"
	}
}

// setState moves the reported state, emitting OSC 7501 if it changed.
//
// herdr treats "done" as plain idle and only shows a pane as done when it
// goes from working (or blocked) to idle while the user isn't looking;
// focusing the pane marks it seen. So new unread from idle is reported as
// a working blip followed by done.
func (m *model) setState(s string) tea.Cmd {
	if !m.report || s == m.agentState {
		return nil
	}
	seq := osc7501(s)
	if s == "done" && m.agentState != "blocked" {
		seq = osc7501("working") + seq
	}
	m.agentState = s
	return tea.Raw(seq)
}
