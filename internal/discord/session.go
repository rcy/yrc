package discord

import (
	"context"
	"errors"
	"fmt"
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
	c := &ningenClient{s}

	ended := make(chan error, 1)
	end := func(err error) {
		select {
		case ended <- err:
		default:
		}
	}
	s.AddSyncHandler(func(ev *gateway.MessageCreateEvent) { n.message(&ev.Message, ev.Member) })
	s.AddHandler(func(ev *ningen.ConnectedEvent) {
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

// ningenClient is the client used in production.
type ningenClient struct{ s *ningen.State }

func (c *ningenClient) Me() (*discord.User, error)       { return c.s.Me() }
func (c *ningenClient) Guilds() ([]discord.Guild, error) { return c.s.Guilds() }
func (c *ningenClient) Channels(g discord.GuildID) ([]discord.Channel, error) {
	return c.s.Channels(g, []discord.ChannelType{discord.GuildText, discord.GuildAnnouncement})
}
func (c *ningenClient) PrivateChannels() ([]discord.Channel, error) { return c.s.PrivateChannels() }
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
