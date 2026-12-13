// Package irc runs one IRC connection per network and translates protocol
// traffic into core state changes and events.
package irc

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

type Config struct {
	Name     string
	Addr     string // host:port
	TLS      bool
	Nick     string
	User     string
	RealName string
	Password string // server password (PASS)
	SASLUser string
	SASLPass string

	// ReconnectDelay is the wait between connection attempts (15s unless
	// set; tests shorten it).
	ReconnectDelay time.Duration
}

type Network struct {
	cfg  Config
	conn *ircevent.Connection
	h    *core.NetHandle

	// Protocol parsing state; only touched on the connection's read goroutine.
	prefixModes string                   // e.g. "ov"
	prefixSyms  string                   // e.g. "@+"
	chanmodes   [4]string                // ISUPPORT CHANMODES groups A,B,C,D
	names       map[string][]core.Member // pending RPL_NAMREPLY by channel
}

func New(cfg Config) *Network {
	if cfg.User == "" {
		cfg.User = cfg.Nick
	}
	if cfg.RealName == "" {
		cfg.RealName = cfg.Nick
	}
	if cfg.ReconnectDelay == 0 {
		cfg.ReconnectDelay = 15 * time.Second
	}
	n := &Network{
		cfg:         cfg,
		prefixModes: "ov",
		prefixSyms:  "@+",
		chanmodes:   [4]string{"beI", "k", "l", "imnpst"},
		names:       map[string][]core.Member{},
	}
	n.conn = &ircevent.Connection{
		Server:       cfg.Addr,
		UseTLS:       cfg.TLS,
		TLSConfig:    &tls.Config{},
		Nick:         cfg.Nick,
		User:         cfg.User,
		RealName:     cfg.RealName,
		Password:     cfg.Password,
		UseSASL:      cfg.SASLUser != "",
		SASLLogin:    cfg.SASLUser,
		SASLPassword: cfg.SASLPass,
		// twitch.tv/membership: Twitch only lists other members (NAMES) and
		// sends their JOINs and PARTs to clients that ask; other servers
		// just decline it.
		RequestCaps: []string{"server-time", "message-tags", "echo-message", "multi-prefix", "twitch.tv/membership"},
		QuitMessage: "yrc",
		Version:     "yrc",
		// We parse CTCP ourselves: ircevent's CTCP rewrite mutates the
		// shared params slice, which would corrupt what our raw callback sees.
		EnableCTCP:    false,
		ReconnectFreq: cfg.ReconnectDelay,
		Log:           log.New(os.Stderr, "irc["+cfg.Name+"] ", log.LstdFlags),
	}
	n.conn.DialContext = n.dial
	n.conn.AddRawCallback(n.handle)
	n.conn.AddDisconnectCallback(func(ircmsg.Message) {
		giveUp := false
		n.h.Do(func(tx *core.Tx) {
			giveUp = tx.AwaitingFirstConnect()
			tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "disconnected"})
			tx.SetStatus("disconnected")
		})
		// Quitting here, before Loop checks, guarantees no reconnect.
		if giveUp {
			n.conn.Quit()
		}
	})
	return n
}

// dial opens each connection attempt's socket, including the library's own
// reconnects, so core hears about every attempt's end: the library only
// reports the ends of connections that registered, so failed logins (like
// Twitch rejecting a token) would otherwise go uncounted.
func (n *Network) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	// The password can change between attempts (Twitch tokens are renewed
	// here); PASS goes out after the dial, so setting it now applies.
	pw, err := n.h.LoginPassword(ctx)
	if err != nil {
		n.h.Do(func(tx *core.Tx) { tx.ConnectionEnded(err) })
		return nil, err
	}
	n.conn.Password = pw
	c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		n.h.Do(func(tx *core.Tx) { tx.ConnectionEnded(err) })
		return nil, err
	}
	return &endConn{Conn: c, onClose: func() { n.h.Do(func(tx *core.Tx) { tx.ConnectionEnded(nil) }) }}, nil
}

// endConn calls onClose once, the first time the socket is closed.
type endConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (c *endConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.onClose)
	return err
}

// Attach connects the network to core. Must be called before Run.
func (n *Network) Attach(h *core.NetHandle) { n.h = h }

// Run connects and keeps the connection alive (with reconnects) until Close.
func (n *Network) Run() {
	n.h.Do(func(tx *core.Tx) { tx.SetStatus("connecting") })
	if err := n.conn.Connect(); err != nil {
		n.conn.Log.Printf("connect: %v", err)
		giveUp := false
		n.h.Do(func(tx *core.Tx) {
			giveUp = tx.AwaitingFirstConnect()
			tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "connect failed: " + err.Error()})
			tx.SetStatus("disconnected")
		})
		if giveUp { // a just-added network that can't connect isn't kept
			n.conn.Quit()
		}
	}
	n.conn.Loop()
}

func (n *Network) Close() { n.conn.Quit() }

// ---- core.Conn ----

var _ core.RawSender = (*Network)(nil)

func (n *Network) Privmsg(target, text string) error { return n.conn.Privmsg(target, text) }
func (n *Network) Action(target, text string) error  { return n.conn.Action(target, text) }
func (n *Network) Raw(line string) error             { return n.conn.SendRaw(line) }

func (n *Network) Join(channel string) error { return n.conn.Join(channel) }
func (n *Network) Part(channel, reason string) error {
	if reason == "" {
		return n.conn.Part(channel)
	}
	return n.conn.Send("PART", channel, reason)
}

func (n *Network) HasEcho() bool {
	_, ok := n.conn.AcknowledgedCaps()["echo-message"]
	return ok
}

// ---- inbound ----

func param(m ircmsg.Message, i int) string {
	if i < len(m.Params) {
		return m.Params[i]
	}
	return ""
}

func msgTime(m ircmsg.Message) int64 {
	if ok, v := m.GetTag("time"); ok {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return t.UnixMilli()
		}
	}
	return time.Now().UnixMilli()
}

// Numerics handled specially or too noisy for the server buffer.
var quietNumerics = map[string]bool{
	"005": true, "332": true, "333": true, "353": true, "366": true,
	"900": true, "903": true, // SASL success; ircevent handles it
}

func (n *Network) handle(_ string, m ircmsg.Message, err error) {
	if err != nil {
		return
	}
	if m.Command == "005" {
		n.parseISupport(m)
	}

	var autojoin bool
	n.h.Do(func(tx *core.Tx) {
		t := msgTime(m)
		nick := m.Nick()
		self := nick != "" && tx.IsSelf(nick)
		srv := tx.ServerBuffer()

		switch m.Command {
		case "001":
			tx.SetNick(param(m, 0))
			tx.SetStatus("connected")
			tx.Emit(srv, store.Event{Time: t, Kind: "server", Text: param(m, 1)})
			autojoin = true

		case "005":
			isup := n.conn.ISupport()
			tx.SetISupport(isup["CASEMAPPING"], isup["CHANTYPES"])

		case "PRIVMSG", "NOTICE":
			n.onMessage(tx, m, t, nick, self)

		case "JOIN":
			b := tx.TargetBuffer(param(m, 0))
			if self {
				tx.SetJoined(b, true)
			}
			tx.AddMember(b, nick, "")
			tx.Emit(b, store.Event{Time: t, Kind: "join", Nick: nick, Self: self})

		case "PART":
			b := tx.Lookup(param(m, 0))
			if b == nil {
				return
			}
			tx.Emit(b, store.Event{Time: t, Kind: "part", Nick: nick, Text: param(m, 1), Self: self})
			if self {
				tx.SetJoined(b, false)
			} else {
				tx.RemoveMember(b, nick)
			}

		case "KICK":
			b := tx.Lookup(param(m, 0))
			if b == nil {
				return
			}
			victim := param(m, 1)
			tx.Emit(b, store.Event{Time: t, Kind: "kick", Nick: nick, Text: param(m, 2), Self: self,
				Data: map[string]string{"target": victim}})
			if tx.IsSelf(victim) {
				tx.SetJoined(b, false)
			} else {
				tx.RemoveMember(b, victim)
			}

		case "QUIT":
			for _, b := range tx.ChannelsWith(nick) {
				tx.Emit(b, store.Event{Time: t, Kind: "quit", Nick: nick, Text: param(m, 0)})
				tx.RemoveMember(b, nick)
			}

		case "NICK":
			newNick := param(m, 0)
			bufs := tx.RenameMember(nick, newNick)
			if self {
				tx.SetNick(newNick)
				if len(bufs) == 0 {
					bufs = append(bufs, srv)
				}
			}
			for _, b := range bufs {
				tx.Emit(b, store.Event{Time: t, Kind: "nick", Nick: nick, Self: self,
					Data: map[string]string{"new_nick": newNick}})
			}

		case "TOPIC":
			b := tx.Lookup(param(m, 0))
			if b == nil {
				return
			}
			tx.SetTopic(b, param(m, 1))
			tx.Emit(b, store.Event{Time: t, Kind: "topic", Nick: nick, Text: param(m, 1), Self: self})

		case "332": // RPL_TOPIC
			if b := tx.Lookup(param(m, 1)); b != nil {
				tx.SetTopic(b, param(m, 2))
			}

		case "353": // RPL_NAMREPLY: me symbol channel :names
			ch := tx.Fold(param(m, 2))
			for _, name := range strings.Fields(param(m, 3)) {
				i := 0
				for i < len(name) && strings.IndexByte(n.prefixSyms, name[i]) >= 0 {
					i++
				}
				n.names[ch] = append(n.names[ch], core.Member{Nick: name[i:], Prefix: name[:i]})
			}

		case "366": // RPL_ENDOFNAMES
			ch := tx.Fold(param(m, 1))
			if b := tx.Lookup(param(m, 1)); b != nil {
				tx.SetMembers(b, n.names[ch])
			}
			delete(n.names, ch)

		case "MODE":
			target := param(m, 0)
			if !tx.IsChannel(target) {
				tx.Emit(srv, store.Event{Time: t, Kind: "mode", Nick: nick, Text: strings.Join(m.Params[1:], " ")})
				return
			}
			b := tx.Lookup(target)
			if b == nil {
				return
			}
			n.applyChannelModes(tx, b, m.Params[1:])
			tx.Emit(b, store.Event{Time: t, Kind: "mode", Nick: nick, Text: strings.Join(m.Params[1:], " "), Self: self})

		case "INVITE":
			tx.Emit(srv, store.Event{Time: t, Kind: "invite", Nick: nick, Text: param(m, 1)})

		case "ERROR":
			tx.Emit(srv, store.Event{Time: t, Kind: "error", Text: param(m, 0)})

		default:
			if isNumeric(m.Command) && !quietNumerics[m.Command] {
				kind := "server"
				if m.Command[0] == '4' || m.Command[0] == '5' {
					kind = "error"
				}
				// Join failures go to the channel they're about, so a client
				// looking at that channel sees why it isn't joined.
				dest, text := srv, strings.Join(m.Params[min(1, len(m.Params)):], " ")
				if joinErrors[m.Command] {
					if b := tx.Lookup(param(m, 1)); b != nil {
						// The channel is implied by the buffer; drop it from the text.
						dest, text = b, strings.Join(m.Params[min(2, len(m.Params)):], " ")
					}
				}
				tx.Emit(dest, store.Event{Time: t, Kind: kind, Text: text,
					Data: map[string]string{"numeric": m.Command}})
			}
		}
	})

	if autojoin {
		n.autojoin()
	}
}

// autojoin rejoins the channels remembered for this network.
func (n *Network) autojoin() {
	chans, err := n.h.Autojoin()
	if err != nil {
		n.conn.Log.Printf("autojoin: %v", err)
	}
	for _, ch := range chans {
		n.conn.Join(ch)
	}
}

func (n *Network) onMessage(tx *core.Tx, m ircmsg.Message, t int64, nick string, self bool) {
	target, text := param(m, 0), param(m, 1)
	kind := strings.ToLower(m.Command)

	if strings.HasPrefix(text, "\x01") {
		inner := strings.TrimSuffix(strings.TrimPrefix(text, "\x01"), "\x01")
		cmd, rest, _ := strings.Cut(inner, " ")
		if m.Command == "PRIVMSG" && cmd == "ACTION" {
			kind, text = "action", rest
		} else {
			kind, text = "ctcp", inner
			if m.Command == "PRIVMSG" && !self && (cmd == "VERSION" || cmd == "PING") {
				reply := "VERSION yrc"
				if cmd == "PING" {
					reply = inner
				}
				n.conn.Notice(nick, "\x01"+reply+"\x01")
			}
		}
	}

	// STATUSMSG targets like "@#chan" go to the channel buffer.
	if len(target) > 1 && strings.IndexByte(n.prefixSyms, target[0]) >= 0 && tx.IsChannel(target[1:]) {
		target = target[1:]
	}

	var b *core.Buffer
	switch {
	case tx.IsChannel(target):
		b = tx.TargetBuffer(target)
	case !strings.Contains(m.Source, "!") || target == "*":
		// From the server itself (no nick!user@host), or pre-registration.
		b = tx.ServerBuffer()
	case self:
		b = tx.TargetBuffer(target)
	default:
		b = tx.TargetBuffer(nick)
	}
	tx.Emit(b, store.Event{Time: t, Kind: kind, Nick: nick, Text: text, Self: self})
}

func (n *Network) parseISupport(m ircmsg.Message) {
	for _, tok := range m.Params[1:] {
		k, v, _ := strings.Cut(tok, "=")
		switch k {
		case "PREFIX": // (ov)@+
			if strings.HasPrefix(v, "(") {
				if modes, syms, ok := strings.Cut(v[1:], ")"); ok && len(modes) == len(syms) {
					n.prefixModes, n.prefixSyms = modes, syms
				}
			}
		case "CHANMODES":
			parts := strings.SplitN(v, ",", 4)
			for i := range parts {
				n.chanmodes[i] = parts[i]
			}
		}
	}
}

// applyChannelModes updates member prefixes from a channel MODE change.
func (n *Network) applyChannelModes(tx *core.Tx, b *core.Buffer, params []string) {
	if len(params) == 0 {
		return
	}
	modes, args := params[0], params[1:]
	next := func() string {
		if len(args) == 0 {
			return ""
		}
		a := args[0]
		args = args[1:]
		return a
	}
	adding := true
	for _, r := range modes {
		switch {
		case r == '+':
			adding = true
		case r == '-':
			adding = false
		case strings.ContainsRune(n.prefixModes, r):
			nick := next()
			cur, ok := tx.MemberPrefix(b, nick)
			if !ok {
				continue
			}
			sym := n.prefixSyms[strings.IndexRune(n.prefixModes, r)]
			// Rebuild in rank order so "@+" stays canonical.
			var out []byte
			for i := 0; i < len(n.prefixSyms); i++ {
				s := n.prefixSyms[i]
				has := strings.IndexByte(cur, s) >= 0
				if s == sym {
					has = adding
				}
				if has {
					out = append(out, s)
				}
			}
			tx.SetMemberPrefix(b, nick, string(out))
		case strings.ContainsRune(n.chanmodes[0], r), strings.ContainsRune(n.chanmodes[1], r):
			next()
		case strings.ContainsRune(n.chanmodes[2], r) && adding:
			next()
		}
	}
}

// Numerics that explain why a JOIN failed; param 1 is the channel.
var joinErrors = map[string]bool{
	"403": true, // ERR_NOSUCHCHANNEL
	"405": true, // ERR_TOOMANYCHANNELS
	"470": true, // ERR_LINKCHANNEL (forwarded elsewhere)
	"471": true, // ERR_CHANNELISFULL
	"473": true, // ERR_INVITEONLYCHAN
	"474": true, // ERR_BANNEDFROMCHAN
	"475": true, // ERR_BADCHANNELKEY
	"477": true, // ERR_NEEDREGGEDNICK
	"489": true, // ERR_SECUREONLYCHAN
}

func isNumeric(s string) bool {
	return len(s) == 3 && s[0] >= '0' && s[0] <= '9' && s[1] >= '0' && s[1] <= '9' && s[2] >= '0' && s[2] <= '9'
}
