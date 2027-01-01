package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/alecthomas/kong"
	"github.com/coder/websocket"
)

// cli is the command-line grammar:
//
//	yrc                        status listing (same as: yrc ls)
//	yrc <verb> [flags] [args]  everything else, e.g. yrc open emb
//
// The first word is always a verb, so verbs and channel names never clash.
type cli struct {
	URL   string `env:"YRC_URL" default:"${defaultURL}" help:"The yrc server's websocket URL."`
	Token string `env:"YRC_TOKEN" help:"Token for the yrc server (required; the server takes it too)."`

	Ls       lsCmd       `cmd:"" default:"1" help:"List networks, channels and private chats with their status (the default)."`
	Open     openCmd     `cmd:"" help:"Open a channel or private chat in the terminal UI. Never joins unless -j."`
	Unread   unreadCmd   `cmd:"" help:"Print unread messages. Only looks, unless --mark."`
	Mark     markCmd     `cmd:"" help:"Mark messages read, optionally only up to the ID yrc unread printed."`
	Ignore   ignoreCmd   `cmd:"" help:"Leave a channel or private chat out of yrc unread and activity notices (yrc ls still shows it)."`
	Unignore unignoreCmd `cmd:"" help:"Undo yrc ignore."`
	Log      logCmd      `cmd:"" help:"Print recent messages, or those since a time; -f keeps following."`
	Search   searchCmd   `cmd:"" help:"Print the messages in a channel or private chat that match some words."`
	Send     sendCmd     `cmd:"" help:"Send a message, or each line of standard input."`
	Names    namesCmd    `cmd:"" help:"List the people in a channel."`
	Join     joinCmd     `cmd:"" help:"Join a channel."`
	Part     partCmd     `cmd:"" help:"Leave a channel."`
	Rm       rmCmd       `cmd:"" help:"Remove a channel you've left, or a private chat, and its history."`
	Elisp    elispCmd    `cmd:"" help:"Print the URL of the Emacs client, contrib/emacs/yrc.el."`
	Web      webCmd      `cmd:"" help:"Open the web UI in your browser (it asks for the token the first time)."`
	Net      netCmd      `cmd:"" help:"Add, list, change, connect, disconnect and remove IRC networks."`
	Discord  discordCmd  `cmd:"" help:"Log in to Discord, and list its channels to join."`
	Server   serverCmd   `cmd:"" help:"Run the yrc server, which stays connected to IRC and keeps the history."`
}

const description = `IRC in two parts: a server that stays connected to IRC and keeps the
history (yrc server start), and the commands below, which talk to it.

Targets:
  emb          #emb, or your private chat with nick emb, if it exists
  @bob         private chat with nick bob (new or existing)
  '#emb'       channel #emb (quote it: # starts a shell comment)
  libera/emb   pick the network when there is more than one

Examples:
  yrc                        list everything with status and unread counts
  yrc open emb               open #emb in the terminal UI, if you're in it
  yrc open -j emb            join #emb if needed, and open it
  yrc open @bob              open a private chat with nick bob
  yrc unread                 print unread messages everywhere
  yrc unread --mark emb      print #emb's unread messages and mark them read
  yrc mark --upto 4821       mark read what an earlier yrc unread showed; newer stays unread
  yrc ignore emb             leave #emb out of yrc unread; yrc unignore emb undoes it
  yrc send emb hello there   send to #emb
  make 2>&1 | tail -3 | yrc send @bob   send each line (paced)
  yrc log -f emb             follow #emb, like tail -f
  yrc log --since 2h emb     messages in #emb from the last two hours
  yrc search emb kernel panic   messages in #emb with both words
  yrc names emb              who's in #emb
  yrc web                    open the web UI in your browser
  curl -O $(yrc elisp)       download the Emacs client
  yrc part emb; yrc rm emb   leave #emb, then remove it and its history
  yrc net add oftc irc.oftc.net --sasl rcy   connect to a new network (remembered)
  yrc net set twitch --server-password   change a network's login (also --nick, --addr, --sasl)
  yrc net disconnect oftc    disconnect, and stay disconnected across restarts
  yrc discord login          log in to Discord: scan a QR code with its phone app
  yrc discord channels       list Discord channels; then e.g. yrc join rust/general
  yrc server start           run the server (YRC_TOKEN set, as for every command)`

const defaultURL = "ws://127.0.0.1:8080/ws"

// noServer are the commands that don't talk to the server, so need no token.
var noServer = map[string]bool{"elisp": true}

// AfterApply treats empty settings (e.g. an exported but empty YRC_URL) as
// unset, which kong on its own would take literally.
func (c *cli) AfterApply(ctx *kong.Context) error {
	if c.URL == "" {
		c.URL = defaultURL
	}
	if c.Token == "" && !noServer[ctx.Command()] {
		return errors.New("missing token: set YRC_TOKEN or pass --token")
	}
	return nil
}

// errReported means the command already printed its own error output.
var errReported = errors.New("reported")

func main() {
	var c cli
	k := kong.Must(&c,
		kong.Name("yrc"),
		kong.Description(description),
		kong.Vars{"defaultURL": defaultURL},
	)
	args := os.Args[1:]
	ctx, err := k.Parse(args)
	if err != nil {
		if hint := openHint(k, args); hint != "" {
			fmt.Fprintln(os.Stderr, "yrc:", hint)
			os.Exit(80) // kong's exit code for usage errors
		}
		k.FatalIfErrorf(err)
	}
	err = ctx.Run(&c)
	if errors.Is(err, errReported) {
		os.Exit(1)
	}
	ctx.FatalIfErrorf(err)
}

// openHint explains a first word that isn't a verb, e.g. "yrc emb" (the
// old way to open a buffer), pointing at "yrc open emb".
func openHint(k *kong.Kong, args []string) string {
	verbs := map[string]bool{}
	for _, n := range k.Model.Children {
		verbs[n.Name] = true
	}
	join := ""
	first := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-j" || a == "--join":
			join = "-j "
		case a == "--url" || a == "--token":
			i++ // skip the flag's value
		case strings.HasPrefix(a, "-"):
		case first == "":
			first = a
		}
	}
	if first == "" || verbs[first] {
		return ""
	}
	return fmt.Sprintf("unknown command %q; to open it: yrc open %s%s", first, join, shellArg(first))
}

// shellArg quotes names a shell would mangle, like '#emb'.
func shellArg(s string) string {
	if s == "" {
		return "''"
	}
	if strings.ContainsAny(s[:1], "#&") || strings.ContainsAny(s, " *?![]$'\"") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

type openCmd struct {
	Join   bool   `short:"j" help:"Join the channel if not already in it. Without -j, open never joins."`
	Target string `arg:"" help:"Channel or private chat (@nick) to open."`
}

func (o *openCmd) hints() hints { return openHints(o.Join) }

func openHints(join bool) hints {
	j := ""
	if join {
		j = "-j "
	}
	return hints{
		rerun: func(f string) string { return "yrc open " + j + f },
		nick:  func(f string) string { return "yrc open " + f },
		join:  func(f string) string { return "yrc open -j " + f },
	}
}

func (o *openCmd) Run(g *cli) error {
	c := &client{url: g.URL, token: g.Token}
	conn, snap, err := c.dial(context.Background(), false)
	if err != nil {
		return err
	}
	t, err := resolve(snap, o.Target, o.Join, o.hints())
	if err != nil {
		conn.Close(websocket.StatusNormalClosure, "")
		fmt.Fprintf(os.Stderr, "yrc: %v\n", err)
		return errReported
	}

	// Without -j, only open channels we're in. While the network is down
	// every channel reads as not joined (yrcd rejoins its autojoin channels
	// on reconnect), so open it anyway; the header says the network is down.
	if t.kind == "channel" && !o.Join && !t.buf.Joined && t.net.Status == "connected" {
		conn.Close(websocket.StatusNormalClosure, "")
		fmt.Fprintf(os.Stderr, "yrc: not in %s\n  to join it: yrc open -j %s\n  to read it without joining: yrc log %s\n",
			t.buf.Name, shellArg(o.Target), shellArg(o.Target))
		return errReported
	}

	// Join only when asked; a query buffer is created on demand.
	buf := t.buf
	joining := false
	switch {
	case o.Join && (buf == nil || !buf.Joined):
		buf, err = c.callBuffer(conn, "join", map[string]any{"network": t.net.ID, "channel": t.name})
		joining = t.net.Status == "connected"
	case t.kind == "query" && buf == nil:
		buf, err = c.callBuffer(conn, "open", map[string]any{"network": t.net.ID, "target": t.name})
	}
	if err != nil {
		return err
	}
	// State may have changed while we waited (e.g. the JOIN already landed).
	if b, ok := c.seenBufs[buf.ID]; ok {
		buf.Joined = b.Joined
	}
	if n, ok := c.seenNets[t.net.ID]; ok {
		t.net.Status = n.Status
	}
	c.bufID, c.netID, c.bufName = buf.ID, buf.Network, buf.Name

	m := newModel(c, buf.Name+" · "+t.net.Name, buf.Kind)
	m.joined = buf.Joined
	m.joining = joining && !buf.Joined
	m.netStatus = t.net.Status
	m.unread, m.highlights = buf.Unread, buf.Highlights
	p := tea.NewProgram(m)
	go c.run(p, conn)
	_, err = p.Run()
	if m.report {
		fmt.Print(osc7501("clear")) // don't leave the pane looking busy
	}
	return err
}
