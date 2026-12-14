package discord

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/utils/ws"
	"github.com/diamondburned/ningen/v3"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

// How long to wait for Discord's READY, and between reconnect attempts
// after a failed connect (the gateway itself resumes dropped sessions).
var (
	openTimeout    = 45 * time.Second
	reconnectDelay = 30 * time.Second
)

// errLoggedOut means Discord rejected the token: retrying won't help.
var errLoggedOut = errors.New("Discord rejected the token (wrong, or logged out since); log in again: yrc discord login")

// Run connects and stays connected until Close.
func (n *Network) Run() {
	for {
		err := n.session()
		n.disconnected()
		var giveUp bool
		n.h.Do(func(tx *core.Tx) {
			giveUp = tx.AwaitingFirstConnect()
			if err != nil {
				tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "connect failed: " + err.Error()})
			}
			tx.ConnectionEnded(err)
			tx.SetStatus("disconnected")
		})
		if giveUp || errors.Is(err, errLoggedOut) || n.isClosed() {
			return
		}
		select {
		case <-n.closed:
			return
		case <-time.After(reconnectDelay):
		}
	}
}

func (n *Network) isClosed() bool {
	select {
	case <-n.closed:
		return true
	default:
		return false
	}
}

// session runs one gateway session; it returns when the session ends for
// good (arikawa resumes ordinary drops by itself) or Close is called.
func (n *Network) session() error {
	if n.token == "" {
		return errors.New("no Discord token; log in: yrc discord login")
	}
	n.h.Do(func(tx *core.Tx) { tx.SetStatus("connecting") })

	id := gateway.DefaultIdentifier(n.token)
	id.Capabilities = 253 // as ningen.New: what a user client asks for
	id.Properties = gateway.IdentifyProperties{
		gateway.IdentifyOS:      "Linux",
		gateway.IdentifyBrowser: "Chrome",
		gateway.IdentifyDevice:  "",
	}
	s := ningen.NewWithIdentifier(id)
	c := &ningenClient{s: s}

	ended := make(chan error, 1)
	end := func(err error) {
		select {
		case ended <- err:
		default:
		}
	}
	s.AddSyncHandler(func(ev *gateway.MessageCreateEvent) {
		defer n.recovered("message")
		n.message(&ev.Message, ev.Member)
	})
	s.AddHandler(func(ev *gateway.MessageAckEvent) {
		defer n.recovered("read state")
		n.acked(ev.ChannelID, ev.MessageID)
	})
	s.AddHandler(func(ev *gateway.GuildMemberListUpdateEvent) {
		defer n.recovered("member list")
		n.membersChanged(ev.GuildID)
	})
	// Servers and channels coming, going and being renamed. The state has
	// already applied each event when these run.
	s.AddHandler(func(ev *gateway.ChannelCreateEvent) {
		defer n.recovered("channel change")
		n.changed(nil)
	})
	s.AddHandler(func(ev *gateway.ChannelUpdateEvent) {
		defer n.recovered("channel change")
		n.changed(nil)
	})
	s.AddHandler(func(ev *gateway.ChannelDeleteEvent) {
		defer n.recovered("channel change")
		if !ev.GuildID.IsValid() {
			n.changed(nil) // a DM closed in the app: it's still there to reopen
			return
		}
		n.changed([]discord.ChannelID{ev.ID})
	})
	s.AddHandler(func(ev *gateway.GuildCreateEvent) {
		defer n.recovered("server change")
		n.changed(nil)
	})
	s.AddHandler(func(ev *gateway.GuildUpdateEvent) {
		defer n.recovered("server change")
		n.changed(nil)
	})
	s.AddSyncHandler(func(ev *gateway.GuildDeleteEvent) {
		defer n.recovered("server change")
		if ev.Unavailable {
			return // an outage, not leaving: it comes back
		}
		n.changed(n.channelsOf(ev.ID))
	})
	s.AddHandler(func(ev *ningen.ConnectedEvent) {
		defer n.recovered("connecting")
		if _, resumed := ev.Event.(*gateway.ResumedEvent); resumed {
			n.h.Do(func(tx *core.Tx) { tx.SetStatus("connected") })
			return
		}
		if err := n.connected(c); err != nil {
			end(fmt.Errorf("setting up: %w", err))
		}
	})
	s.AddHandler(func(ev *ningen.DisconnectedEvent) {
		if ev.IsLoggedOut() {
			end(errLoggedOut)
			return
		}
		n.h.Do(func(tx *core.Tx) { tx.SetStatus("connecting") }) // arikawa reconnects
	})

	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	err := s.Open(ctx)
	cancel()
	if err != nil {
		s.Close()
		var closeEv *ws.CloseEvent
		if errors.As(err, &closeEv) && closeEv.Code == 4004 {
			return errLoggedOut
		}
		return err
	}
	defer s.Close()
	select {
	case <-n.closed:
		return nil
	case err := <-ended:
		return err
	}
}

// recovered keeps a panic in handling one Discord event (say, from a
// library) from taking down the whole yrc server: it's logged with its
// stack, and noted in the network's server buffer so it's seen in yrc.
func (n *Network) recovered(what string) {
	if r := recover(); r != nil {
		log.Printf("discord: panic handling %s: %v\n%s", what, r, debug.Stack())
		n.status(fmt.Sprintf("something went wrong handling a Discord %s and it was skipped (details in the yrc server's log)", what))
	}
}

// ningenClient is the client used in production.
type ningenClient struct {
	s   *ningen.State
	dms []discord.Channel // from the API, once per session
}

func (c *ningenClient) Me() (*discord.User, error)       { return c.s.Me() }
func (c *ningenClient) Guilds() ([]discord.Guild, error) { return c.s.Guilds() }
func (c *ningenClient) Channels(g discord.GuildID) ([]discord.Channel, error) {
	return c.s.Channels(g, []discord.ChannelType{discord.GuildText, discord.GuildAnnouncement})
}

// PrivateChannels lists DMs from the API (once per session): the gateway's
// READY can leave out recipients' names, and some DMs. DMs opened since
// come from the cache. Newest first.
func (c *ningenClient) PrivateChannels() ([]discord.Channel, error) {
	cached, err := c.s.PrivateChannels()
	if c.dms == nil {
		dms, rerr := c.s.Client.PrivateChannels()
		if rerr != nil {
			log.Printf("discord: listing DMs: %v (using what the gateway sent)", rerr)
			return cached, err
		}
		c.dms = dms
	}
	out := append([]discord.Channel(nil), c.dms...)
	seen := map[discord.ChannelID]bool{}
	for _, ch := range out {
		seen[ch.ID] = true
	}
	for _, ch := range cached {
		if !seen[ch.ID] {
			out = append(out, ch)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastMessageID > out[j].LastMessageID })
	return out, nil
}

func (c *ningenClient) User(id discord.UserID) (*discord.User, error) { return c.s.Client.User(id) }
func (c *ningenClient) Channel(id discord.ChannelID) (*discord.Channel, error) {
	return c.s.Channel(id)
}
func (c *ningenClient) Messages(ch discord.ChannelID, limit uint) ([]discord.Message, error) {
	return c.s.Client.Messages(ch, limit) // straight from the API, not the cache
}
func (c *ningenClient) MessagesAfter(ch discord.ChannelID, after discord.MessageID, limit uint) ([]discord.Message, error) {
	return c.s.Client.MessagesAfter(ch, after, limit)
}
func (c *ningenClient) SendMessage(ch discord.ChannelID, text string) error {
	_, err := c.s.SendMessageComplex(ch, api.SendMessageData{Content: text})
	return err
}
func (c *ningenClient) Mentions(m *discord.Message) bool {
	return c.s.MessageMentions(m).Has(ningen.MessageMentions)
}
func (c *ningenClient) Subscribe(g discord.GuildID) { c.s.MemberState.Subscribe(g) }

func (c *ningenClient) CreateDM(u discord.UserID) (*discord.Channel, error) {
	return c.s.CreatePrivateChannel(u)
}

// FindUser looks among friends (and other relationships), DM partners,
// then members of servers that are already cached.
func (c *ningenClient) FindUser(username string) (*discord.User, bool) {
	var found *discord.User
	match := func(u discord.User) bool {
		if u.ID.IsValid() && strings.EqualFold(u.Username, username) {
			found = &u
			return true
		}
		return false
	}
	c.s.RelationshipState.Each(func(id discord.UserID, _ discord.RelationshipType) bool {
		r, ok := c.s.RelationshipState.FullRelationship(id)
		return ok && match(r.User)
	})
	if found != nil {
		return found, true
	}
	if dms, err := c.s.PrivateChannels(); err == nil {
		for _, ch := range dms {
			for _, u := range ch.DMRecipients {
				if match(u) {
					return found, true
				}
			}
		}
	}
	if guilds, err := c.s.Guilds(); err == nil {
		for _, g := range guilds {
			members, _ := c.s.Cabinet.Members(g.ID) // what's cached; no requests
			for _, m := range members {
				if match(m.User) {
					return found, true
				}
			}
		}
	}
	return nil, false
}

func (c *ningenClient) ReadUpTo(ch discord.ChannelID) discord.MessageID {
	if rs := c.s.ReadState.ReadState(ch); rs != nil {
		return rs.LastMessageID
	}
	return 0
}

// MarkRead acks a message on Discord. Not through ningen's ReadState: it
// only acks messages in its cache, and yrc fetches history from the API,
// so most aren't. The gateway's MESSAGE_ACK back updates ningen's state.
func (c *ningenClient) MarkRead(ch discord.ChannelID, m discord.MessageID) {
	if err := c.s.Ack(ch, m, &api.Ack{}); err != nil {
		log.Printf("discord: marking %v read up to %v: %v", ch, m, err)
	}
}

func (c *ningenClient) Muted(ch discord.ChannelID) bool {
	return c.s.ChannelIsMuted(ch, ningen.UnreadOpts{})
}

func (c *ningenClient) RequestMembers(g discord.GuildID, ch discord.ChannelID) (err error) {
	// Only for a list not seen yet: ningen panics asking again for a known
	// list of under 100 people (its chunk arithmetic goes negative; YRC-40),
	// and a known list is already being kept up to date.
	if _, err := c.s.MemberState.GetMemberList(g, ch); err == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("discord: panic requesting the member list of %v: %v\n%s", ch, r, debug.Stack())
			err = fmt.Errorf("the Discord library failed (details in the yrc server's log)")
		}
	}()
	c.s.MemberState.RequestMemberList(g, ch, 0)
	return nil
}

// Members reads the channel's lazy member list (online people first, as
// Discord sorts it), named as their messages are.
func (c *ningenClient) Members(g discord.GuildID, ch discord.ChannelID) []core.Member {
	list, err := c.s.MemberState.GetMemberList(g, ch)
	if err != nil {
		return nil
	}
	var out []core.Member
	list.ViewItems(func(items []gateway.GuildMemberListOpItem) {
		for _, it := range items {
			if it.Member != nil {
				out = append(out, core.Member{Nick: displayName(it.Member.User, &it.Member.Member)})
			}
		}
	})
	return out
}
