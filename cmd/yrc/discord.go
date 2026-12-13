package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/mdp/qrterminal/v3"
	"golang.org/x/term"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/discord"
)

type discordCmd struct {
	Login    discordLoginCmd    `cmd:"" help:"Log in to Discord by scanning a QR code with its phone app, and add it as a network."`
	Channels discordChannelsCmd `cmd:"" help:"List the Discord channels you can join, by server."`
	DMs      discordDMsCmd      `cmd:"" name:"dms" help:"List your Discord DMs, newest first."`
}

type discordLoginCmd struct {
	Name      string `default:"discord" help:"Name for the network, as used in discord/rust/general."`
	WithToken bool   `help:"Paste your account's token instead of scanning a QR code (also when standard input isn't a terminal: echo TOKEN | yrc discord login)."`
}

// tosWarning is said before anyone logs in.
const tosWarning = `This logs yrc in to Discord as you. Discord's terms don't allow third-party
clients on user accounts; accounts that read and post normally are rarely
acted on, but the worst case is a ban. The yrc server keeps the login (a
token, as good as a password) until "yrc net rm".`

func (d *discordLoginCmd) Run(g *cli) error {
	// Check the server first: one too old for Discord would still be sent
	// the token, and drop it.
	s, err := g.connect()
	if err != nil {
		return err
	}
	ok := s.supportsDiscord()
	s.close() // a QR login can take minutes; reconnect after
	if !ok {
		return fmt.Errorf("the yrc server at %s is older than this client and doesn't support Discord; update and restart it first (or point --url/YRC_URL at a newer one)", g.URL)
	}
	fmt.Fprintln(os.Stderr, tosWarning)
	var token string
	if d.WithToken || !term.IsTerminal(int(os.Stdin.Fd())) {
		if token, err = readSecret("Discord token: "); err != nil {
			return err
		}
	} else if token, err = qrLogin(); err != nil {
		return err
	}
	if token = strings.TrimSpace(token); token == "" {
		return errors.New("empty token")
	}
	if s, err = g.connect(); err != nil {
		return err
	}
	defer s.close()
	fmt.Fprintf(os.Stderr, "connecting to Discord (network %s)…\n", d.Name)
	n, err := s.callNetwork("net_add", map[string]any{
		"name": d.Name, "kind": "discord", "config": map[string]string{"token": token},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "yrc: "+strings.ReplaceAll(err.Error(), "\n", "\n  "))
		return errReported
	}
	fmt.Printf("connected to Discord as %s; nothing is joined yet. To see the channels: yrc discord channels\n", n.Nick)
	return nil
}

// qrLogin shows a QR code to scan with the Discord phone app and returns
// the token once it's approved there.
func qrLogin() (string, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Fprintln(os.Stderr, "\nconnecting to Discord's login service…")
	return discord.QRLogin{
		ShowCode: func(url string) {
			fmt.Fprintln(os.Stderr)
			qrterminal.GenerateWithConfig(url, qrterminal.Config{
				Level: qrterminal.L, Writer: os.Stderr, HalfBlocks: true, QuietZone: 1,
				BlackChar: qrterminal.BLACK_BLACK, WhiteChar: qrterminal.WHITE_WHITE,
				BlackWhiteChar: qrterminal.BLACK_WHITE, WhiteBlackChar: qrterminal.WHITE_BLACK,
			})
			fmt.Fprintln(os.Stderr, "Scan this with the Discord app on your phone (in the app: You ▸ the QR")
			fmt.Fprintln(os.Stderr, "code icon, or Settings ▸ Scan QR Code). It expires in a few minutes.")
			fmt.Fprintln(os.Stderr, "Can't scan it? Log in with a token instead: yrc discord login --with-token")
		},
		Scanned: func(username string) {
			fmt.Fprintf(os.Stderr, "scanned by %s; approve the login in the app…\n", username)
		},
	}.Run(ctx)
}

type discordChannelsCmd struct {
	Server  string `arg:"" optional:"" help:"Only servers whose name contains this."`
	Network string `short:"n" help:"The Discord network, when there's more than one."`
}

// discordChannels fetches what a Discord network lists, and the prefix to
// type names with: the network, only when another one could clash.
func discordChannels(g *cli, network string) (chans []core.RemoteChannel, prefix string, err error) {
	s, err := g.connect()
	if err != nil {
		return nil, "", err
	}
	defer s.close()
	n, err := discordNetwork(s.snap.Networks, network)
	if err != nil {
		return nil, "", err
	}
	data, err := s.c.call(s.conn, "channels", map[string]any{"network": n.ID})
	if err != nil {
		return nil, "", err
	}
	if err := json.Unmarshal(data, &chans); err != nil {
		return nil, "", err
	}
	if len(s.snap.Networks) > 1 {
		prefix = n.Name + "/"
	}
	return chans, prefix, nil
}

func (d *discordChannelsCmd) Run(g *cli) error {
	chans, prefix, err := discordChannels(g, d.Network)
	if err != nil {
		return err
	}
	group, shown := "", 0
	for _, ch := range chans {
		if ch.Private {
			continue
		}
		if d.Server != "" && !strings.Contains(strings.ToLower(ch.Group), strings.ToLower(d.Server)) {
			continue
		}
		if ch.Group != group {
			if shown > 0 {
				fmt.Println()
			}
			group = ch.Group
			fmt.Println(bold.Render(group))
		}
		mark := "  "
		if ch.Joined {
			mark = good.Render("● ")
		}
		line := "  " + mark + prefix + strings.TrimPrefix(ch.Name, "#")
		if ch.Topic != "" {
			line += "  " + dim.Render(firstLine(ch.Topic, 60))
		}
		fmt.Println(line)
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(os.Stderr, "no channels")
		return nil
	}
	fmt.Fprintf(os.Stderr, "\njoin one with: yrc join %s<server>/<channel>   (● joined)\n", prefix)
	return nil
}

// supportsDiscord reports whether the server is new enough for Discord.
// Those know the "channels" op (asked here about no network); older ones
// call it unknown.
func (s *session) supportsDiscord() bool {
	_, err := s.c.call(s.conn, "channels", map[string]any{"network": 0})
	return err == nil || !strings.Contains(err.Error(), "unknown op")
}

type discordDMsCmd struct {
	Network string `short:"n" help:"The Discord network, when there's more than one."`
}

func (d *discordDMsCmd) Run(g *cli) error {
	chans, prefix, err := discordChannels(g, d.Network)
	if err != nil {
		return err
	}
	shown := 0
	for _, ch := range chans {
		if !ch.Private {
			continue
		}
		name := ch.Name
		if !strings.HasPrefix(name, "&") {
			name = "@" + name
		}
		fmt.Println("  " + prefix + name)
		shown++
	}
	if shown == 0 {
		fmt.Fprintln(os.Stderr, "no DMs yet; start one with: yrc open @<username>")
		return nil
	}
	fmt.Fprintf(os.Stderr, "\nopen one with: yrc open %s@<name>   (or a new one, by their username)\n", prefix)
	return nil
}

// discordNetwork picks the Discord network: the named one, or the only one.
func discordNetwork(nets []core.Network, name string) (core.Network, error) {
	var found []core.Network
	for _, n := range nets {
		if n.Kind == "discord" && (name == "" || strings.EqualFold(n.Name, name)) {
			found = append(found, n)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) == 0 && name != "":
		return core.Network{}, fmt.Errorf("no Discord network named %s", name)
	case len(found) == 0:
		return core.Network{}, errors.New("no Discord network yet; log in with: yrc discord login")
	default:
		var names []string
		for _, n := range found {
			names = append(names, n.Name)
		}
		return core.Network{}, fmt.Errorf("there are several Discord networks (%s); pick one with -n", strings.Join(names, ", "))
	}
}

func firstLine(s string, max int) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}
