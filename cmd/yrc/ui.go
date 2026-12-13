package main

import (
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/rcy/yrc/internal/store"
)

var (
	dim       = lipgloss.NewStyle().Faint(true)
	bold      = lipgloss.NewStyle().Bold(true)
	errStyle  = lipgloss.NewStyle().Foreground(lipgloss.Red)
	warn      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Yellow)
	nickHues  = []string{"1", "2", "3", "4", "5", "6", "9", "10", "11", "12", "13", "14"}
	msgKinds  = map[string]bool{"privmsg": true, "notice": true, "action": true}
	localKind = "local" // client-side notices; never sent by the server
)

type model struct {
	c         *client
	title     string
	kind      string // channel | query
	status    string // yrc <-> yrcd connection
	netStatus string // yrcd <-> IRC network
	joined    bool
	joining   bool // we asked to join and are waiting for the server
	leaving   bool // /part sent; exiting shortly

	// Messages count as seen only while the terminal is focused and the
	// view is scrolled to the bottom. Terminals that don't report focus
	// never send BlurMsg, so focused stays true for them.
	focused    bool
	lastMarked int64 // newest event ID reported to yrcd as read

	events []store.Event
	lastID int64 // newest server event in events

	// divider draws a "new" line before the first event after this ID,
	// marking what arrived while we were away. 0 means no line.
	divider int64

	vp viewport.Model
	in textinput.Model
	w  int

	report     bool   // emit OSC 7501 state for herdr
	agentState string // last state reported
	unread     int    // server's unread count for this buffer
	highlights int    // ...and how many of those mention us
}

func newModel(c *client, title, kind string) *model {
	vp := viewport.New()
	vp.SoftWrap = true
	// Only non-printing keys scroll, so typing never moves the view.
	vp.KeyMap = viewport.KeyMap{
		PageUp:   key.NewBinding(key.WithKeys("pgup")),
		PageDown: key.NewBinding(key.WithKeys("pgdown")),
		Up:       key.NewBinding(key.WithKeys("up")),
		Down:     key.NewBinding(key.WithKeys("down")),
	}
	in := textinput.New()
	// Use the terminal's own cursor rather than a drawn one, so it looks
	// like it does in a shell (e.g. hollow while the pane is unfocused).
	// See cursorResetMsg for how its style is handed back to the terminal.
	in.SetVirtualCursor(false)
	in.Prompt = "> "
	in.Placeholder = "message  (/me, /join, /part, /exit)"
	return &model{c: c, title: title, kind: kind, status: "connecting…", vp: vp, in: in, focused: true, report: true}
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(m.in.Focus(), m.setState(agentStateFor(m.unread, m.highlights)),
		tea.Tick(50*time.Millisecond, func(time.Time) tea.Msg { return cursorResetMsg{} }))
}

// cursorResetMsg asks the terminal to restore its default cursor style.
// Bubble Tea has no "terminal default" cursor: its first frame always sends
// an explicit shape (DECSCUSR), and after that only sends one when the shape
// changes. Ours never changes, so one reset (ESC [ 0 q) after that first
// frame leaves the terminal's own style, blink and focus handling in charge
// for the rest of the session, and the terminal is left that way on exit.
type cursorResetMsg struct{}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w = msg.Width
		m.vp.SetWidth(msg.Width)
		m.vp.SetHeight(max(1, msg.Height-2)) // header + input
		m.in.SetWidth(max(1, msg.Width-3))
		m.render()
		m.markSeen()
		return m, nil

	case tea.FocusMsg:
		m.focused = true
		m.cameBack() // before markSeen moves past what's new
		m.markSeen()

	case tea.BlurMsg:
		m.focused = false

	case cursorResetMsg:
		return m, tea.Raw("\x1b[0 q")

	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "ctrl+d":
			return m, tea.Quit
		case "enter":
			if m.leaving {
				return m, nil
			}
			return m, m.submit()
		case "pgup", "pgdown", "up", "down":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			m.markSeen() // scrolling back to the bottom catches up
			return m, cmd
		}
		var cmd tea.Cmd
		m.in, cmd = m.in.Update(msg)
		return m, cmd

	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		m.markSeen()
		return m, cmd

	case historyMsg:
		// Keep anything that arrived live while history was loading.
		evs := []store.Event(msg)
		var last int64
		if len(evs) > 0 {
			last = evs[len(evs)-1].ID
		}
		for _, ev := range m.events {
			if ev.ID > last || ev.Kind == localKind {
				evs = append(evs, ev)
			}
		}
		m.events = evs
		if m.divider == 0 {
			m.divider = unreadDivider(evs, m.unread)
		}
		m.afterNewEvents()

	case eventMsg:
		if msg.Kind == "error" {
			m.joining = false // e.g. banned/invite-only; the event says why
		}
		if msg.ID > m.lastID {
			m.events = append(m.events, store.Event(msg))
			m.afterNewEvents()
		}

	case statusMsg:
		m.status = string(msg)

	case joinedMsg:
		m.joined = bool(msg)
		if m.joined {
			m.joining = false
		}

	case unreadMsg:
		m.unread, m.highlights = msg.unread, msg.highlights
		return m, m.setState(agentStateFor(m.unread, m.highlights))

	case netStatusMsg:
		m.netStatus = string(msg)

	case noticeMsg:
		m.events = append(m.events, store.Event{Kind: localKind, Text: string(msg), Time: time.Now().UnixMilli()})
		m.render()

	default:
		// Everything else is the input's: a terminal paste (tea.PasteMsg;
		// line breaks become spaces, so a multi-line paste lands as one
		// line to review before enter), the clipboard read behind ctrl+v
		// (the input's own message).
		var cmd tea.Cmd
		m.in, cmd = m.in.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) afterNewEvents() {
	for _, ev := range m.events {
		if ev.ID > m.lastID {
			m.lastID = ev.ID
		}
	}
	m.render()
	m.markSeen()
}

// unseen counts messages from others newer than what we've marked read.
func (m *model) unseen() int {
	n := 0
	for i := len(m.events) - 1; i >= 0; i-- {
		ev := m.events[i]
		if ev.ID == 0 {
			continue // local notice, not from the server
		}
		if ev.ID <= m.lastMarked {
			break
		}
		if store.MessageKinds[ev.Kind] && !ev.Self {
			n++
		}
	}
	return n
}

// markSeen reports everything shown as read, if the user can actually see
// the newest messages: terminal focused and view at the bottom.
func (m *model) markSeen() {
	if !m.focused || !m.vp.AtBottom() || m.lastID <= m.lastMarked {
		return
	}
	m.lastMarked = m.lastID
	go m.c.markRead(m.lastID)
}

func (m *model) submit() tea.Cmd {
	text := m.in.Value()
	m.in.SetValue("")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	switch {
	case strings.HasPrefix(text, "//"):
		text = text[1:]
	case strings.HasPrefix(text, "/me "):
		m.caughtUp()
		go m.c.send(text[4:], true)
		return nil
	case text == "/exit":
		return tea.Quit
	case text == "/part" || strings.HasPrefix(text, "/part "):
		if m.kind != "channel" {
			return func() tea.Msg { return noticeMsg("/part only works in a channel; to leave: /exit") }
		}
		// Part, linger a second so the part (or an error) shows, then exit.
		m.leaving, m.joining = true, false
		m.in.Placeholder = "parted, exiting…"
		go m.c.part(strings.TrimSpace(strings.TrimPrefix(text, "/part")))
		return tea.Tick(time.Second, func(time.Time) tea.Msg { return tea.Quit() })
	case text == "/quit" || strings.HasPrefix(text, "/quit "):
		// In most IRC clients /quit disconnects from the network. yrc only
		// ever detaches; network control belongs to yrcd, not this client.
		return func() tea.Msg {
			return noticeMsg("yrc only detaches; the yrc server stays connected to the network. To leave: /exit or ctrl+c")
		}
	case text == "/join":
		if m.kind != "channel" {
			return func() tea.Msg { return noticeMsg("/join only works in a channel") }
		}
		m.joining = !m.joined
		go m.c.join()
		return nil
	case strings.HasPrefix(text, "/"):
		return func() tea.Msg {
			return noticeMsg("unknown command (only /me, /join, /part, /exit; use // to send a leading /)")
		}
	}
	m.caughtUp()
	go m.c.send(text, false)
	return nil
}

// cameBack marks where the messages that arrived while we were away
// start; with nothing new, it drops any old line.
func (m *model) cameBack() {
	m.divider = 0
	if m.unseen() > 0 {
		m.divider = m.lastMarked
	}
	m.render()
}

// caughtUp removes the "new" line: sending means we've seen what's above.
func (m *model) caughtUp() {
	if m.divider != 0 {
		m.divider = 0
		m.render()
	}
}

// unreadDivider places the "new" line above the newest unread messages
// from others in evs, or returns 0 if there are none.
func unreadDivider(evs []store.Event, unread int) int64 {
	if unread <= 0 {
		return 0
	}
	n := 0
	for i := len(evs) - 1; i >= 0; i-- {
		if ev := evs[i]; ev.ID != 0 && store.MessageKinds[ev.Kind] && !ev.Self {
			if n++; n == unread {
				return ev.ID - 1 // the line goes right above ev
			}
		}
	}
	if len(evs) > 0 && evs[0].ID > 0 {
		return evs[0].ID - 1 // more unread than history shows
	}
	return 0
}

// newLine is the red divider above messages that arrived while away.
func newLine(width int) string {
	const label = " new "
	width = max(width, 20)
	left := (width - len(label)) / 2
	return errStyle.Render(strings.Repeat("─", left) + label + strings.Repeat("─", width-left-len(label)))
}

func (m *model) render() {
	atBottom := m.vp.AtBottom()
	lines := make([]string, 0, len(m.events)+1)
	drawn := m.divider == 0
	for _, ev := range m.events {
		if !drawn && ev.ID > m.divider {
			lines = append(lines, newLine(m.w))
			drawn = true
		}
		lines = append(lines, formatEvent(ev))
	}
	m.vp.SetContentLines(lines)
	if atBottom {
		m.vp.GotoBottom()
	}
}

func (m *model) View() tea.View {
	v := tea.NewView(m.header() + "\n" + m.vp.View() + "\n" + m.in.View())
	v.AltScreen = true
	v.ReportFocus = true
	v.WindowTitle = m.title
	if c := m.in.Cursor(); c != nil {
		c.Y += 1 + m.vp.Height() // below the header and the viewport
		v.Cursor = c
	}
	return v
}

// header shows the most important thing that's wrong, or that all is well:
// yrcd unreachable > IRC network down > not in the channel > joined.
func (m *model) header() string {
	var state string
	if m.status != "connected" {
		state = bad.Render("○ server " + m.status)
	} else {
		state = bufferStatus(m.kind, m.joined, m.netStatus)
		if m.kind == "channel" && !m.joined && m.joining && m.netStatus == "connected" {
			state = warn.Render("◌ joining…")
		} else if m.kind == "channel" && !m.joined && m.netStatus == "connected" {
			state += dim.Render(" — /join to rejoin")
		}
	}
	line := " " + bold.Render(m.title) + "  " + state
	if n := m.unseen(); n > 0 && !m.vp.AtBottom() {
		line += "  " + warn.Render(fmt.Sprintf("↓ %d new", n))
	}
	if lipgloss.Width(line) > m.w && m.w > 0 {
		line = lipgloss.NewStyle().MaxWidth(m.w).Render(line)
	}
	return line
}

func formatEvent(ev store.Event) string {
	t := time.UnixMilli(ev.Time)
	stamp := t.Format("15:04")
	if y, mo, d := time.Now().Date(); t.Year() != y || t.Month() != mo || t.Day() != d {
		stamp = t.Format("Jan 02 15:04")
	}
	prefix := dim.Render(stamp) + " "
	n := ev.Nick
	switch ev.Kind {
	case "privmsg":
		return prefix + nick(ev, "<"+n+">") + " " + ev.Text
	case "notice":
		return prefix + nick(ev, "-"+n+"-") + " " + ev.Text
	case "action":
		return prefix + nick(ev, "* "+n) + " " + ev.Text
	case localKind, "error":
		return prefix + errStyle.Render(ev.Text)
	}
	var s string
	switch ev.Kind {
	case "join":
		s = "→ " + n + " joined"
	case "part":
		s = "← " + n + " left" + paren(ev.Text)
	case "quit":
		s = "← " + n + " quit" + paren(ev.Text)
	case "kick":
		s = "← " + ev.Data["target"] + " was kicked by " + n + paren(ev.Text)
	case "nick":
		s = n + " is now " + ev.Data["new_nick"]
	case "topic":
		s = n + " set the topic: " + ev.Text
	case "mode":
		s = n + " sets mode " + ev.Text
	default:
		s = strings.TrimSpace(n + " " + ev.Text)
	}
	return prefix + dim.Render(s)
}

func nick(ev store.Event, s string) string {
	if ev.Self {
		return bold.Render(s)
	}
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(ev.Nick)))
	return lipgloss.NewStyle().Foreground(lipgloss.Color(nickHues[h.Sum32()%uint32(len(nickHues))])).Render(s)
}

func paren(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
