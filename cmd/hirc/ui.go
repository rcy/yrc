package main

import (
	"hash/fnv"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"hirc/internal/store"
)

var (
	dim       = lipgloss.NewStyle().Faint(true)
	bold      = lipgloss.NewStyle().Bold(true)
	errStyle  = lipgloss.NewStyle().Foreground(lipgloss.Red)
	header    = lipgloss.NewStyle().Reverse(true)
	warn      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Yellow)
	nickHues  = []string{"1", "2", "3", "4", "5", "6", "9", "10", "11", "12", "13", "14"}
	msgKinds  = map[string]bool{"privmsg": true, "notice": true, "action": true}
	localKind = "local" // client-side notices; never sent by the server
)

type model struct {
	c      *client
	title  string
	status string
	joined bool

	events []store.Event
	lastID int64 // newest server event in events

	vp viewport.Model
	in textinput.Model
	w  int
}

func newModel(c *client, title string) *model {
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
	in.Prompt = "> "
	in.Placeholder = "message  (/me action, /join, ctrl+c quits)"
	return &model{c: c, title: title, status: "connecting…", vp: vp, in: in}
}

func (m *model) Init() tea.Cmd { return m.in.Focus() }

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w = msg.Width
		m.vp.SetWidth(msg.Width)
		m.vp.SetHeight(max(1, msg.Height-2)) // header + input
		m.in.SetWidth(max(1, msg.Width-3))
		m.render()
		return m, nil

	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c", "ctrl+d":
			return m, tea.Quit
		case "enter":
			return m, m.submit()
		case "pgup", "pgdown", "up", "down":
			var cmd tea.Cmd
			m.vp, cmd = m.vp.Update(msg)
			return m, cmd
		}
		var cmd tea.Cmd
		m.in, cmd = m.in.Update(msg)
		return m, cmd

	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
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
		m.afterNewEvents()

	case eventMsg:
		if msg.ID > m.lastID {
			m.events = append(m.events, store.Event(msg))
			m.afterNewEvents()
		}

	case statusMsg:
		m.status = string(msg)

	case joinedMsg:
		m.joined = bool(msg)

	case noticeMsg:
		m.events = append(m.events, store.Event{Kind: localKind, Text: string(msg), Time: time.Now().UnixMilli()})
		m.render()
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
	// Showing it on screen counts as reading it.
	if m.lastID > 0 {
		go m.c.markRead(m.lastID)
	}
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
		go m.c.send(text[4:], true)
		return nil
	case text == "/quit":
		return tea.Quit
	case text == "/join":
		go m.c.join()
		return nil
	case strings.HasPrefix(text, "/"):
		return func() tea.Msg {
			return noticeMsg("unknown command (only /me, /join, /quit; use // to send a leading /)")
		}
	}
	go m.c.send(text, false)
	return nil
}

func (m *model) render() {
	atBottom := m.vp.AtBottom()
	lines := make([]string, 0, len(m.events))
	for _, ev := range m.events {
		lines = append(lines, formatEvent(ev))
	}
	m.vp.SetContentLines(lines)
	if atBottom {
		m.vp.GotoBottom()
	}
}

func (m *model) View() tea.View {
	title := " " + m.title + "  "
	if !m.joined && m.status == "connected" {
		title += warn.Render("not joined — /join to rejoin") + "  "
	}
	title += dim.Render(m.status)
	if pad := m.w - lipgloss.Width(title); pad > 0 {
		title += strings.Repeat(" ", pad)
	}
	v := tea.NewView(header.Render(title) + "\n" + m.vp.View() + "\n" + m.in.View())
	v.AltScreen = true
	v.WindowTitle = m.title
	return v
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
