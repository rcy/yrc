package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
	"github.com/alecthomas/kong"
	"github.com/coder/websocket"
)

// cli is the command-line grammar:
//
//	yrc                        status listing (same as: yrc ls)
//	yrc <target> [-j]          terminal UI (same as: yrc open <target>)
//	yrc <verb> [flags] [args]  everything else
//
// A first argument that names a verb runs that verb; anything else is a
// target for open. A buffer whose name collides with a verb is reached with
// "yrc open <name>" or "yrc '#name'".
type cli struct {
	URL   string `env:"YRC_URL" default:"${defaultURL}" help:"yrcd websocket URL."`
	Token string `env:"YRC_TOKEN" help:"yrcd token (required)."`

	Ls   lsCmd   `cmd:"" help:"List networks and channels with their status."`
	Open openCmd `cmd:"" default:"withargs" help:"Open a channel or private chat in the terminal UI (the default)."`
}

const description = `Terminal client for yrcd.

Targets:
  emb          #emb, or your private chat with nick emb, if it exists
  @bob         private chat with nick bob (new or existing)
  '#emb'       channel #emb (quote it: # starts a shell comment)
  libera/emb   pick the network when there is more than one

Examples:
  yrc              list networks and channels with their status
  yrc emb          open #emb; never joins
  yrc -j emb       join #emb and open it
  yrc @bob         open a private chat with nick bob`

const defaultURL = "ws://127.0.0.1:8080/ws"

// AfterApply treats empty settings (e.g. an exported but empty YRC_URL) as
// unset, which kong on its own would take literally.
func (c *cli) AfterApply() error {
	if c.URL == "" {
		c.URL = defaultURL
	}
	if c.Token == "" {
		return errors.New("missing token: set YRC_TOKEN or pass --token")
	}
	return nil
}

// errReported means the command already printed its own error output.
var errReported = errors.New("reported")

func main() {
	var c cli
	ctx := kong.Parse(&c,
		kong.Name("yrc"),
		kong.Description(description),
		kong.Vars{"defaultURL": defaultURL},
	)
	err := ctx.Run(&c)
	if errors.Is(err, errReported) {
		os.Exit(1)
	}
	ctx.FatalIfErrorf(err)
}

type lsCmd struct{}

func (lsCmd) Run(g *cli) error {
	c := &client{url: g.URL, token: g.Token}
	conn, snap, err := c.dial(context.Background(), false)
	if err != nil {
		return err
	}
	conn.Close(websocket.StatusNormalClosure, "")
	printBuffers(os.Stdout, snap)
	return nil
}

type openCmd struct {
	Join   bool   `short:"j" help:"Join the channel. A bare name never joins."`
	Target string `arg:"" optional:"" help:"Channel or private chat to open; with none, list everything."`
}

func (o *openCmd) Run(g *cli) error {
	if o.Target == "" {
		if o.Join {
			return errors.New("-j needs a channel to join")
		}
		return lsCmd{}.Run(g)
	}

	c := &client{url: g.URL, token: g.Token}
	conn, snap, err := c.dial(context.Background(), false)
	if err != nil {
		return err
	}
	t, err := resolve(snap, o.Target, o.Join)
	if err != nil {
		conn.Close(websocket.StatusNormalClosure, "")
		fmt.Fprintf(os.Stderr, "yrc: %v\n\n", err)
		printBuffers(os.Stderr, snap)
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
	p := tea.NewProgram(m)
	go c.run(p, conn)
	_, err = p.Run()
	return err
}
