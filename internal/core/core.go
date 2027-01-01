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
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
	"github.com/rcy/yrc/internal/twitch"
)

// Conn is the outbound side of a network connection, implemented by
// irc.Network (and by other backends).
type Conn interface {
	Privmsg(target, text string) error
	Action(target, text string) error
	Join(channel string) error
	Part(channel, reason string) error
	// HasEcho reports whether the server echoes our own messages back
	// (IRCv3 echo-message). If not, Core logs sent messages itself.
	HasEcho() bool
}

// RawSender is a connection that can send protocol lines as they are
// (IRC's "raw"). Other backends needn't support it.
type RawSender interface {
	Raw(line string) error
}

// ChannelLister is a connection that can list the channels a user could
// join (e.g. every Discord channel they can read). IRC doesn't.
type ChannelLister interface {
	Channels() ([]RemoteChannel, error)
}

// ReadSyncer is a connection whose service keeps its own read state (e.g.
// Discord's): when a user marks something read in yrc, it's told the
// newest backend message ID read in a buffer with a remote ID.
type ReadSyncer interface {
	MarkedRead(remoteID string, msgid uint64)
}

// Opener is a connection that has something to do when a private chat is
// opened, like checking the person exists and fetching earlier messages.
type Opener interface {
	Open(nick string) error
}

// RemoteChannel is a channel a ChannelLister knows about.
type RemoteChannel struct {
	Group  string `json:"group,omitempty"` // e.g. the Discord server it's in
	Name   string `json:"name"`            // the buffer name to join it by
	Topic  string `json:"topic,omitempty"`
	Joined bool   `json:"joined"`
	// Private: a private chat (Discord DM or group DM), not a channel.
	Private bool `json:"private,omitempty"`
}

type Network struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"` // irc, or another backend
	Nick   string `json:"nick"`
	Status string `json:"status"` // disconnected | connecting | connected

	Addr     string `json:"addr,omitempty"`
	TLS      bool   `json:"tls"`
	SASLUser string `json:"sasl_user,omitempty"`
	Enabled  bool   `json:"enabled"` // connects on startup; false after "net disconnect"

	// TwitchAuth: the server password is a Twitch access token that's
	// renewed from a stored refresh token; TokenExpires is when the current
	// one runs out (unix ms, 0 if unknown).
	TwitchAuth   bool  `json:"twitch_auth,omitempty"`
	TokenExpires int64 `json:"token_expires,omitempty"`

	// Why the network isn't connected, while it keeps failing: the last
	// attempt's reason (what the server said, if anything, else the
	// connection error), when that was, how many attempts in a row have
	// failed and since when. Cleared once it connects, or when it's
	// disconnected on purpose. Not kept across yrcd restarts.
	LastError    string `json:"last_error,omitempty"`
	LastErrorAt  int64  `json:"last_error_at,omitempty"` // unix ms
	Failures     int    `json:"failures,omitempty"`
	FailingSince int64  `json:"failing_since,omitempty"` // unix ms
}

// Connection is a network connection core can start and stop at runtime
// (implemented by irc.Network).
type Connection interface {
	Conn
	Attach(*NetHandle)
	Run() // connects and keeps reconnecting until Close
	Close()
}

// Connector makes a Connection from settings.
type Connector func(store.NetworkSettings) Connection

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
	// Notify is whether clients should announce activity here: "all" or
	// "none". Unread counts include the buffer either way. Always present
	// (no omitempty) because "buffer" frames are applied as whole patches.
	Notify string `json:"notify"`
}

func (b *Buffer) view(withMembers bool) BufferView {
	v := BufferView{ID: b.ID, Network: b.NetworkID, Name: b.Name, Kind: b.Kind, Joined: b.Joined, Topic: b.Topic,
		Unread: b.unread, Highlights: b.highlights, Notify: b.Notify}
	if v.Notify == "" {
		v.Notify = store.NotifyAll
	}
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
	conn     Conn
	settings store.NetworkSettings
	running  bool
	removed  bool
	gen      int // bumped when the connection is replaced; stale handles are ignored

	// While NetAdd waits for a new network's first connection: the result
	// goes to pending, and lastErr holds the latest reason for failing.
	pending    chan error
	transcript []string // what the server said during that first attempt
	lastErr    string
	// For LastError: what the server said during the current attempt or
	// connection (ERROR lines, error numerics and server notices before
	// registering), and the connection error, if any.
	said         string
	connErr      string
	wasConnected bool // the current connection registered (reached "connected")
	// loginFailed: the last attempt ended before registering, after the
	// server said something (e.g. it rejected the login). For Twitch auth.
	loginFailed bool
	refreshMu   sync.Mutex // one token refresh at a time
	lastRefresh time.Time  // last refresh attempt, to rate-limit them
	refreshErr  error      // its error, if it failed
	casemap     string
	chantypes   string
	buffers     map[string]*Buffer // keyed by casefolded name
}

type Core struct {
	mu        sync.Mutex
	connector Connector
	store     *store.Store
	hub       *hub.Hub
	nets      map[int64]*netState
	bufs      map[int64]*Buffer
	lastID    int64
	markers   map[int64]int64

	// Twitch's OAuth endpoints; tests point them elsewhere.
	twitchTokenURL, twitchValidateURL string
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
	return &Core{store: st, hub: h, nets: map[int64]*netState{}, bufs: map[int64]*Buffer{}, lastID: last, markers: markers,
		twitchTokenURL: twitch.TokenURL, twitchValidateURL: twitch.ValidateURL}, nil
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
		Network:   Network{ID: id, Name: name, Kind: "irc", Nick: nick, Status: "disconnected", Enabled: true}, // it is running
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
	return &NetHandle{c: c, n: n, gen: n.gen}, nil
}

// Shutdown closes every running connection (sending QUIT).
func (c *Core) Shutdown() {
	c.mu.Lock()
	var conns []Conn
	for _, n := range c.nets {
		if n.running {
			conns = append(conns, n.conn)
			n.running = false
		}
	}
	c.mu.Unlock()
	for _, conn := range conns {
		if closer, ok := conn.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

// SetConnector sets how StartNetwork and NetConnect make connections.
func (c *Core) SetConnector(f Connector) { c.connector = f }

// StartNetwork registers a network from its settings and, if enabled,
// connects.
func (c *Core) StartNetwork(s store.NetworkSettings) error {
	_, err := c.startNetwork(s, nil)
	return err
}

func (c *Core) startNetwork(s store.NetworkSettings, result chan error) (*netState, error) {
	conn := c.connector(s)
	h, err := c.AddNetwork(s.Name, s.Nick, conn)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	n := h.n
	n.pending = result
	n.settings = s
	if !s.IsIRC() {
		n.Kind = s.Kind
	}
	n.Addr, n.TLS, n.SASLUser, n.Enabled = s.Addr, s.TLS, s.SASLUser, s.Enabled
	n.TwitchAuth, n.TokenExpires = s.Twitch.Enabled(), s.Twitch.Expires
	n.running = s.Enabled
	c.publish("network", n.Network)
	c.mu.Unlock()
	conn.Attach(h)
	if s.Enabled {
		go conn.Run()
	}
	return n, nil
}

// netAddTimeout is how long NetAdd waits for a new network to register.
var netAddTimeout = 45 * time.Second

// NetAdd connects to a new network and, only if that works, keeps it. It
// returns once the server has accepted us (or the attempt failed): on
// failure the connection is stopped and nothing is left behind. A network
// previously removed under the same name comes back with its history, or
// stays removed if reconnecting it fails.
func (c *Core) NetAdd(s store.NetworkSettings) (Network, error) {
	if err := validNetName(s.Name); err != nil {
		return Network{}, err
	}
	// Only IRC's settings are checked here; another backend's are its own
	// business, and a bad one fails the first connect, which undoes the add.
	if s.IsIRC() {
		if host, port, err := net.SplitHostPort(s.Addr); err != nil || host == "" || port == "" {
			return Network{}, fmt.Errorf("address %q should be host:port", s.Addr)
		}
		if err := validNick(s.Nick); err != nil {
			return Network{}, err
		}
		if err := validTwitch(s.Twitch); err != nil {
			return Network{}, err
		}
	}
	s.Twitch.Expires = 0 // get a token before the first connect
	c.mu.Lock()
	for _, n := range c.nets {
		if strings.EqualFold(n.Name, s.Name) {
			c.mu.Unlock()
			return Network{}, fmt.Errorf("network %s already exists", n.Name)
		}
	}
	c.mu.Unlock()
	if c.connector == nil {
		return Network{}, errors.New("adding networks isn't supported here")
	}
	existed, err := c.removedNetworkExists(s.Name)
	if err != nil {
		return Network{}, err
	}
	s.Enabled = true
	id, err := c.store.PutNetwork(s)
	if err != nil {
		return Network{}, err
	}
	s.ID = id
	result := make(chan error, 1)
	n, err := c.startNetwork(s, result)
	if err == nil {
		select {
		case err = <-result:
		case <-time.After(netAddTimeout):
			err = fmt.Errorf("no answer after %s", netAddTimeout)
		}
	}
	if err != nil {
		var transcript []string
		var rotated bool
		if n != nil {
			c.mu.Lock()
			transcript = n.transcript
			rotated = n.settings.Twitch.RefreshToken != s.Twitch.RefreshToken
			c.mu.Unlock()
		}
		if rotated {
			// Twitch replaced the refresh token while getting a token, and
			// the old one may no longer work: keep the network (with the
			// new one), disconnected, rather than lose it.
			c.mu.Lock()
			n.pending = nil
			c.mu.Unlock()
			c.NetDisconnect(id)
			report := strings.Replace(netAddFailure(s, err, transcript), "; nothing was saved",
				"; it was kept, disconnected, because Twitch replaced the refresh token", 1)
			return Network{}, fmt.Errorf("%s\nonce the problem is fixed: yrc net set %s ... and yrc net connect %s", report, s.Name, s.Name)
		}
		c.abandon(n, id, existed)
		return Network{}, errors.New(netAddFailure(s, err, transcript))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return n.Network, nil
}

// maxTranscript caps how much of a failed attempt is reported.
const maxTranscript = 25

// transcriptLine renders a server-buffer event for a failure report.
func transcriptLine(ev store.Event) string {
	text := ev.Text
	if num := ev.Data["numeric"]; num != "" {
		text = num + " " + text
	}
	switch ev.Kind {
	case "notice":
		if ev.Nick != "" {
			return "-" + ev.Nick + "- " + text
		}
		return "NOTICE " + text
	case "error":
		if ev.Data["numeric"] == "" {
			return "ERROR " + text
		}
	}
	return text
}

// netAddFailure explains a failed NetAdd: the reason, what was tried,
// everything the server said, and a hint when a login seems to be missing.
func netAddFailure(s store.NetworkSettings, err error, transcript []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "couldn't connect to %s: %v; nothing was saved\n", s.Name, err)
	if !s.IsIRC() {
		return strings.TrimRight(b.String(), "\n") // the rest is IRC advice
	}
	tls := "without TLS"
	if s.TLS {
		tls = "with TLS"
	}
	login := "no server password, no SASL"
	switch {
	case s.Password != "" && s.SASLUser != "":
		login = "server password and SASL as " + s.SASLUser
	case s.Password != "":
		login = "server password, no SASL"
	case s.SASLUser != "":
		login = "SASL as " + s.SASLUser + ", no server password"
	}
	if s.Twitch.Enabled() {
		login = "a Twitch token from the refresh token"
	}
	fmt.Fprintf(&b, "tried: %s %s, nick %s (%s)\n", s.Addr, tls, s.Nick, login)
	// The transcript ends with yrcd's own "connect failed"/"disconnected"
	// lines, which repeat the reason above; leave those out.
	var said []string
	for _, l := range transcript {
		if !strings.HasPrefix(l, "connect failed: ") && l != "disconnected" {
			said = append(said, l)
		}
	}
	if len(said) == 0 {
		b.WriteString("the server said nothing before the connection ended\n")
	} else {
		b.WriteString("the server said:\n")
		for _, l := range said {
			b.WriteString("  " + l + "\n")
		}
	}
	if s.Password == "" && s.SASLUser == "" && !s.Twitch.Enabled() {
		b.WriteString("if the server needs a login, try --server-password (e.g. Twitch's oauth: token) or --sasl ACCOUNT\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// removedNetworkExists reports whether a removed network has this name, so
// a failed re-add can put it back the way it was.
func (c *Core) removedNetworkExists(name string) (bool, error) {
	all, err := c.store.Networks()
	if err != nil {
		return false, err
	}
	for _, n := range all {
		if n.Name == name && n.Removed {
			return true, nil
		}
	}
	return false, nil
}

// abandon undoes a failed NetAdd: stop the connection (no retrying), drop
// the network from memory and clients, and delete what was stored, or for
// a re-added network, return it to its removed state.
func (c *Core) abandon(n *netState, id int64, existed bool) {
	var conn Conn
	c.mu.Lock()
	if n != nil {
		conn = n.conn
		n.removed, n.running, n.pending = true, false, nil
		n.gen++
		for _, b := range n.buffers {
			delete(c.bufs, b.ID)
		}
		delete(c.nets, id)
		c.publish("network_removed", map[string]int64{"id": id})
	}
	c.mu.Unlock()
	if closer, ok := conn.(interface{ Close() }); ok {
		closer.Close()
	}
	var err error
	if existed {
		err = c.store.RemoveNetwork(id)
	} else {
		err = c.store.DeleteNetwork(id)
	}
	if err != nil {
		log.Printf("core: cleaning up network %d: %v", id, err)
	}
}

func validTwitch(t store.TwitchAuth) error {
	switch {
	case t.ClientID == "" && t.ClientSecret == "" && t.RefreshToken == "":
		return nil
	case t.ClientID == "":
		return errors.New("Twitch auth needs the app's client ID")
	case t.RefreshToken == "":
		return errors.New("Twitch auth needs a refresh token")
	}
	return nil
}

func validNick(nick string) error {
	if nick == "" || strings.ContainsAny(nick, " ,*?!@#") {
		return fmt.Errorf("%q is not a valid nick", nick)
	}
	return nil
}

func validNetName(name string) error {
	if name == "" || strings.ContainsAny(name, "/ \t@#&") {
		return fmt.Errorf("%q isn't a usable network name (no spaces, /, @, # or &)", name)
	}
	return nil
}

// NetConnect (re)connects a network and keeps it connected across restarts.
func (c *Core) NetConnect(id int64) (Network, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(id)
	if err != nil || n.running {
		defer c.mu.Unlock()
		if err != nil {
			return Network{}, err
		}
		return n.Network, nil
	}
	if c.connector == nil {
		c.mu.Unlock()
		return Network{}, errors.New("connecting networks isn't supported here")
	}
	if err := c.store.SetNetworkEnabled(id, true); err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	n.settings.Enabled = true
	conn := c.connector(n.settings)
	n.gen++
	n.conn, n.running, n.Enabled = conn, true, true
	h := &NetHandle{c: c, n: n, gen: n.gen}
	c.publish("network", n.Network)
	view := n.Network
	c.mu.Unlock()
	conn.Attach(h)
	go conn.Run()
	return view, nil
}

// NetDisconnect quits a network and keeps it disconnected across restarts.
func (c *Core) NetDisconnect(id int64) (Network, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(id)
	if err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	if err := c.store.SetNetworkEnabled(id, false); err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	n.settings.Enabled, n.Enabled = false, false
	n.clearFailures() // disconnected on purpose: nothing's wrong
	old, wasRunning := n.conn, n.running
	n.running = false
	n.gen++ // the old connection's late callbacks no longer apply
	tx := &Tx{c: c, n: n}
	tx.SetStatus("disconnected")
	c.publish("network", n.Network)
	view := n.Network
	c.mu.Unlock()
	if closer, ok := old.(interface{ Close() }); ok && wasRunning {
		closer.Close()
	}
	return view, nil
}

// NetChange is an edit to a network's settings: nil fields stay as they
// are. An empty Password or SASLUser clears it (SASLUser clears SASLPass).
type NetChange struct {
	Addr     *string `json:"addr,omitempty"`
	TLS      *bool   `json:"tls,omitempty"`
	Nick     *string `json:"nick,omitempty"`
	Password *string `json:"password,omitempty"`
	SASLUser *string `json:"sasl_user,omitempty"`
	SASLPass *string `json:"sasl_pass,omitempty"`

	// Twitch auth: a client ID with a refresh token (and the client secret,
	// unless it's a public client). An empty client ID stops it.
	TwitchClientID     *string `json:"twitch_client_id,omitempty"`
	TwitchClientSecret *string `json:"twitch_client_secret,omitempty"`
	TwitchRefreshToken *string `json:"twitch_refresh_token,omitempty"`
}

// apply returns the settings with the change made, and what changed.
func (ch NetChange) apply(s store.NetworkSettings) (store.NetworkSettings, []string, error) {
	var changed []string
	if ch.Addr != nil && *ch.Addr != s.Addr {
		if host, port, err := net.SplitHostPort(*ch.Addr); err != nil || host == "" || port == "" {
			return s, nil, fmt.Errorf("address %q should be host:port", *ch.Addr)
		}
		s.Addr = *ch.Addr
		changed = append(changed, "address")
	}
	if ch.TLS != nil && *ch.TLS != s.TLS {
		s.TLS = *ch.TLS
		changed = append(changed, "TLS")
	}
	if ch.Nick != nil && *ch.Nick != s.Nick {
		if err := validNick(*ch.Nick); err != nil {
			return s, nil, err
		}
		s.Nick = *ch.Nick
		changed = append(changed, "nick")
	}
	if ch.Password != nil && *ch.Password != s.Password {
		s.Password = *ch.Password
		changed = append(changed, "server password")
	}
	if ch.SASLUser != nil {
		user, pass := *ch.SASLUser, ""
		if ch.SASLPass != nil {
			pass = *ch.SASLPass
		}
		if user != "" && pass == "" {
			return s, nil, errors.New("SASL needs a password")
		}
		if user != s.SASLUser || pass != s.SASLPass {
			s.SASLUser, s.SASLPass = user, pass
			changed = append(changed, "SASL login")
		}
	} else if ch.SASLPass != nil {
		return s, nil, errors.New("a SASL password needs the account (sasl_user)")
	}
	if ch.TwitchClientID != nil || ch.TwitchClientSecret != nil || ch.TwitchRefreshToken != nil {
		t := s.Twitch
		if ch.TwitchClientID != nil && *ch.TwitchClientID == "" {
			t = store.TwitchAuth{} // stop refreshing; the password stays
		} else {
			if ch.TwitchClientID != nil {
				t.ClientID = *ch.TwitchClientID
			}
			if ch.TwitchClientSecret != nil {
				t.ClientSecret = *ch.TwitchClientSecret
			}
			if ch.TwitchRefreshToken != nil {
				t.RefreshToken = *ch.TwitchRefreshToken
			}
			if err := validTwitch(t); err != nil {
				return s, nil, err
			}
			t.Expires = 0 // get a new token on the next connect
		}
		if t != s.Twitch {
			s.Twitch = t
			changed = append(changed, "Twitch login")
		}
	}
	return s, changed, nil
}

// NetSet changes a network's settings and saves them. A running network
// reconnects with them right away; a disconnected one uses them on its next
// connect. A change that changes nothing is an error.
func (c *Core) NetSet(id int64, ch NetChange) (Network, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(id)
	if err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	s, changed, err := ch.apply(n.settings)
	if err == nil && len(changed) == 0 {
		err = fmt.Errorf("%s already has those settings", n.Name)
	}
	if err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	if n.running && c.connector == nil {
		c.mu.Unlock()
		return Network{}, errors.New("reconnecting networks isn't supported here")
	}
	if _, err := c.store.PutNetwork(s); err != nil {
		c.mu.Unlock()
		return Network{}, err
	}
	n.settings = s
	n.Addr, n.TLS, n.SASLUser = s.Addr, s.TLS, s.SASLUser
	n.TwitchAuth, n.TokenExpires = s.Twitch.Enabled(), s.Twitch.Expires
	n.lastRefresh, n.refreshErr, n.loginFailed = time.Time{}, nil, false // a fresh start
	tx := &Tx{c: c, n: n}
	what := strings.Join(changed, ", ")
	if !n.running {
		n.Nick = s.Nick
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "settings changed (" + what + ")"})
		c.publish("network", n.Network)
		defer c.mu.Unlock()
		return n.Network, nil
	}
	// Replace the connection: the old one's late callbacks are ignored
	// (gen), and the new one starts with a clean slate.
	tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "settings changed (" + what + "); reconnecting"})
	old := n.conn
	conn := c.connector(s)
	n.gen++
	n.conn = conn
	n.Nick = s.Nick
	n.clearFailures()
	n.wasConnected = false
	tx.SetStatus("connecting")
	c.publish("network", n.Network)
	h := &NetHandle{c: c, n: n, gen: n.gen}
	view := n.Network
	c.mu.Unlock()
	if closer, ok := old.(interface{ Close() }); ok {
		closer.Close()
	}
	conn.Attach(h)
	go conn.Run()
	return view, nil
}

// NetRemove disconnects a network and forgets its settings. Its history is
// kept and returns if a network with the same name is added again.
func (c *Core) NetRemove(id int64) error {
	c.mu.Lock()
	n, err := c.lookupNetwork(id)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if _, err := c.NetDisconnect(id); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.store.RemoveNetwork(id); err != nil {
		return err
	}
	n.removed = true
	for _, b := range n.buffers {
		delete(c.bufs, b.ID)
	}
	delete(c.nets, id)
	c.publish("network_removed", map[string]int64{"id": id})
	return nil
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

// HistorySince returns events in a buffer at or after the unix-ms time
// since, newest last.
func (c *Core) HistorySince(bufferID, before, since int64, limit int) ([]store.Event, error) {
	return c.store.HistorySince(bufferID, before, since, clampLimit(limit))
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

// Search finds messages matching query in one buffer, or everywhere when
// bufferID is 0; see store.Search.
func (c *Core) Search(bufferID, before int64, query string, limit int) ([]store.Event, error) {
	if bufferID != 0 {
		c.mu.Lock()
		_, ok := c.bufs[bufferID]
		c.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("no such buffer")
		}
	}
	return c.store.Search(bufferID, before, query, clampLimit(limit))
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
	if err := c.markRead(b, min(eventID, c.lastID)); err != nil {
		return err
	}
	c.syncRead(b)
	return nil
}

// SetNotify sets whether clients should announce activity in a buffer
// ("all" or "none"), saves it, and tells clients with a "buffer" frame.
// It doesn't affect unread counts or read markers.
func (c *Core) SetNotify(bufferID int64, level string) (BufferView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !store.ValidNotify(level) {
		return BufferView{}, fmt.Errorf("unknown notify level %q (want all or none)", level)
	}
	_, b, err := c.lookupBuffer(bufferID)
	if err != nil {
		return BufferView{}, err
	}
	if err := c.store.SetBufferNotify(b.ID, level); err != nil {
		return BufferView{}, err
	}
	b.Notify = level
	v := b.view(false)
	c.publish("buffer", v)
	return v, nil
}

// syncRead tells a buffer's backend what the user has now read, if it
// keeps read state of its own. Must be called with c.mu held.
func (c *Core) syncRead(b *Buffer) {
	n := c.nets[b.NetworkID]
	if b.RemoteID == "" || n == nil {
		return
	}
	rs, ok := n.conn.(ReadSyncer)
	if !ok {
		return
	}
	msgid, err := c.store.MessageIDAt(b.ID, c.markers[b.ID])
	if err != nil || msgid == 0 {
		return
	}
	go rs.MarkedRead(b.RemoteID, msgid)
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
			c.syncRead(b)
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
		c.mu.Lock()
		if !n.removed {
			tx := &Tx{c: c, n: n}
			tx.Emit(tx.TargetBuffer(target), store.Event{Kind: kind, Nick: tx.Nick(), Text: text, Self: true})
		}
		c.mu.Unlock()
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
	existed := tx.Lookup(channel) != nil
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
			// Refused right away (e.g. no such Discord channel): don't keep
			// trying it, nor an empty buffer made just for it.
			c.mu.Lock()
			defer c.mu.Unlock()
			if err := c.store.SetAutojoin(n.ID, b.Key, b.Name, false); err != nil {
				log.Printf("core: undo autojoin: %v", err)
			}
			if !existed {
				c.dropBuffer(n, b)
			}
			return BufferView{}, err
		}
	}
	return view, nil
}

// Open creates (or returns) the query buffer for a nick, so a client can
// start a private conversation before any message has been exchanged.
func (c *Core) Open(networkID int64, nick string) (BufferView, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	if err != nil {
		c.mu.Unlock()
		return BufferView{}, err
	}
	tx := &Tx{c: c, n: n}
	if nick == "" || tx.IsChannel(nick) || strings.ContainsAny(nick, " ,*?!@") || nick == serverBufferName {
		c.mu.Unlock()
		return BufferView{}, fmt.Errorf("%q is not a valid nick", nick)
	}
	existed := tx.Lookup(nick) != nil
	b := tx.buffer(nick, "query")
	if b.ID == 0 {
		c.mu.Unlock()
		return BufferView{}, fmt.Errorf("could not create buffer for %s", nick)
	}
	view := b.view(false)
	opener, ok := n.conn.(Opener)
	connected := n.Status == "connected"
	c.mu.Unlock()
	if !ok || !connected {
		return view, nil
	}
	if err := opener.Open(nick); err != nil {
		// No such person: don't leave an empty chat with nobody.
		c.mu.Lock()
		defer c.mu.Unlock()
		if !existed {
			c.dropBuffer(n, b)
		}
		return BufferView{}, err
	}
	return view, nil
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
	c.mu.Lock()
	connected := n.Status == "connected"
	c.mu.Unlock()
	if !connected {
		return nil // not in it; it just won't be joined on reconnect
	}
	return n.conn.Part(b.Name, reason)
}

// Remove deletes a channel or private chat buffer and its history. A
// channel must be left first: it can't be joined, or set to be joined
// when the network reconnects.
func (c *Core) Remove(bufferID int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, b, err := c.lookupBuffer(bufferID)
	if err != nil {
		return err
	}
	switch b.Kind {
	case "server":
		return fmt.Errorf("can't remove the server buffer")
	case "channel":
		if b.Joined {
			return fmt.Errorf("you're in %s; leave it first", b.Name)
		}
		auto, err := c.store.Autojoins(n.ID, b.Key)
		if err != nil {
			return err
		}
		if auto {
			return fmt.Errorf("%s is joined when %s reconnects; leave it first", b.Name, n.Name)
		}
	}
	return c.dropBuffer(n, b)
}

// dropBuffer deletes a buffer and its history. Must hold c.mu.
func (c *Core) dropBuffer(n *netState, b *Buffer) error {
	if err := c.store.DeleteBuffer(b.ID); err != nil {
		return err
	}
	delete(n.buffers, b.Key)
	delete(c.bufs, b.ID)
	delete(c.markers, b.ID)
	c.publish("buffer_removed", map[string]int64{"id": b.ID})
	return nil
}

// Channels lists the channels a network's user could join, for backends
// that can (see ChannelLister).
func (c *Core) Channels(networkID int64) ([]RemoteChannel, error) {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	l, ok := n.conn.(ChannelLister)
	if !ok {
		return nil, fmt.Errorf("listing channels isn't supported on %s networks", n.Kind)
	}
	return l.Channels()
}

func (c *Core) Raw(networkID int64, line string) error {
	c.mu.Lock()
	n, err := c.lookupNetwork(networkID)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	raw, ok := n.conn.(RawSender)
	if !ok {
		return fmt.Errorf("raw lines aren't supported on %s networks", n.Kind)
	}
	return raw.Raw(line)
}

// ---- updates from the IRC side ----

// NetHandle lets one network's IRC connection apply updates to Core.
type NetHandle struct {
	c   *Core
	n   *netState
	gen int
}

// Do runs fn with the core lock held. All state changes and event appends
// made through tx are published before Do returns.
func (h *NetHandle) Do(fn func(tx *Tx)) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.n.removed || h.gen != h.n.gen {
		return // a removed network, or a connection that has been replaced
	}
	fn(&Tx{c: h.c, n: h.n})
}

// Autojoin returns the channels to rejoin on connect.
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
	if status == "connected" {
		tx.n.clearFailures()
		tx.n.wasConnected = true
		tx.n.loginFailed = false
	}
	if tx.n.pending != nil && status != "connecting" {
		var err error
		if status != "connected" {
			reason := tx.n.lastErr
			if reason == "" {
				reason = "disconnected by the server"
			}
			err = errors.New(reason)
		}
		tx.n.pending <- err
		tx.n.pending = nil
	}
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

// ConnectionEnded records why a connection attempt failed (err is the dial
// error, if it never got that far), or why an established connection
// dropped, for LastError. The IRC side calls it once per socket, whenever
// one ends: reconnects happen inside the IRC library, which only reports
// the ends of connections that registered.
func (tx *Tx) ConnectionEnded(err error) {
	if err != nil {
		tx.n.connErr = err.Error()
	}
	if tx.n.connectionEnded() {
		tx.c.publish("network", tx.n.Network)
	}
}

// connectionEnded updates LastError and reports whether it did.
func (n *netState) connectionEnded() bool {
	reason, lost := n.said, n.wasConnected
	n.loginFailed = !lost && n.said != ""
	if reason == "" {
		reason = n.connErr
	}
	n.said, n.connErr, n.wasConnected = "", "", false
	if !n.Enabled { // disconnected on purpose: nothing's wrong
		return false
	}
	if reason == "" {
		reason = "the connection closed"
	}
	if lost {
		reason = "connection lost: " + reason
		n.Failures, n.FailingSince = 0, 0 // a new streak
	}
	now := time.Now().UnixMilli()
	if n.Failures == 0 {
		n.FailingSince = now
	}
	n.Failures++
	n.LastError, n.LastErrorAt = reason, now
	return true
}

func (n *netState) clearFailures() {
	n.LastError, n.LastErrorAt, n.Failures, n.FailingSince = "", 0, 0, 0
	n.said, n.connErr = "", ""
}

// noteServerEvent remembers what the server said that could explain a
// failed attempt or a dropped connection.
func (n *netState) noteServerEvent(ev store.Event) {
	switch {
	case ev.Kind == "status" && strings.HasPrefix(ev.Text, "connect failed: "):
		n.connErr = strings.TrimPrefix(ev.Text, "connect failed: ")
	case ev.Kind == "error" && ev.Data["numeric"] == "":
		n.said = ev.Text // ERROR: the server's last word before closing
	case n.Status == "connected":
		// Once registered, numerics and notices are ordinary chatter.
	case ev.Kind == "error":
		n.said = ev.Text // bad password, banned, SASL failed, ...
	case ev.Kind == "notice" && !strings.HasPrefix(ev.Text, "*** ") && n.said == "":
		n.said = ev.Text // e.g. Twitch's "Login authentication failed"; "*** Looking up your hostname" isn't a reason
	}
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

// RemoteBuffer returns (creating if needed) the buffer for a backend's own
// channel ID, so a renamed channel keeps its history. A buffer of the same
// name without an ID (say, one Join just made) is adopted.
func (tx *Tx) RemoteBuffer(id, name, kind string) *Buffer {
	if b := tx.LookupRemote(id); b != nil {
		return b
	}
	b := tx.buffer(name, kind)
	if b.RemoteID != "" { // the name belongs to another channel
		b = tx.buffer(name+"~"+id[max(0, len(id)-4):], kind)
	}
	if b.ID == 0 || b.RemoteID == id {
		return b
	}
	if err := tx.c.store.SetBufferRemoteID(b.ID, id); err != nil {
		log.Printf("core: set remote id of %q: %v", name, err)
		return b
	}
	b.RemoteID = id
	return b
}

// MarkRead marks a buffer read up to an event, as the backend says the
// user read it elsewhere (not told back to the backend).
func (tx *Tx) MarkRead(b *Buffer, eventID int64) {
	if b.ID == 0 || eventID <= tx.c.markers[b.ID] {
		return
	}
	if err := tx.c.markRead(b, eventID); err != nil {
		log.Printf("core: mark read: %v", err)
	}
}

// MarkReadUpTo marks a buffer read up to the newest event whose backend
// message ID is at most msgid.
func (tx *Tx) MarkReadUpTo(b *Buffer, msgid uint64) {
	if b.ID == 0 {
		return
	}
	id, err := tx.c.store.EventIDForMessage(b.ID, msgid)
	if err != nil {
		log.Printf("core: event for message: %v", err)
		return
	}
	tx.MarkRead(b, id)
}

// LastEventID is the newest event in a buffer that yrc has emitted.
func (tx *Tx) LastEventID() int64 { return tx.c.lastID }

// RenameBuffer renames a buffer whose backend channel was renamed, keeping
// its history and its place in autojoin. A name already in use gets a
// suffix from the remote ID. It returns the name the buffer ended up with.
func (tx *Tx) RenameBuffer(b *Buffer, name string) string {
	if b.ID == 0 || name == b.Name {
		return b.Name
	}
	key := tx.Fold(name)
	if other, taken := tx.n.buffers[key]; taken && other != b {
		name += "~" + b.RemoteID[max(0, len(b.RemoteID)-4):]
		key = tx.Fold(name)
	}
	if err := tx.c.store.RenameBuffer(b.Buffer, name, key); err != nil {
		log.Printf("core: rename %q to %q: %v", b.Name, name, err)
		return b.Name
	}
	delete(tx.n.buffers, b.Key)
	b.Name, b.Key = name, key
	tx.n.buffers[key] = b
	tx.c.publish("buffer", b.view(false))
	return name
}

// RemoteBuffers returns the network's buffers that have a backend ID.
func (tx *Tx) RemoteBuffers() []*Buffer {
	var out []*Buffer
	for _, b := range tx.n.buffers {
		if b.RemoteID != "" {
			out = append(out, b)
		}
	}
	return out
}

// Forget stops rejoining a channel on connect (it's gone on the backend);
// its buffer and history stay.
func (tx *Tx) Forget(b *Buffer) {
	if err := tx.c.store.SetAutojoin(tx.n.ID, b.Key, b.Name, false); err != nil {
		log.Printf("core: forget %q: %v", b.Name, err)
	}
	tx.SetJoined(b, false)
}

// LookupRemote returns the buffer with a backend's channel ID, or nil.
func (tx *Tx) LookupRemote(id string) *Buffer {
	for _, b := range tx.n.buffers {
		if b.RemoteID == id {
			return b
		}
	}
	return nil
}

// LatestMessageID is the newest backend message ID recorded in a buffer
// (events' data "msgid"), or 0, to catch up from after a reconnect.
func (tx *Tx) LatestMessageID(b *Buffer) uint64 {
	if b.ID == 0 {
		return 0
	}
	id, err := tx.c.store.LatestMessageID(b.ID)
	if err != nil {
		log.Printf("core: latest message id: %v", err)
	}
	return id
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
		return &Buffer{Buffer: store.Buffer{NetworkID: tx.n.ID, Name: name, Key: key, Kind: kind, Notify: store.NotifyAll}, members: map[string]*Member{}}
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
		// Highlights are decided now, against the nick we have now. A
		// backend that knows about mentions itself may have set it already.
		ev.Highlight = ev.Highlight || b.Kind == "query" || (b.Kind == "channel" && mentions(tx.n.casemap, ev.Text, tx.n.Nick))
	}
	if err := tx.c.store.InsertEvent(&ev); err != nil {
		log.Printf("core: insert event: %v", err)
		return
	}
	tx.c.lastID = ev.ID
	tx.c.publish("event", ev)
	if b.Kind == "server" {
		tx.n.noteServerEvent(ev)
	}
	if tx.n.pending != nil && b.Kind == "server" {
		if len(tx.n.transcript) < maxTranscript {
			tx.n.transcript = append(tx.n.transcript, transcriptLine(ev))
		}
		switch {
		case ev.Kind == "status" && strings.HasPrefix(ev.Text, "connect failed: "):
			tx.n.lastErr = strings.TrimPrefix(ev.Text, "connect failed: ")
		case ev.Kind == "error":
			tx.n.lastErr = ev.Text // ERROR lines and error numerics (bans, bad passwords, ...)
		}
	}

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

// AwaitingFirstConnect reports whether this network was just added and is
// still on its first connection attempt. If that fails the connection
// should give up rather than retry: NetAdd discards the network.
func (tx *Tx) AwaitingFirstConnect() bool { return tx.n.pending != nil }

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
