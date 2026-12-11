// Command yrc is a minimal, ephemeral terminal client for yrcd: it shows
// one buffer's recent messages, streams new ones, and lets you post.
//
//	yrc                # list networks and channels with their status
//	yrc emb            # open #emb, or your private chat with nick emb, if it exists; never joins
//	yrc -j emb         # join #emb
//	yrc @bob           # open a private chat with nick bob
//	yrc libera/emb     # pick the network when there's more than one
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"

	"yrc/internal/core"
)

func main() {
	url := flag.String("url", envOr("YRC_URL", "ws://127.0.0.1:8080/ws"), "yrcd websocket URL (env YRC_URL)")
	token := flag.String("token", os.Getenv("YRC_TOKEN"), "yrcd token (env YRC_TOKEN)")
	join := flag.Bool("j", false, "join the channel (a bare name never joins)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: yrc [flags] [target]

  yrc              list networks and channels with their status
  yrc emb          open #emb, or your private chat with nick emb, if it exists; never joins
  yrc -j emb       join #emb and open it
  yrc @bob         open a private chat with nick bob
  yrc libera/emb   choose the network when there is more than one

`)
		flag.PrintDefaults()
	}
	flag.Parse()
	// Go's flag parsing stops at the first non-flag, so also accept a
	// trailing -j ("yrc emb -j").
	var args []string
	for _, a := range flag.Args() {
		if a == "-j" || a == "--j" {
			*join = true
		} else {
			args = append(args, a)
		}
	}
	if len(args) > 1 || *token == "" || (*join && len(args) == 0) {
		flag.Usage()
		os.Exit(2)
	}

	c := &client{url: *url, token: *token}
	conn, snap, err := c.dial(context.Background(), false)
	if err != nil {
		fatal(err)
	}
	if len(args) == 0 {
		conn.Close(websocket.StatusNormalClosure, "")
		printBuffers(os.Stdout, snap)
		return
	}
	t, err := resolve(snap, args[0], *join)
	if err != nil {
		conn.Close(websocket.StatusNormalClosure, "")
		fmt.Fprintf(os.Stderr, "yrc: %v\n\n", err)
		printBuffers(os.Stderr, snap)
		os.Exit(1)
	}

	// Join only when asked; a query buffer is created on demand.
	buf := t.buf
	joining := false
	switch {
	case *join && (buf == nil || !buf.Joined):
		buf, err = c.callBuffer(conn, "join", map[string]any{"network": t.net.ID, "channel": t.name})
		joining = t.net.Status == "connected"
	case t.kind == "query" && buf == nil:
		buf, err = c.callBuffer(conn, "open", map[string]any{"network": t.net.ID, "target": t.name})
	}
	if err != nil {
		fatal(err)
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
	if _, err := p.Run(); err != nil {
		fatal(err)
	}
}

// callBuffer runs a request whose reply is a buffer.
func (c *client) callBuffer(conn *websocket.Conn, op string, args map[string]any) (*core.BufferView, error) {
	data, err := c.call(conn, op, args)
	if err != nil {
		return nil, err
	}
	var b core.BufferView
	if len(data) == 0 || json.Unmarshal(data, &b) != nil || b.ID == 0 {
		return nil, fmt.Errorf("yrcd sent no buffer in reply to %q; it is probably older than this client, restart it", op)
	}
	return &b, nil
}

// target is what a command-line argument refers to: an existing buffer, or
// (with -j, or @nick) a channel/nick to create.
type target struct {
	net  core.Network
	buf  *core.BufferView // nil if it doesn't exist yet
	name string           // channel or nick name
	kind string           // channel | query
}

// resolve interprets arg, optionally prefixed with "network/":
//
//	@bob        nick bob (existing or new)
//	-j bob      channel #bob (existing or new); "#bob" and "&bob" work too
//	bob         existing channel #bob, else existing query bob; never creates
//	'#bob'      existing channel #bob
func resolve(snap core.Snapshot, arg string, join bool) (target, error) {
	nets := snap.Networks
	netPrefix := ""
	if pre, rest, ok := strings.Cut(arg, "/"); ok {
		for _, n := range snap.Networks {
			if strings.EqualFold(n.Name, pre) {
				nets, arg, netPrefix = []core.Network{n}, rest, n.Name+"/"
				break
			}
		}
	}
	if len(nets) == 0 {
		return target{}, fmt.Errorf("yrcd has no networks configured")
	}

	isChan := strings.HasPrefix(arg, "#") || strings.HasPrefix(arg, "&")
	isNick := strings.HasPrefix(arg, "@")
	if arg == "" || arg == "#" || arg == "&" || arg == "@" {
		return target{}, fmt.Errorf("empty name")
	}
	nick := strings.TrimPrefix(arg, "@")
	if join && isNick {
		return target{}, fmt.Errorf("-j joins channels; to talk to nick %s: yrc %s@%s", nick, netPrefix, nick)
	}
	chanName := arg
	if !isChan {
		chanName = "#" + arg
	}
	// chanForm is the shortest shell-safe way to type chanName: "go" for
	// #go, but '##go' or '&local' need the full, quoted name.
	chanForm := "'" + chanName + "'"
	if rest := strings.TrimPrefix(chanName, "#"); !strings.HasPrefix(chanName, "&") && !strings.HasPrefix(rest, "#") && !strings.HasPrefix(rest, "&") {
		chanForm = rest
	}

	find := func(kind, name string) []target {
		var out []target
		for _, b := range snap.Buffers {
			for _, n := range nets {
				if b.Network == n.ID && b.Kind == kind && strings.EqualFold(b.Name, name) {
					b := b
					out = append(out, target{net: n, buf: &b, name: b.Name, kind: kind})
				}
			}
		}
		return out
	}
	// pick returns the single match, or explains which network to choose.
	pick := func(matches []target, form string) (target, error) {
		if len(matches) == 1 {
			return matches[0], nil
		}
		var opts []string
		for _, m := range matches {
			opts = append(opts, "yrc "+m.net.Name+"/"+form)
		}
		return target{}, fmt.Errorf("%q exists on several networks; use one of:\n  %s", arg, strings.Join(opts, "\n  "))
	}
	// create makes a new target, which needs an unambiguous network.
	create := func(kind, name, form string) (target, error) {
		if len(nets) > 1 {
			var opts []string
			for _, n := range nets {
				if f, ok := strings.CutPrefix(form, "-j "); ok {
					opts = append(opts, "yrc -j "+n.Name+"/"+f)
				} else {
					opts = append(opts, "yrc "+n.Name+"/"+form)
				}
			}
			return target{}, fmt.Errorf("there are several networks; use one of:\n  %s", strings.Join(opts, "\n  "))
		}
		return target{net: nets[0], name: name, kind: kind}, nil
	}

	switch {
	case isNick:
		if m := find("query", nick); len(m) > 0 {
			return pick(m, "@"+nick)
		}
		return create("query", nick, "@"+nick)
	case join:
		if m := find("channel", chanName); len(m) > 0 {
			return pick(m, chanForm)
		}
		return create("channel", chanName, "-j "+chanForm)
	}

	// Plain open: existing buffers only, preferring the channel.
	if m := find("channel", chanName); len(m) > 0 {
		return pick(m, chanForm)
	}
	if !isChan {
		if m := find("query", arg); len(m) > 0 {
			return pick(m, "@"+arg)
		}
	}
	hint := fmt.Sprintf("to join %s: yrc -j %s%s", chanName, netPrefix, chanForm)
	if !isChan {
		hint += fmt.Sprintf("\n  to talk to nick %s: yrc %s@%s", arg, netPrefix, arg)
	}
	return target{}, fmt.Errorf("nothing called %q\n  %s", arg, hint)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "yrc:", err)
	os.Exit(1)
}
