package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/coder/websocket"
	"golang.org/x/term"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

// maxFetch is the most messages yrcd returns per request.
const maxFetch = 500

// session is a connected client plus the state snapshot it got on hello.
type session struct {
	c    *client
	conn *websocket.Conn
	snap core.Snapshot
}

func (g *cli) connect() (*session, error) {
	c := &client{url: g.URL, token: g.Token}
	conn, snap, err := c.dial(context.Background(), false)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil, fmt.Errorf("no yrc server is running at %s (start one with: yrc server start)", g.URL)
	}
	if err != nil {
		return nil, err
	}
	return &session{c: c, conn: conn, snap: snap}, nil
}

func (s *session) close() { s.conn.Close(websocket.StatusNormalClosure, "") }

// resolve looks up a target, printing hints phrased for the verb on failure.
func (s *session) resolve(arg string, join bool, h hints) (target, error) {
	t, err := resolve(s.snap, arg, join, h)
	if err != nil {
		fmt.Fprintf(os.Stderr, "yrc: %v\n", err)
		return t, errReported
	}
	return t, nil
}

// shellWords quotes each word as needed, for commands shown in hints.
func shellWords(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shellArg(w)
	}
	return strings.Join(q, " ")
}

// joinHint is how every verb but open suggests joining a channel.
func joinHint(f string) string { return "yrc join " + f }

func (s *session) netByID(id int64) core.Network {
	for _, n := range s.snap.Networks {
		if n.ID == id {
			return n
		}
	}
	return core.Network{}
}

// fetch runs a request whose reply is a list of events.
func (s *session) fetch(op string, args map[string]any) ([]store.Event, error) {
	data, err := s.c.call(s.conn, op, args)
	if err != nil {
		return nil, err
	}
	var evs []store.Event
	if len(data) > 0 {
		if err := json.Unmarshal(data, &evs); err != nil {
			return nil, err
		}
	}
	return evs, nil
}

// fetchBack fetches up to limit events, newest last, paging backwards past
// yrcd's per-request cap. key is the request's upper-bound argument and
// bound turns the oldest event of a page into its value for the next page
// ("upto" is inclusive, "before" exclusive).
// A limit <= 0 means all of them.
func (s *session) fetchBack(op string, args map[string]any, key string, bound func(oldest int64) int64, limit int) ([]store.Event, error) {
	var out []store.Event
	for limit <= 0 || len(out) < limit {
		page := maxFetch
		if limit > 0 {
			page = min(limit-len(out), maxFetch)
		}
		args["limit"] = page
		evs, err := s.fetch(op, args)
		if err != nil {
			return nil, err
		}
		out = append(evs, out...)
		next := int64(0)
		if len(evs) > 0 {
			next = bound(evs[0].ID)
		}
		if len(evs) < page || next <= 0 { // yrcd reads a bound <= 0 as "no bound"
			break
		}
		args[key] = next
	}
	return out, nil
}

// ---- output ----

// jsonEvent is the --json form of an event: the API's event plus names, so
// a script doesn't need a second lookup.
type jsonEvent struct {
	Network    string `json:"network"`
	BufferName string `json:"buffer_name"`
	store.Event
}

type printer struct {
	json    bool
	network string
	buffer  string
	lastID  int64
}

func (p *printer) print(ev store.Event) {
	if ev.ID != 0 && ev.ID <= p.lastID {
		return
	}
	p.lastID = max(p.lastID, ev.ID)
	if p.json {
		b, _ := json.Marshal(jsonEvent{Network: p.network, BufferName: p.buffer, Event: ev})
		fmt.Println(string(b))
		return
	}
	lipgloss.Fprintln(os.Stdout, formatEvent(ev))
}

// Send makes printer a sink for client.run (yrc log -f).
func (p *printer) Send(msg tea.Msg) {
	switch msg := msg.(type) {
	case historyMsg:
		for _, ev := range msg {
			p.print(ev)
		}
	case eventMsg:
		p.print(store.Event(msg))
	case statusMsg:
		if msg != "connected" {
			fmt.Fprintln(os.Stderr, "yrc:", string(msg))
		}
	case noticeMsg:
		fmt.Fprintln(os.Stderr, "yrc:", string(msg))
	}
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// listed returns the snapshot's channels and private chats in listing order.
func listed(snap core.Snapshot) []core.BufferView {
	order := map[int64]int{}
	for i, n := range snap.Networks {
		order[n.ID] = i
	}
	var out []core.BufferView
	for _, b := range snap.Buffers {
		if b.Kind != "server" {
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Network != b.Network {
			return order[a.Network] < order[b.Network]
		}
		if a.Kind != b.Kind {
			return a.Kind == "channel"
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return out
}

// ---- ls ----

type lsCmd struct {
	JSON bool `help:"Print one JSON object per channel or private chat."`
}

func (l lsCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	if !l.JSON {
		printBuffers(os.Stdout, s.snap)
		return nil
	}
	for _, b := range listed(s.snap) {
		n := s.netByID(b.Network)
		out, _ := json.Marshal(map[string]any{
			"network": n.Name, "network_status": n.Status, "name": b.Name, "kind": b.Kind,
			"joined": b.Joined, "unread": b.Unread, "highlights": b.Highlights, "members": len(b.Members),
			"notify": b.Notify,
		})
		fmt.Println(string(out))
	}
	return nil
}

// ---- unread ----

type unreadCmd struct {
	Target string `arg:"" optional:"" help:"Only this channel or private chat."`
	Mark   bool   `help:"Mark what's printed as read (by default unread only looks; see yrc mark)."`
	Limit  int    `short:"n" default:"100" help:"At most this many messages per buffer."`
	JSON   bool   `help:"Print one JSON object per message."`
}

func (u *unreadCmd) hints() hints {
	cmd := func(f string) string {
		if u.Mark {
			return "yrc unread --mark " + f
		}
		return "yrc unread " + f
	}
	return hints{rerun: cmd, nick: cmd, join: joinHint}
}

func (u *unreadCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()

	bufs := unreadBuffers(s.snap, nil)
	if u.Target != "" {
		t, err := s.resolve(u.Target, false, u.hints())
		if err != nil {
			return err
		}
		if t.buf == nil {
			bufs = nil // a new private chat: nothing to read
		} else {
			bufs = unreadBuffers(s.snap, t.buf)
		}
	}
	limit := max(u.Limit, 1)
	// The cursor is the newest event when we connected. Only unreads up to
	// it are shown, so "mark up to the cursor" marks exactly what was shown
	// (plus older ones cut off by -n) and nothing that arrives later. The
	// buffers' unread counts come from the same snapshot, so a buffer that
	// had nothing unread then has nothing <= cursor to show now either.
	cursor := s.snap.LastID

	printed, truncated := 0, false
	for _, b := range bufs {
		if b.Unread == 0 {
			continue
		}
		evs, err := s.fetchBack("unread", map[string]any{"buffer": b.ID, "upto": cursor}, "upto",
			func(oldest int64) int64 { return oldest - 1 }, limit)
		if err != nil {
			return err
		}
		if len(evs) == 0 {
			continue
		}
		n := s.netByID(b.Network)
		if len(evs) < b.Unread {
			truncated = true
		}
		if !u.JSON {
			if printed > 0 {
				fmt.Println()
			}
			head := bold.Render(b.Name) + dim.Render(" · "+n.Name+"  ") + unreadText(b)
			if len(evs) < b.Unread {
				head += dim.Render(fmt.Sprintf("  (showing the last %d)", len(evs)))
			}
			lipgloss.Fprintln(os.Stdout, head)
		}
		p := &printer{json: u.JSON, network: n.Name, buffer: b.Name}
		for _, ev := range evs {
			p.print(ev)
		}
		printed++
	}

	switch {
	case printed == 0:
		if !u.JSON && isTerminal(os.Stdout) {
			fmt.Fprintln(os.Stderr, "no unread messages")
		}
	case u.Mark:
		return s.markUpTo(bufs, u.Target != "", cursor)
	case isTerminal(os.Stderr):
		target := ""
		if u.Target != "" {
			target = shellArg(u.Target) + " "
		}
		fmt.Fprintf(os.Stderr, "\nto mark these read: yrc mark %s--upto %d\n", target, cursor)
		if truncated {
			fmt.Fprintln(os.Stderr, "  (some older unread messages weren't shown; marking includes them. -n shows more)")
		}
	}
	return nil
}

// unreadBuffers is what yrc unread reads: the given target, or every
// listed buffer except ignored ones.
func unreadBuffers(snap core.Snapshot, target *core.BufferView) []core.BufferView {
	if target != nil {
		return []core.BufferView{*target}
	}
	var out []core.BufferView
	for _, b := range listed(snap) {
		if !ignored(b) {
			out = append(out, b)
		}
	}
	return out
}

// markUpTo marks buffers read up to event ID upto: all of them in one
// request, or, when single is set, just bufs[0].
func (s *session) markUpTo(bufs []core.BufferView, single bool, upto int64) error {
	if single {
		_, err := s.c.call(s.conn, "mark_read", map[string]any{"buffer": bufs[0].ID, "event_id": upto})
		return err
	}
	_, err := s.c.call(s.conn, "mark_all_read", map[string]any{"upto": upto})
	return err
}

// ---- mark ----

type markCmd struct {
	Target string `arg:"" optional:"" help:"Only this channel or private chat."`
	Upto   int64  `help:"Only up to this message ID, as printed by yrc unread, so anything newer stays unread. Without it: everything up to now."`
}

func (m *markCmd) hints() hints {
	cmd := func(f string) string {
		if m.Upto > 0 {
			return fmt.Sprintf("yrc mark %s --upto %d", f, m.Upto)
		}
		return "yrc mark " + f
	}
	return hints{rerun: cmd, nick: cmd, join: func(string) string { return "" }}
}

func (m *markCmd) Run(g *cli) error {
	if m.Upto < 0 {
		return errors.New("--upto must be a message ID")
	}
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	upto := m.Upto
	if upto == 0 {
		upto = s.snap.LastID // "now", as of connecting
	}
	what := "everything"
	bufs := []core.BufferView(nil)
	if m.Target != "" {
		t, err := s.resolve(m.Target, false, m.hints())
		if err != nil {
			return err
		}
		if t.buf == nil {
			return nil // a new private chat: nothing to mark
		}
		bufs, what = []core.BufferView{*t.buf}, t.buf.Name
	}
	if err := s.markUpTo(bufs, m.Target != "", upto); err != nil {
		return err
	}
	if isTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "marked %s read up to %d\n", what, upto)
	}
	return nil
}

// ---- ignore / unignore ----

type ignoreCmd struct {
	Target string `arg:"" help:"Channel or private chat to leave out of yrc unread and activity notices."`
}

func (c *ignoreCmd) hints() hints {
	cmd := func(f string) string { return "yrc ignore " + f }
	return hints{rerun: cmd, nick: cmd, join: func(string) string { return "" }}
}

func (c *ignoreCmd) Run(g *cli) error {
	return setNotify(g, c.Target, store.NotifyNone, c.hints())
}

type unignoreCmd struct {
	Target string `arg:"" help:"Channel or private chat to include in yrc unread and activity notices again."`
}

func (c *unignoreCmd) hints() hints {
	cmd := func(f string) string { return "yrc unignore " + f }
	return hints{rerun: cmd, nick: cmd, join: func(string) string { return "" }}
}

func (c *unignoreCmd) Run(g *cli) error {
	return setNotify(g, c.Target, store.NotifyAll, c.hints())
}

// setNotify sets a buffer's notify level, doing nothing if it's already set.
func setNotify(g *cli, arg, level string, h hints) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(arg, false, h)
	if err != nil {
		return err
	}
	if t.buf == nil {
		return fmt.Errorf("there's no private chat with %s", t.name)
	}
	cur := t.buf.Notify
	if cur == "" {
		cur = store.NotifyAll
	}
	if cur == level {
		fmt.Println(notifyMessage(t.buf.Name, level, true))
		return nil
	}
	if _, err := s.c.call(s.conn, "set_notify", map[string]any{"buffer": t.buf.ID, "notify": level}); err != nil {
		return err
	}
	fmt.Println(notifyMessage(t.buf.Name, level, false))
	return nil
}

// notifyMessage confirms a buffer's notify level, set now or already.
func notifyMessage(name, level string, already bool) string {
	switch {
	case level == store.NotifyNone && already:
		return "already ignoring " + name
	case level == store.NotifyNone:
		return "ignoring " + name
	case already:
		return "not ignoring " + name
	default:
		return "no longer ignoring " + name
	}
}

// ---- send ----

type sendCmd struct {
	Me     bool     `help:"Send as an action, like /me."`
	Target string   `arg:"" help:"Channel or private chat (@nick) to send to."`
	Text   []string `arg:"" optional:"" passthrough:"" help:"The message. Without it, each line of standard input is sent as a message."`
}

// Bursts beyond this many lines are paced, so the IRC server doesn't
// throttle or disconnect us.
const (
	sendBurst = 4
	sendPace  = time.Second
)

// hints rewrite the whole send command, keeping the message, so the
// suggestion can be run as is.
func (sc *sendCmd) hints() hints {
	cmd := func(f string) string {
		line := "yrc send "
		if sc.Me {
			line += "--me "
		}
		line += f
		if len(sc.Text) > 0 {
			line += " " + shellWords(sc.Text)
		}
		return line
	}
	return hints{rerun: cmd, nick: cmd, join: joinHint}
}

func (sc *sendCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(sc.Target, false, sc.hints())
	if err != nil {
		return err
	}
	if t.net.Status != "connected" {
		return fmt.Errorf("network %s is %s", t.net.Name, t.net.Status)
	}
	if t.kind == "channel" && !t.buf.Joined {
		return fmt.Errorf("not in %s; to join it: yrc join %s", t.name, strings.TrimPrefix(t.name, "#"))
	}
	buf := t.buf
	if buf == nil { // new private chat
		if buf, err = s.c.callBuffer(s.conn, "open", map[string]any{"network": t.net.ID, "target": t.name}); err != nil {
			return err
		}
	}

	var lines []string
	switch {
	case len(sc.Text) > 0:
		lines = []string{strings.Join(sc.Text, " ")}
	case isTerminal(os.Stdin):
		return errors.New("no message: give it as arguments, or pipe it in")
	default:
		if lines, err = readLines(os.Stdin); err != nil {
			return err
		}
	}

	sent := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if sent >= sendBurst {
			time.Sleep(sendPace)
		}
		if _, err := s.c.call(s.conn, "send", map[string]any{"buffer": buf.ID, "text": line, "action": sc.Me}); err != nil {
			return fmt.Errorf("after %d sent: %w", sent, err)
		}
		sent++
	}
	if sent == 0 {
		return errors.New("no message: input was empty")
	}
	return nil
}

func readLines(r io.Reader) ([]string, error) {
	var lines []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines, sc.Err()
}

// ---- log ----

type logCmd struct {
	Target string `arg:"" help:"Channel or private chat."`
	Lines  int    `short:"n" help:"How many lines to print (default 50). With --since, all lines since then are printed. With -f, at most 500."`
	Since  string `help:"Print everything since this time: RFC3339, a date and time like '2026-12-31 10:00', a unix timestamp, or a duration ago like 2h or 30m."`
	Follow bool   `short:"f" help:"Keep printing new messages as they arrive, until interrupted."`
	JSON   bool   `help:"Print one JSON object per line."`
}

func (l *logCmd) hints() hints {
	cmd := func(f string) string {
		if l.Follow {
			return "yrc log -f " + f
		}
		return "yrc log " + f
	}
	return hints{rerun: cmd, nick: cmd, join: joinHint}
}

func (l *logCmd) Run(g *cli) error {
	if l.Lines < 0 {
		return errors.New("-n must be a positive number")
	}
	var sinceMs int64
	if l.Since != "" {
		var err error
		if sinceMs, err = parseSince(l.Since, time.Now()); err != nil {
			return err
		}
	}
	s, err := g.connect()
	if err != nil {
		return err
	}
	t, err := s.resolve(l.Target, false, l.hints())
	if err != nil {
		s.close()
		return err
	}
	if t.buf == nil {
		s.close()
		return fmt.Errorf("no conversation with %s yet", t.name)
	}
	// --since always means everything from that time on, not a line count.
	n := l.Lines
	switch {
	case l.Follow && sinceMs > 0:
		n = maxFetch
	case l.Follow && n == 0:
		n = 50
	case !l.Follow && sinceMs > 0:
		n = 0 // all of them
	case !l.Follow && n == 0:
		n = 50
	}
	p := &printer{json: l.JSON, network: t.net.Name, buffer: t.buf.Name}
	args := map[string]any{"buffer": t.buf.ID}
	if sinceMs > 0 {
		args["since_time"] = sinceMs
	}

	if !l.Follow {
		defer s.close()
		evs, err := s.fetchBack("history", args, "before",
			func(oldest int64) int64 { return oldest }, n)
		if err != nil {
			return err
		}
		for _, ev := range evs {
			p.print(ev)
		}
		return nil
	}
	// With --since, print the whole range first; the follow loop below then
	// picks up anything that arrived while we were printing it.
	if sinceMs > 0 {
		evs, err := s.fetchBack("history", args, "before",
			func(oldest int64) int64 { return oldest }, 0)
		if err != nil {
			s.close()
			return err
		}
		for _, ev := range evs {
			p.print(ev)
		}
	}
	// Follow: reuse the TUI's connection loop (history, live events,
	// reconnect and resume) with the printer as its sink. Runs until killed.
	s.c.bufID, s.c.netID, s.c.bufName, s.c.historyLimit = t.buf.ID, t.buf.Network, t.buf.Name, min(n, maxFetch)
	s.c.historySince = sinceMs
	s.c.run(p, s.conn)
	return nil
}

// ---- names ----

type namesCmd struct {
	Channel string `arg:"" help:"Channel to list."`
	JSON    bool   `help:"Print one JSON object per member."`
}

func (n *namesCmd) hints() hints {
	return hints{
		rerun: func(f string) string { return "yrc names " + f },
		nick:  func(string) string { return "" }, // a nick has no names
		join:  joinHint,
	}
}

func (n *namesCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(n.Channel, false, n.hints())
	if err != nil {
		return err
	}
	if t.kind != "channel" {
		return fmt.Errorf("%s is a private chat, not a channel", t.name)
	}
	if !t.buf.Joined {
		if t.net.Status != "connected" {
			return fmt.Errorf("network %s is %s; names are known only while in the channel", t.net.Name, t.net.Status)
		}
		return fmt.Errorf("not in %s, so its names aren't known; to join it: %s", t.buf.Name, joinHint(shellArg(n.Channel)))
	}

	members := sortMembers(t.buf.Members)
	switch {
	case n.JSON:
		for _, m := range members {
			out, _ := json.Marshal(map[string]string{"nick": m.Nick, "prefix": m.Prefix})
			fmt.Println(string(out))
		}
	case isTerminal(os.Stdout):
		lipgloss.Fprintln(os.Stdout, bold.Render(t.buf.Name)+dim.Render(" · "+t.net.Name+"  ")+memberSummary(members))
		width, _, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil || width <= 0 {
			width = 80
		}
		for _, line := range columns(memberNames(members), width) {
			fmt.Println(line)
		}
	default: // piped: one per line, easy to grep or count
		for _, name := range memberNames(members) {
			fmt.Println(name)
		}
	}
	return nil
}

// prefixRank orders status prefixes from most to least privileged (owner,
// admin, op, halfop, voice). Unknown prefixes sort after these.
const prefixRank = "~&@%+"

func rank(m core.Member) int {
	if m.Prefix == "" {
		return len(prefixRank) + 1
	}
	if i := strings.IndexByte(prefixRank, m.Prefix[0]); i >= 0 {
		return i
	}
	return len(prefixRank)
}

// sortMembers orders members like /names: by status, then nick.
func sortMembers(ms []core.Member) []core.Member {
	out := append([]core.Member(nil), ms...)
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		return strings.ToLower(out[i].Nick) < strings.ToLower(out[j].Nick)
	})
	return out
}

// memberNames shows each member with its highest status prefix, like "@bob".
func memberNames(ms []core.Member) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Prefix[:min(1, len(m.Prefix))] + m.Nick
	}
	return out
}

func memberSummary(ms []core.Member) string {
	ops, voiced := 0, 0
	for _, m := range ms {
		switch {
		case strings.ContainsAny(m.Prefix, "~&@%"):
			ops++
		case strings.Contains(m.Prefix, "+"):
			voiced++
		}
	}
	s := plural(len(ms), "member")
	var parts []string
	if ops > 0 {
		parts = append(parts, plural(ops, "op"))
	}
	if voiced > 0 {
		parts = append(parts, fmt.Sprintf("%d voiced", voiced))
	}
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	return dim.Render(s)
}

// columns lays names out in as many equal-width columns as fit in width,
// filling down each column first, like ls.
func columns(names []string, width int) []string {
	if len(names) == 0 {
		return nil
	}
	colw := 0
	for _, n := range names {
		colw = max(colw, lipgloss.Width(n)+2)
	}
	cols := max(1, width/colw)
	rows := (len(names) + cols - 1) / cols
	lines := make([]string, rows)
	for r := 0; r < rows; r++ {
		var b strings.Builder
		for c := 0; c < cols; c++ {
			i := c*rows + r
			if i >= len(names) {
				break
			}
			b.WriteString(pad(names[i], colw))
		}
		lines[r] = strings.TrimRight(b.String(), " ")
	}
	return lines
}

// ---- join / part ----

type joinCmd struct {
	Channel string `arg:"" help:"Channel to join; the # is optional."`
}

func (j *joinCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(j.Channel, true, hints{
		rerun: joinHint,
		nick:  func(f string) string { return "yrc open " + f },
		join:  joinHint,
	})
	if err != nil {
		return err
	}
	if t.buf != nil && t.buf.Joined {
		fmt.Printf("already in %s\n", t.buf.Name)
		return nil
	}
	buf, err := s.c.callBuffer(s.conn, "join", map[string]any{"network": t.net.ID, "channel": t.name})
	if err != nil {
		return err
	}
	if t.net.Status != "connected" {
		fmt.Printf("%s will be joined when %s reconnects\n", buf.Name, t.net.Name)
		return nil
	}
	if b, ok := s.c.seenBufs[buf.ID]; ok && b.Joined {
		fmt.Printf("joined %s\n", buf.Name)
		return nil
	}
	// Wait for the server to confirm, or to say why not.
	err = s.c.waitFor(s.conn, 15*time.Second, func(f frame) (bool, error) {
		switch f.Type {
		case "buffer":
			var b core.BufferView
			return json.Unmarshal(f.Data, &b) == nil && b.ID == buf.ID && b.Joined, nil
		case "event":
			var ev store.Event
			if json.Unmarshal(f.Data, &ev) == nil && ev.BufferID == buf.ID && ev.Kind == "error" {
				return true, fmt.Errorf("can't join %s: %s", buf.Name, ev.Text)
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("joined %s\n", buf.Name)
	return nil
}

type partCmd struct {
	Channel string   `arg:"" help:"Channel to leave."`
	Reason  []string `arg:"" optional:"" passthrough:"" help:"Optional part message."`
}

func (pc *partCmd) hints() hints {
	none := func(string) string { return "" } // nothing to leave
	return hints{
		rerun: func(f string) string {
			if len(pc.Reason) > 0 {
				return "yrc part " + f + " " + shellWords(pc.Reason)
			}
			return "yrc part " + f
		},
		nick: none,
		join: none,
	}
}

func (pc *partCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(pc.Channel, false, pc.hints())
	if err != nil {
		return err
	}
	if t.kind != "channel" {
		return fmt.Errorf("%s is a private chat, not a channel", t.name)
	}
	if _, err := s.c.call(s.conn, "part", map[string]any{"buffer": t.buf.ID, "text": strings.Join(pc.Reason, " ")}); err != nil {
		return err
	}
	if t.net.Status != "connected" {
		fmt.Printf("%s won't be joined when %s reconnects\n", t.buf.Name, t.net.Name)
		return nil
	}
	if b, ok := s.c.seenBufs[t.buf.ID]; ok && !b.Joined {
		// Already confirmed while we waited for the reply.
	} else if t.buf.Joined && t.net.Status == "connected" {
		err = s.c.waitFor(s.conn, 10*time.Second, func(f frame) (bool, error) {
			var b core.BufferView
			return f.Type == "buffer" && json.Unmarshal(f.Data, &b) == nil && b.ID == t.buf.ID && !b.Joined, nil
		})
		if err != nil {
			return err
		}
	}
	fmt.Printf("left %s\n", t.buf.Name)
	return nil
}

type rmCmd struct {
	Target string `arg:"" help:"Channel (left already) or private chat to remove."`
}

func (rc *rmCmd) hints() hints {
	return hints{
		rerun: func(f string) string { return "yrc rm " + f },
		nick:  func(f string) string { return "yrc rm " + f },
		join:  func(string) string { return "" }, // nothing to remove
	}
}

func (rc *rmCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(rc.Target, false, rc.hints())
	if err != nil {
		return err
	}
	if t.buf == nil {
		return fmt.Errorf("there's no private chat with %s", t.name)
	}
	if t.buf.Joined {
		return fmt.Errorf("you're in %s; leave it first: yrc part %s", t.buf.Name, shellArg(rc.Target))
	}
	if _, err := s.c.call(s.conn, "remove", map[string]any{"buffer": t.buf.ID}); err != nil {
		return err
	}
	fmt.Printf("removed %s\n", t.buf.Name)
	return nil
}
