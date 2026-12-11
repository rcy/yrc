// Package core owns the daemon's state and is the single writer for events.
//
// Every mutation (state change or event append) happens while holding Core.mu,
// and is published to the hub before the lock is released. That gives two
// guarantees the client API relies on:
//
//   - event IDs are published in strictly increasing order, and
//   - Attach can take a state snapshot and subscribe to the hub atomically,
//     so a client misses nothing and sees nothing twice.
//
// Clients learn state (networks, buffers, topics, members, read markers) from
// the snapshot plus "patch" messages, and see the chat log as "event"
// messages. Events are for display; they are never needed to derive state.
package core

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"yrc/internal/hub"
	"yrc/internal/store"
)

// Conn is the outbound side of an IRC connection, implemented by irc.Network.
type Conn interface {
	Privmsg(target, text string) error
	Action(target, text string) error
	Join(channel string) error
	Part(channel, reason string) error
	Raw(line string) error
	// HasEcho reports whether the server echoes our own messages back
	// (IRCv3 echo-message). If not, Core logs sent messages itself.
	HasEcho() bool
}

type Network struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Nick   string `json:"nick"`
	Status string `json:"status"` // disconnected | connecting | connected
}

type Member struct {
	Nick   string `json:"nick"`
	Prefix string `json:"prefix,omitempty"` // e.g. "@", "+", "@+" with multi-prefix
}

type Buffer struct {
	store.Buffer
	Joined  bool
	Topic   string
	members map[string]*Member // keyed by casefolded nick

	// Messages from others after the read marker, and how many of those
	// are highlights. Kept current by Emit and markRead.
	unread, highlights int
}

// BufferView is the JSON form of a Buffer.
type BufferView struct {
	ID      int64    `json:"id"`
	Network int64    `json:"network"`
	Name    string   `json:"name"`
	Kind    string   `json:"kind"`
	Joined  bool     `json:"joined"`
	Topic   string   `json:"topic,omitempty"`
	Members []Member `json:"members,omitempty"`
	// Unread messages from others after the read marker; Highlights is
	// the subset that mention us or are private messages.
	Unread     int `json:"unread"`
	Highlights int `json:"highlights"`
}

func (b *Buffer) view(withMembers bool) BufferView {
	v := BufferView{ID: b.ID, Network: b.NetworkID, Name: b.Name, Kind: b.Kind, Joined: b.Joined, Topic: b.Topic,
		Unread: b.unread, Highlights: b.highlights}
	if withMembers {
		v.Members = b.memberList()
	}
	return v
}

func (b *Buffer) memberList() []Member {
	out := make([]Member, 0, len(b.members))
	for _, m := range b.members {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Nick) < strings.ToLower(out[j].Nick) })
	return out
}

type netState struct {
	Network
	conn      Conn
	casemap   string
	chantypes string
	buffers   map[string]*Buffer // keyed by casefolded name
}

type Core struct {
	mu      sync.Mutex
	store   *store.Store
	hub     *hub.Hub
	nets    map[int64]*netState
	bufs    map[int64]*Buffer
	lastID  int64
	markers map[int64]int64
}

func New(st *store.Store, h *hub.Hub) (*Core, error) {
	last, err := st.MaxEventID()
	if err != nil {
		return nil, err
	}
	markers, err := st.ReadMarkers()
	if err != nil {
		return nil, err
	}
	return &Core{store: st, hub: h, nets: map[int64]*netState{}, bufs: map[int64]*Buffer{}, lastID: last, markers: markers}, nil
}

// serverBufferName is the buffer that holds server messages for a network.
// "*" can't be a channel or nick, so it never collides.
const serverBufferName = "*"

// AddNetwork registers a network and loads its persisted buffers.
// It returns a handle the IRC side uses to apply updates.
func (c *Core) AddNetwork(name, nick string, conn Conn) (*NetHandle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, err := c.store.EnsureNetwork(name)
	if err != nil {
		return nil, err
	}
	n := &netState{
		Network:   Network{ID: id, Name: name, Nick: nick, Status: "disconnected"},
		conn:      conn,
		casemap:   "rfc1459",
		chantypes: "#&",
		buffers:   map[string]*Buffer{},
	}
	bufs, err := c.store.Buffers(id)
	if err != nil {
		return nil, err
	}
	for _, sb := range bufs {
		b := &Buffer{Buffer: sb, members: map[string]*Member{}}
		if b.unread, b.highlights, err = c.store.UnreadCounts(sb.ID, c.markers[sb.ID]); err != nil {
			return nil, err
		}
		n.buffers[sb.Key] = b
		c.bufs[sb.ID] = b
	}
	c.nets[id] = n
	tx := &Tx{c: c, n: n}
	tx.ServerBuffer()
	c.publish("network", n.Network)
	return &NetHandle{c: c, n: n}, nil
}

// Snapshot is the full client-visible state at a point in the event stream.
type Snapshot struct {
	LastID      int64           `json:"last_id"`
	Networks    []Network       `json:"networks"`
	Buffers     []BufferView    `json:"buffers"`
	ReadMarkers map[int64]int64 `json:"read_markers"`
}

// Attach atomically snapshots state and subscribes to live updates. Every
// event with ID > snap.LastID will arrive on sub; every event <= LastID is
// already in the store.
func (c *Core) Attach() (Snapshot, *hub.Sub) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := Snapshot{LastID: c.lastID, ReadMarkers: map[int64]int64{}}
	for _, n := range c.nets {
		snap.Networks = append(snap.Networks, n.Network)
	}
	sort.Slice(snap.Networks, func(i, j int) bool { return snap.Networks[i].ID < snap.Networks[j].ID })
	for _, b := range c.bufs {
		snap.Buffers = append(snap.Buffers, b.view(true))
	}
	sort.Slice(snap.Buffers, func(i, j int) bool { return snap.Buffers[i].ID < snap.Buffers[j].ID })
	for k, v := range c.markers {
		snap.ReadMarkers[k] = v
	}
	return snap, c.hub.Subscribe()
}

func (c *Core) Detach(sub *hub.Sub) { c.hub.Unsubscribe(sub) }

// publish encodes a {"type", "data"} envelope and fans it out.
// Must be called with c.mu held.
func (c *Core) publish(typ string, data any) {
	b, err := json.Marshal(struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}{typ, data})
	if err != nil {
		log.Printf("core: encode %s: %v", typ, err)
		return
	}
	c.hub.Publish(b)
}

// ---- reads (no lock needed; the store is safe for concurrent reads) ----

func (c *Core) History(bufferID, before int64, limit int) ([]store.Event, error) {
	return c.store.History(bufferID, before, clampLimit(limit))
}

// UnreadMessages returns a buffer's newest unread messages (up to limit),
// oldest first. It doesn't mark them read.
// With upto > 0, only messages with id <= upto are returned, so a client
// can later mark exactly what it showed with MarkAllRead(upto).
func (c *Core) UnreadMessages(bufferID, upto int64, limit int) ([]store.Event, error) {
	c.mu.Lock()
	_, ok := c.bufs[bufferID]
	marker := c.markers[bufferID]
	c.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no such buffer")
	}
	return c.store.UnreadMessages(bufferID, marker, upto, clampLimit(limit))
}

func (c *Core) Search(query string, limit int) ([]store.Event, error) {
	return c.store.Search(query, clampLimit(limit))
}

func (c *Core) EventsBetween(after, upto int64, limit int) ([]store.Event, error) {
	return c.store.EventsBetween(after, upto, limit)
}

func clampLimit(n int) int {
	if n <= 0 || n > 500 {
		return 100
	}
	return n
}

// ---- commands from clients ----

func (c *Core) MarkRead(bufferID, eventID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.bufs[bufferID]
	if !ok {
		return fmt.Errorf("no such buffer")
	}
	return c.markRead(b, min(eventID, c.lastID))
}

// MarkAllRead marks every buffer read up to event ID upto (or up to now if
// upto <= 0). Event IDs are global, so messages that arrive after a client
// listed its unreads have higher IDs and stay unread. upto is capped at the
// newest event, so messages that haven't arrived yet are never pre-marked.
// It returns the ID actually used.
func (c *Core) MarkAllRead(upto int64) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if upto <= 0 || upto > c.lastID {
		upto = c.lastID
	}
	for _, b := range c.bufs {
		if c.markers[b.ID] < upto {
			if err := c.markRead(b, upto); err != nil {
				return upto, err
			}
		}
	}
	return upto, nil
}

// markRead advances a buffer's read marker (never backwards) and refreshes
// its unread counts. Must be called with c.mu held.
func (c *Core) markRead(b *Buffer, eventID int64) error {
	cur, err := c.store.SetReadMarker(b.ID, eventID)
	if err != nil {
		return err
	}
	if c.markers[b.ID] == cur {
		return nil
	}
	c.markers[b.ID] = cur
	c.publish("read_marker", map[string]int64{"buffer": b.ID, "event_id": cur})
	unread, highlights, err := c.store.UnreadCounts(b.ID, cur)
	if err != nil {
		return err
	}
	c.setUnread(b, unread, highlights)
	return nil
}

func (c *Core) setUnread(b *Buffer, unread, highlights int) {
	if b.unread == unread && b.highlights == highlights {
		return
	}
	b.unread, b.highlights = unread, highlights
	c.publish("unread", map[string]any{"buffer": b.ID, "unread": unread, "highlights": highlights})
}

func (c *Core) lookupBuffer(bufferID int64) (*netState, *Buffer, error) {
	b, ok := c.bufs[bufferID]
	if !ok {
		return nil, nil, fmt.Errorf("no such buffer")
	}
	return c.nets[b.NetworkID], b, nil
}

func (c *Core) lookupNetwork(networkID int64) (*netState, error) {
	n, ok := c.nets[networkID]
	if !ok {
		return nil, fmt.Errorf("no such network")
	}
	return n, nil
}

// Send sends a message (or /me action) to a buffer.
func (c *Core) Send(bufferID int64, text string, action bool) error {
	c.mu.Lock()
	n, b, err := c.lookupBuffer(bufferID)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if b.Kind == "server" {
		return fmt.Errorf("can't send to the server buffer; use raw")
	}
	return c.SendTo(n.ID, b.Name, text, action)
}

// SendTo sends to an arbitrary target on a network (e.g. /msg nick text).
func (c *Core) SendTo(networkID int64, target, text string, action bool) error {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if action {
		err = n.conn.Action(target, text)
	} else {
		err = n.conn.Privmsg(target, text)
	}
	if err != nil {
		return err
	}
	if !n.conn.HasEcho() {
		kind := "privmsg"
		if action {
			kind = "action"
		}
		h := &NetHandle{c: c, n: n}
		h.Do(func(tx *Tx) {
			tx.Emit(tx.TargetBuffer(target), store.Event{Kind: kind, Nick: tx.Nick(), Text: text, Self: true})
		})
	}
	return nil
}

// Join creates the channel's buffer right away (so clients can attach to it
// before the server confirms), remembers it for autojoin, and sends JOIN.
// If the network is down, the JOIN happens on the next connect.
func (c *Core) Join(networkID int64, channel string) (BufferView, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	if err != nil {
		c.mu.Unlock()
		return BufferView{}, err
	}
	tx := &Tx{c: c, n: n}
	if !tx.IsChannel(channel) || strings.ContainsAny(channel, " ,\x07") {
		c.mu.Unlock()
		return BufferView{}, fmt.Errorf("%q is not a valid channel name", channel)
	}
	b := tx.buffer(channel, "channel")
	if b.ID == 0 {
		c.mu.Unlock()
		return BufferView{}, fmt.Errorf("could not create buffer for %s", channel)
	}
	err = c.store.SetAutojoin(n.ID, b.Key, b.Name, true)
	view, connected := b.view(true), n.Status == "connected"
	c.mu.Unlock()
	if err != nil {
		return BufferView{}, err
	}
	if connected {
		if err := n.conn.Join(channel); err != nil {
			return view, err
		}
	}
	return view, nil
}

// Open creates (or returns) the query buffer for a nick, so a client can
// start a private conversation before any message has been exchanged.
func (c *Core) Open(networkID int64, nick string) (BufferView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := c.lookupNetwork(networkID)
	if err != nil {
		return BufferView{}, err
	}
	tx := &Tx{c: c, n: n}
	if nick == "" || tx.IsChannel(nick) || strings.ContainsAny(nick, " ,*?!@") || nick == serverBufferName {
		return BufferView{}, fmt.Errorf("%q is not a valid nick", nick)
	}
	b := tx.buffer(nick, "query")
	if b.ID == 0 {
		return BufferView{}, fmt.Errorf("could not create buffer for %s", nick)
	}
	return b.view(false), nil
}

// Part leaves a channel (with an optional reason) and stops autojoining it.
func (c *Core) Part(bufferID int64, reason string) error {
	c.mu.Lock()
	n, b, err := c.lookupBuffer(bufferID)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if b.Kind != "channel" {
		return fmt.Errorf("not a channel")
	}
	if err := c.store.SetAutojoin(n.ID, b.Key, b.Name, false); err != nil {
		return err
	}
	return n.conn.Part(b.Name, reason)
}

func (c *Core) Raw(networkID int64, line string) error {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return n.conn.Raw(line)
}

// ---- updates from the IRC side ----

// NetHandle lets one network's IRC connection apply updates to Core.
type NetHandle struct {
	c *Core
	n *netState
}

// Do runs fn with the core lock held. All state changes and event appends
// made through tx are published before Do returns.
func (h *NetHandle) Do(fn func(tx *Tx)) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	fn(&Tx{c: h.c, n: h.n})
}

// Autojoin returns the channels joined at runtime (persisted), to rejoin on connect.
func (h *NetHandle) Autojoin() ([]string, error) { return h.c.store.Autojoin(h.n.ID) }

// Tx is a view of one network's state, valid only inside NetHandle.Do.
type Tx struct {
	c *Core
	n *netState
}

func (tx *Tx) Nick() string { return tx.n.Nick }

func (tx *Tx) Fold(s string) string { return casefold(tx.n.casemap, s) }

func (tx *Tx) IsSelf(nick string) bool { return tx.Fold(nick) == tx.Fold(tx.n.Nick) }

func (tx *Tx) IsChannel(name string) bool {
	return name != "" && strings.ContainsRune(tx.n.chantypes, rune(name[0]))
}

// SetISupport applies relevant RPL_ISUPPORT tokens.
func (tx *Tx) SetISupport(casemapping, chantypes string) {
	if casemapping != "" {
		tx.n.casemap = casemapping
	}
	if chantypes != "" {
		tx.n.chantypes = chantypes
	}
}

func (tx *Tx) SetStatus(status string) {
	if tx.n.Status == status {
		return
	}
	tx.n.Status = status
	tx.c.publish("network", tx.n.Network)
	if status != "connected" {
		for _, b := range tx.n.buffers {
			if b.Joined {
				tx.SetJoined(b, false)
			}
		}
	}
}

func (tx *Tx) SetNick(nick string) {
	if tx.n.Nick == nick {
		return
	}
	tx.n.Nick = nick
	tx.c.publish("network", tx.n.Network)
}

// Lookup returns an existing buffer by name, or nil.
func (tx *Tx) Lookup(name string) *Buffer { return tx.n.buffers[tx.Fold(name)] }

func (tx *Tx) ServerBuffer() *Buffer { return tx.buffer(serverBufferName, "server") }

// TargetBuffer returns (creating if needed) the channel or query buffer for
// a message target.
func (tx *Tx) TargetBuffer(name string) *Buffer {
	if tx.IsChannel(name) {
		return tx.buffer(name, "channel")
	}
	return tx.buffer(name, "query")
}

func (tx *Tx) buffer(name, kind string) *Buffer {
	key := tx.Fold(name)
	if b, ok := tx.n.buffers[key]; ok {
		return b
	}
	sb, _, err := tx.c.store.EnsureBuffer(tx.n.ID, key, name, kind)
	if err != nil {
		log.Printf("core: ensure buffer %q: %v", name, err)
		// Fall back to an in-memory-only buffer so the caller can proceed;
		// its events won't persist.
		return &Buffer{Buffer: store.Buffer{NetworkID: tx.n.ID, Name: name, Key: key, Kind: kind}, members: map[string]*Member{}}
	}
	b := &Buffer{Buffer: sb, members: map[string]*Member{}}
	tx.n.buffers[key] = b
	tx.c.bufs[b.ID] = b
	tx.c.publish("buffer", b.view(false))
	return b
}

// Emit appends an event to a buffer and publishes it.
func (tx *Tx) Emit(b *Buffer, ev store.Event) {
	if b.ID == 0 {
		return
	}
	ev.BufferID = b.ID
	if ev.Time == 0 {
		ev.Time = time.Now().UnixMilli()
	}
	isMsg := store.MessageKinds[ev.Kind]
	if isMsg && !ev.Self {
		// Highlights are decided now, against the nick we have now.
		ev.Highlight = b.Kind == "query" || (b.Kind == "channel" && mentions(tx.n.casemap, ev.Text, tx.n.Nick))
	}
	if err := tx.c.store.InsertEvent(&ev); err != nil {
		log.Printf("core: insert event: %v", err)
		return
	}
	tx.c.lastID = ev.ID
	tx.c.publish("event", ev)

	switch {
	case isMsg && ev.Self:
		// Speaking in a buffer means you've seen everything before it.
		if err := tx.c.markRead(b, ev.ID); err != nil {
			log.Printf("core: mark read: %v", err)
		}
	case isMsg:
		h := b.highlights
		if ev.Highlight {
			h++
		}
		tx.c.setUnread(b, b.unread+1, h)
	}
}

// mentions reports whether text contains nick as a whole word, where word
// characters are those allowed in nicks.
func mentions(casemap, text, nick string) bool {
	if nick == "" {
		return false
	}
	t, n := casefold(casemap, text), casefold(casemap, nick)
	for i := 0; i <= len(t)-len(n); {
		j := strings.Index(t[i:], n)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(n)
		if (start == 0 || !isNickByte(t[start-1])) && (end == len(t) || !isNickByte(t[end])) {
			return true
		}
		i = start + 1
	}
	return false
}

func isNickByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("[]\\`_^{|}-", c) >= 0
}

func (tx *Tx) SetJoined(b *Buffer, joined bool) {
	b.Joined = joined
	if !joined {
		b.members = map[string]*Member{}
	}
	tx.c.publish("buffer", b.view(false))
	if !joined {
		tx.c.publish("members", map[string]any{"buffer": b.ID, "members": []Member{}})
	}
}

func (tx *Tx) SetTopic(b *Buffer, topic string) {
	b.Topic = topic
	tx.c.publish("buffer", b.view(false))
}

// SetMembers replaces a channel's member list (after RPL_ENDOFNAMES).
func (tx *Tx) SetMembers(b *Buffer, members []Member) {
	b.members = make(map[string]*Member, len(members))
	for i := range members {
		m := members[i]
		b.members[tx.Fold(m.Nick)] = &m
	}
	tx.c.publish("members", map[string]any{"buffer": b.ID, "members": b.memberList()})
}

func (tx *Tx) AddMember(b *Buffer, nick, prefix string) {
	b.members[tx.Fold(nick)] = &Member{Nick: nick, Prefix: prefix}
	tx.c.publish("member", map[string]any{"buffer": b.ID, "op": "add", "nick": nick, "prefix": prefix})
}

func (tx *Tx) RemoveMember(b *Buffer, nick string) {
	delete(b.members, tx.Fold(nick))
	tx.c.publish("member", map[string]any{"buffer": b.ID, "op": "remove", "nick": nick})
}

// MemberPrefix returns a member's current prefix and whether they're present.
func (tx *Tx) MemberPrefix(b *Buffer, nick string) (string, bool) {
	m, ok := b.members[tx.Fold(nick)]
	if !ok {
		return "", false
	}
	return m.Prefix, true
}

func (tx *Tx) SetMemberPrefix(b *Buffer, nick, prefix string) {
	m, ok := b.members[tx.Fold(nick)]
	if !ok || m.Prefix == prefix {
		return
	}
	m.Prefix = prefix
	tx.c.publish("member", map[string]any{"buffer": b.ID, "op": "update", "nick": m.Nick, "prefix": prefix})
}

// RenameMember renames nick in every channel and returns the channels it was in.
func (tx *Tx) RenameMember(oldNick, newNick string) []*Buffer {
	var out []*Buffer
	for _, b := range tx.ChannelsWith(oldNick) {
		m := b.members[tx.Fold(oldNick)]
		delete(b.members, tx.Fold(oldNick))
		m.Nick = newNick
		b.members[tx.Fold(newNick)] = m
		tx.c.publish("member", map[string]any{"buffer": b.ID, "op": "rename", "nick": oldNick, "new_nick": newNick})
		out = append(out, b)
	}
	return out
}

// ChannelsWith returns joined channels that contain nick.
func (tx *Tx) ChannelsWith(nick string) []*Buffer {
	key := tx.Fold(nick)
	var out []*Buffer
	for _, b := range tx.n.buffers {
		if _, ok := b.members[key]; ok && b.Kind == "channel" {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func casefold(casemap, s string) string {
	s = strings.ToLower(s)
	switch casemap {
	case "ascii":
		return s
	case "rfc1459-strict":
		return strings.NewReplacer("[", "{", "]", "}", "\\", "|").Replace(s)
	default: // rfc1459
		return strings.NewReplacer("[", "{", "]", "}", "\\", "|", "~", "^").Replace(s)
	}
}
