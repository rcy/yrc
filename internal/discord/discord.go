// Package discord connects a Discord account to yrc as one network: every
// server's channels are reachable as "#server/channel", DMs as queries.
// Nothing is recorded until joined, except DMs and messages that mention
// the user.
//
// It logs in with the user's own token. Discord's terms forbid automating
// user accounts; this is a client, not a bot, but the risk is the user's.
package discord

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/diamondburned/arikawa/v3/discord"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

// client is what the network needs from a Discord session (a ningen state
// in production, a fake in tests).
type client interface {
	Me() (*discord.User, error)
	Guilds() ([]discord.Guild, error)
	// Channels lists a server's text and announcement channels the user can
	// read, in display order.
	Channels(discord.GuildID) ([]discord.Channel, error)
	PrivateChannels() ([]discord.Channel, error)
	Channel(discord.ChannelID) (*discord.Channel, error)
	Messages(ch discord.ChannelID, limit uint) ([]discord.Message, error)
	MessagesAfter(ch discord.ChannelID, after discord.MessageID, limit uint) ([]discord.Message, error)
	SendMessage(ch discord.ChannelID, text string) error
	// Mentions reports whether a message mentions the user (directly, by
	// role or @everyone), as Discord would notify.
	Mentions(*discord.Message) bool
	// Subscribe asks for a server's events, which large servers don't push
	// otherwise.
	Subscribe(discord.GuildID)
	// FindUser looks someone up by username among the people Discord lets
	// a user client see: friends, DMs and members of shared servers.
	FindUser(username string) (*discord.User, bool)
	// User looks someone up by ID (for DMs whose recipients came without
	// usernames).
	User(discord.UserID) (*discord.User, error)
	// CreateDM opens (or returns) the DM channel with someone.
	CreateDM(discord.UserID) (*discord.Channel, error)
	// ReadUpTo is the newest message Discord has the user down as having
	// read in a channel, or 0 if it doesn't say.
	ReadUpTo(discord.ChannelID) discord.MessageID
	// MarkRead tells Discord the user read a channel up to a message.
	MarkRead(discord.ChannelID, discord.MessageID)
	// Muted reports whether the user muted a channel (or its server).
	Muted(discord.ChannelID) bool
	// RequestMembers asks for a channel's member list (the first 100);
	// GuildMemberListUpdate events follow.
	RequestMembers(discord.GuildID, discord.ChannelID) error
	// Members is a channel's member list as far as it's known.
	Members(discord.GuildID, discord.ChannelID) []core.Member
}

const (
	backfillNew   = 50  // messages shown when a channel is first joined
	backfillAfter = 100 // most messages caught up per channel after a reconnect
)

// Network is a Discord account as a yrc network.
type Network struct {
	token string
	h     *core.NetHandle

	closeOnce sync.Once
	closed    chan struct{}

	mu       sync.Mutex
	c        client // nil while not connected
	me       discord.UserID
	guilds   map[discord.GuildID]discord.Guild
	slugs    map[discord.GuildID]string
	byName   map[string]discord.ChannelID // lowercased buffer name -> channel
	guildOf  map[discord.ChannelID]discord.GuildID
	names    map[discord.ChannelID]string // channel -> buffer name
	kinds    map[discord.ChannelID]string // channel -> buffer kind
	joined   map[discord.ChannelID]bool
	lastSeen map[discord.ChannelID]discord.MessageID
	// users caches usernames looked up for DM recipients.
	users map[discord.UserID]string
	// idNamed are DMs named only by their ID, which no buffer is renamed to.
	idNamed map[discord.ChannelID]bool
	// pendingAck is the newest message read in yrc per channel, waiting to
	// be acked on Discord.
	pendingAck map[discord.ChannelID]discord.MessageID
}

// New makes a network from its settings; config "token" is the user token.
func New(s store.NetworkSettings) *Network {
	return &Network{token: s.Config["token"], closed: make(chan struct{})}
}

func (n *Network) Attach(h *core.NetHandle) { n.h = h }

func (n *Network) Close() { n.closeOnce.Do(func() { close(n.closed) }) }

// ---- core.Conn ----

// HasEcho: Discord sends our own messages back over the gateway, and they
// are recorded from there.
func (n *Network) HasEcho() bool { return true }

func (n *Network) Privmsg(target, text string) error { return n.send(target, text) }

func (n *Network) Action(target, text string) error { return n.send(target, "_"+text+"_") }

func (n *Network) send(target, text string) error {
	n.mu.Lock()
	c, id := n.c, n.byName[strings.ToLower(target)]
	if c != nil && !id.IsValid() && !strings.HasPrefix(target, "#") && !strings.HasPrefix(target, "&") {
		// Someone we haven't DMed yet: open the DM on Discord.
		var err error
		if id, err = n.startDMLocked(target); err != nil {
			n.mu.Unlock()
			return err
		}
	}
	n.mu.Unlock()
	switch {
	case c == nil:
		return errors.New("not connected to Discord")
	case !id.IsValid():
		return fmt.Errorf("no Discord channel named %s; to see them: yrc discord channels", target)
	}
	return c.SendMessage(id, text)
}

// startDMLocked opens a DM with someone found by username.
func (n *Network) startDMLocked(username string) (discord.ChannelID, error) {
	u, ok := n.c.FindUser(username)
	if !ok {
		return 0, noUser(username)
	}
	ch, err := n.c.CreateDM(u.ID)
	if err != nil {
		return 0, fmt.Errorf("couldn't open a DM with %s: %w", username, err)
	}
	n.addName(ch.ID, u.Username, "query")
	return ch.ID, nil
}

func noUser(username string) error {
	return fmt.Errorf("no Discord user %s among your friends, DMs or servers (use their username, not display name)", username)
}

// Open is called when a private chat is opened (core.Opener): an existing
// DM gets its earlier messages; someone new is only checked for, and the
// DM is made on Discord when the first message is sent.
func (n *Network) Open(nick string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return nil
	}
	id, ok := n.byName[strings.ToLower(nick)]
	if ok {
		var linked bool
		n.h.Do(func(tx *core.Tx) { linked = tx.LookupRemote(id.String()) != nil })
		if !linked {
			n.catchUpLocked(id)
		}
		return nil
	}
	if _, found := n.c.FindUser(nick); !found {
		return noUser(nick)
	}
	return nil
}

// Join starts recording a channel and shows its recent messages. Core has
// already remembered it for the next connect.
func (n *Network) Join(name string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return nil // joined on connect
	}
	id, ok := n.byName[strings.ToLower(name)]
	if !ok || n.kinds[id] != "channel" {
		return fmt.Errorf("no Discord channel named %s; to see them: yrc discord channels", name)
	}
	n.joinLocked(id)
	return nil
}

// Part stops recording a channel.
func (n *Network) Part(name, _ string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, ok := n.byName[strings.ToLower(name)]
	if !ok {
		return nil
	}
	delete(n.joined, id)
	n.h.Do(func(tx *core.Tx) {
		if b := tx.Lookup(name); b != nil {
			tx.SetJoined(b, false)
		}
	})
	return nil
}

// Channels lists every server channel the user can read (core.ChannelLister).
func (n *Network) Channels() ([]core.RemoteChannel, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return nil, errors.New("not connected to Discord")
	}
	ids := make([]discord.GuildID, 0, len(n.guilds))
	for id := range n.guilds {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return n.slugs[ids[i]] < n.slugs[ids[j]] })
	var out []core.RemoteChannel
	for _, gid := range ids {
		chs, err := n.c.Channels(gid)
		if err != nil {
			return nil, err
		}
		for _, ch := range chs {
			if ch.Type != discord.GuildText && ch.Type != discord.GuildAnnouncement {
				continue
			}
			out = append(out, core.RemoteChannel{Group: n.guilds[gid].Name, Name: n.names[ch.ID],
				Topic: ch.Topic, Joined: n.joined[ch.ID]})
		}
	}
	dms, err := n.c.PrivateChannels() // newest first
	if err != nil {
		return nil, err
	}
	for _, ch := range dms {
		if name, ok := n.names[ch.ID]; ok {
			out = append(out, core.RemoteChannel{Name: name, Private: true})
		}
	}
	return out, nil
}

// ---- connection lifecycle ----

// connected sets up from a fresh session: learns servers, channels and
// DMs, says we're connected, then (re)joins the remembered channels and
// catches up on what they missed.
func (n *Network) connected(c client) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	me, err := c.Me()
	if err != nil {
		return err
	}
	if err := n.index(c); err != nil {
		return err
	}
	n.c, n.me = c, me.ID
	n.renameLocked() // before rejoining, which goes by name
	n.joined = map[discord.ChannelID]bool{}
	if n.lastSeen == nil {
		n.lastSeen = map[discord.ChannelID]discord.MessageID{}
	}
	var autojoin []string
	n.h.Do(func(tx *core.Tx) {
		tx.SetISupport("ascii", "#&")
		tx.SetNick(me.Username)
		tx.SetStatus("connected")
	})
	autojoin, err = n.h.Autojoin()
	if err != nil {
		log.Printf("discord: autojoin: %v", err)
	}
	for _, name := range autojoin {
		id, ok := n.byName[strings.ToLower(name)]
		if !ok {
			n.status(fmt.Sprintf("%s isn't a Discord channel you can see (any more); to stop trying: yrc part %s", name, name))
			continue
		}
		n.joinLocked(id)
	}
	// DMs already in yrc catch up on what they missed, like joined channels.
	for id, kind := range n.kinds {
		if _, server := n.serverOf(id); server || kind == "" {
			continue
		}
		var linked bool
		n.h.Do(func(tx *core.Tx) { linked = tx.LookupRemote(id.String()) != nil })
		if linked {
			n.catchUpLocked(id)
		}
	}
	return nil
}

// renameLocked gives buffers their channel's current name, after renames
// on Discord (a channel, its server, or a DM partner's username), so they
// keep their history and stay joined. A buffer whose name had to take a
// suffix is indexed under it.
func (n *Network) renameLocked() {
	n.h.Do(func(tx *core.Tx) {
		for _, b := range tx.RemoteBuffers() {
			sf, err := discord.ParseSnowflake(b.RemoteID)
			if err != nil {
				continue
			}
			id := discord.ChannelID(sf)
			name, ok := n.names[id]
			if !ok || name == b.Name || n.idNamed[id] {
				continue // nothing new, or only an ID: keep the name it has
			}
			old := b.Name
			got := tx.RenameBuffer(b, name)
			if got != name {
				delete(n.byName, strings.ToLower(name))
				n.byName[strings.ToLower(got)] = id
				n.names[id] = got
			}
			tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: old + " is now " + got + " (renamed on Discord)"})
		}
	})
}

// changed is Discord saying servers or channels changed while connected:
// re-learn the names, follow renames, and let go of deleted channels.
func (n *Network) changed(deleted []discord.ChannelID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return
	}
	if err := n.index(n.c); err != nil {
		log.Printf("discord: re-indexing: %v", err)
		return
	}
	n.renameLocked()
	for _, id := range deleted {
		delete(n.joined, id)
		n.h.Do(func(tx *core.Tx) {
			b := tx.LookupRemote(id.String())
			if b == nil {
				return
			}
			tx.Forget(b)
			tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status",
				Text: b.Name + " was deleted on Discord, or you left its server; its history is kept (to remove it: yrc rm " + b.Name + ")"})
		})
	}
}

// channelsOf lists the known channels of a server (before it's gone).
func (n *Network) channelsOf(g discord.GuildID) []discord.ChannelID {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []discord.ChannelID
	for id, gid := range n.guildOf {
		if gid == g {
			out = append(out, id)
		}
	}
	return out
}

// serverOf reports a channel's server, if it's a server channel.
func (n *Network) serverOf(id discord.ChannelID) (discord.GuildID, bool) {
	g, ok := n.guildOf[id]
	return g, ok
}

// disconnected forgets the session; messages wait for the next connect.
func (n *Network) disconnected() {
	n.mu.Lock()
	n.c = nil
	n.mu.Unlock()
}

// index builds the name <-> channel maps from the session.
func (n *Network) index(c client) error {
	guilds, err := c.Guilds()
	if err != nil {
		return err
	}
	n.guilds = map[discord.GuildID]discord.Guild{}
	for _, g := range guilds {
		n.guilds[g.ID] = g
	}
	n.slugs = serverSlugs(guilds)
	n.byName = map[string]discord.ChannelID{}
	n.names = map[discord.ChannelID]string{}
	n.kinds = map[discord.ChannelID]string{}
	n.guildOf = map[discord.ChannelID]discord.GuildID{}
	type entry struct {
		id         discord.ChannelID
		name, kind string
	}
	var all []entry
	for _, g := range guilds {
		chs, err := c.Channels(g.ID)
		if err != nil {
			return err
		}
		for _, ch := range chs {
			if ch.Type == discord.GuildText || ch.Type == discord.GuildAnnouncement {
				all = append(all, entry{ch.ID, channelName(n.slugs[g.ID], ch.Name), "channel"})
				n.guildOf[ch.ID] = g.ID
			}
		}
	}
	dms, err := c.PrivateChannels()
	if err != nil {
		return err
	}
	me, err := c.Me()
	if err != nil {
		return err
	}
	// When two channels want one name, the one whose buffer already has it
	// keeps it, so a rename onto a taken name doesn't move the other.
	current := map[discord.ChannelID]string{}
	if n.h != nil {
		n.h.Do(func(tx *core.Tx) {
			for _, b := range tx.RemoteBuffers() {
				if sf, err := discord.ParseSnowflake(b.RemoteID); err == nil {
					current[discord.ChannelID(sf)] = b.Name
				}
			}
		})
	}
	n.idNamed = map[discord.ChannelID]bool{}
	for _, ch := range dms {
		n.fillRecipients(c, &ch)
		name, kind := dmName(ch, me.ID)
		if isIDName(ch, name) {
			if had := current[ch.ID]; had != "" {
				name = had // known before: keep calling it that
			} else {
				n.idNamed[ch.ID] = true
			}
		}
		all = append(all, entry{ch.ID, name, kind})
	}
	sort.SliceStable(all, func(i, j int) bool {
		return current[all[i].id] == all[i].name && current[all[j].id] != all[j].name
	})
	for _, e := range all {
		n.addName(e.id, e.name, e.kind)
	}
	return nil
}

// fillRecipients looks up DM recipients that came without a username.
func (n *Network) fillRecipients(c client, ch *discord.Channel) {
	for i, u := range ch.DMRecipients {
		if u.Username != "" || !u.ID.IsValid() {
			continue
		}
		if n.users == nil {
			n.users = map[discord.UserID]string{}
		}
		name, ok := n.users[u.ID]
		if !ok {
			if full, err := c.User(u.ID); err == nil && full != nil {
				name = full.Username
			}
			n.users[u.ID] = name // failures too: don't ask again this session
		}
		ch.DMRecipients[i].Username = name
	}
}

func (n *Network) addName(id discord.ChannelID, name, kind string) {
	if other, taken := n.byName[strings.ToLower(name)]; taken && other != id {
		name += "~" + id.String()[max(0, len(id.String())-4):]
	}
	n.byName[strings.ToLower(name)] = id
	n.names[id] = name
	n.kinds[id] = kind
}

// joinLocked marks a channel joined and records what it missed: its
// recent messages the first time, else everything since the newest one
// recorded. Holds n.mu, so live messages wait until it's done.
func (n *Network) joinLocked(id discord.ChannelID) {
	ch, _ := n.c.Channel(id)
	if ch != nil && ch.GuildID.IsValid() {
		n.c.Subscribe(ch.GuildID)
		if err := n.c.RequestMembers(ch.GuildID, id); err != nil {
			n.status(fmt.Sprintf("couldn't load %s's member list: %v", n.names[id], err))
		}
	}
	n.joined[id] = true
	n.h.Do(func(tx *core.Tx) {
		b := tx.RemoteBuffer(id.String(), n.names[id], "channel")
		tx.SetJoined(b, true)
		if ch != nil {
			tx.SetTopic(b, ch.Topic)
		}
	})
	n.catchUpLocked(id)
}

// catchUpLocked records what a channel or DM missed: its recent messages
// the first time it's in yrc, else everything since the newest recorded.
func (n *Network) catchUpLocked(id discord.ChannelID) {
	var latest uint64
	n.h.Do(func(tx *core.Tx) {
		latest = tx.LatestMessageID(tx.RemoteBuffer(id.String(), n.names[id], n.kinds[id]))
	})
	var msgs []discord.Message
	var err error
	if latest == 0 {
		msgs, err = n.c.Messages(id, backfillNew)
	} else {
		msgs, err = n.c.MessagesAfter(id, discord.MessageID(latest), backfillAfter)
	}
	if err != nil {
		n.status(fmt.Sprintf("couldn't fetch %s's messages: %v", n.names[id], err))
		return
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })
	if n.lastSeen[id] < discord.MessageID(latest) {
		n.lastSeen[id] = discord.MessageID(latest)
	}
	for i := range msgs {
		n.recordLocked(&msgs[i], nil)
	}
	// What was read on Discord (the phone, say) is read in yrc too.
	if read := n.c.ReadUpTo(id); read.IsValid() {
		n.h.Do(func(tx *core.Tx) {
			if b := tx.LookupRemote(id.String()); b != nil {
				tx.MarkReadUpTo(b, uint64(read))
			}
		})
	}
}

// acked is Discord saying the user read a channel up to a message
// elsewhere: yrc's read marker follows.
func (n *Network) acked(ch discord.ChannelID, msg discord.MessageID) {
	n.h.Do(func(tx *core.Tx) {
		if b := tx.LookupRemote(ch.String()); b != nil {
			tx.MarkReadUpTo(b, uint64(msg))
		}
	})
}

// MarkedRead is the user reading a buffer in yrc (core.ReadSyncer): Discord
// is told, so it's read on the phone too.
func (n *Network) MarkedRead(remoteID string, msgid uint64) {
	ch, err := discord.ParseSnowflake(remoteID)
	if err != nil {
		return
	}
	id, msg := discord.ChannelID(ch), discord.MessageID(msgid)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil || n.c.ReadUpTo(id) >= msg || n.pendingAck[id] >= msg {
		return
	}
	// Reading a busy channel marks read message by message: send Discord
	// the newest one after a moment, not one ack each.
	if n.pendingAck == nil {
		n.pendingAck = map[discord.ChannelID]discord.MessageID{}
	}
	scheduled := n.pendingAck[id].IsValid()
	n.pendingAck[id] = msg
	if !scheduled {
		time.AfterFunc(ackDelay, func() { n.flushAck(id) })
	}
}

// ackDelay is how long acks to one channel are gathered before sending.
var ackDelay = time.Second

func (n *Network) flushAck(id discord.ChannelID) {
	n.mu.Lock()
	c, msg := n.c, n.pendingAck[id]
	delete(n.pendingAck, id)
	n.mu.Unlock()
	if c != nil && msg.IsValid() {
		c.MarkRead(id, msg)
	}
}

// membersChanged refreshes the member lists of joined channels in a server.
func (n *Network) membersChanged(g discord.GuildID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return
	}
	for id := range n.joined {
		if n.guildOf[id] != g {
			continue
		}
		members := n.c.Members(g, id)
		if len(members) == 0 {
			continue
		}
		n.h.Do(func(tx *core.Tx) {
			if b := tx.LookupRemote(id.String()); b != nil {
				tx.SetMembers(b, members)
			}
		})
	}
}

// message handles a message from the gateway.
func (n *Network) message(m *discord.Message, member *discord.Member) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.c == nil {
		return
	}
	n.recordLocked(m, member)
}

// recordLocked records a message if it belongs in yrc: in a joined
// channel, in a DM, or mentioning the user anywhere.
func (n *Network) recordLocked(m *discord.Message, member *discord.Member) {
	if !recorded(m) || m.ID <= n.lastSeen[m.ChannelID] {
		return
	}
	self := m.Author.ID == n.me
	mention := !self && n.c.Mentions(m)
	if _, known := n.names[m.ChannelID]; !known && !m.GuildID.IsValid() {
		// A DM we haven't seen: learn its name.
		if ch, err := n.c.Channel(m.ChannelID); err == nil {
			cp := *ch
			cp.DMRecipients = append([]discord.User(nil), ch.DMRecipients...)
			n.fillRecipients(n.c, &cp)
			ch = &cp
			name, kind := dmName(*ch, n.me)
			n.addName(ch.ID, name, kind)
		}
	}
	name, known := n.names[m.ChannelID]
	if !known || !(n.joined[m.ChannelID] || !m.GuildID.IsValid() || mention) {
		return
	}
	if !m.GuildID.IsValid() {
		var linked bool
		n.h.Do(func(tx *core.Tx) { linked = tx.LookupRemote(m.ChannelID.String()) != nil })
		if !linked {
			// A DM new to yrc: show the conversation so far, which
			// includes this message.
			n.catchUpLocked(m.ChannelID)
			if m.ID <= n.lastSeen[m.ChannelID] {
				return
			}
		}
	}
	n.lastSeen[m.ChannelID] = m.ID
	kind := n.kinds[m.ChannelID]
	muted := n.c.Muted(m.ChannelID)
	nick := displayName(m.Author, member)
	lines := render(m, func(id discord.ChannelID) string { return n.names[id] })
	n.h.Do(func(tx *core.Tx) {
		b := tx.RemoteBuffer(m.ChannelID.String(), name, kind)
		if kind == "channel" && !m.GuildID.IsValid() {
			tx.SetJoined(b, true) // a group DM: always in it
		}
		for i, l := range lines {
			tx.Emit(b, store.Event{
				Kind: "privmsg", Nick: nick, Text: l, Self: self,
				Highlight: mention && i == 0,
				Time:      m.Timestamp.Time().UnixMilli(),
				Data:      map[string]string{"msgid": strconv.FormatUint(uint64(m.ID), 10)},
			})
		}
		if muted && !mention {
			tx.MarkRead(b, tx.LastEventID()) // muted on Discord: shown, not unread
		}
	})
}

// status notes something on the network's server buffer.
func (n *Network) status(text string) {
	n.h.Do(func(tx *core.Tx) {
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: text})
	})
}
