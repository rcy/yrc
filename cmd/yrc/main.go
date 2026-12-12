// Command yrc is a minimal, ephemeral terminal client for yrcd: it shows
// one buffer's recent messages, streams new ones, and lets you post.
//
// See cli.go for the command-line grammar.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coder/websocket"

	"github.com/rcy/yrc/internal/core"
)

// callBuffer runs a request whose reply is a buffer.
func (c *client) callBuffer(conn *websocket.Conn, op string, args map[string]any) (*core.BufferView, error) {
	data, err := c.call(conn, op, args)
	if err != nil {
		return nil, err
	}
	var b core.BufferView
	if len(data) == 0 || json.Unmarshal(data, &b) != nil || b.ID == 0 {
		return nil, fmt.Errorf("the yrc server sent no buffer in reply to %q; it is probably older than this client, restart it", op)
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
//
// hints phrase resolve's suggestions as commands for the verb being run.
// Each takes a target form (possibly network-prefixed) and returns a full
// command line, or "" to skip that suggestion.
type hints struct {
	rerun func(form string) string // the same command with a corrected target
	nick  func(form string) string // treat the name as a nick ("@bob")
	join  func(form string) string // join it as a channel
}

func resolve(snap core.Snapshot, arg string, join bool, h hints) (target, error) {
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
		return target{}, errors.New("no networks yet; add one with: yrc net add <name> <host>")
	}

	isChan := strings.HasPrefix(arg, "#") || strings.HasPrefix(arg, "&")
	isNick := strings.HasPrefix(arg, "@")
	if arg == "" || arg == "#" || arg == "&" || arg == "@" {
		return target{}, fmt.Errorf("empty name")
	}
	nick := strings.TrimPrefix(arg, "@")
	if join && isNick {
		return target{}, fmt.Errorf("%s is a nick, not a channel; to talk to them: %s", nick, h.nick(netPrefix+"@"+nick))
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
			opts = append(opts, h.rerun(m.net.Name+"/"+form))
		}
		return target{}, fmt.Errorf("%q exists on several networks; use one of:\n  %s", arg, strings.Join(opts, "\n  "))
	}
	// create makes a new target, which needs an unambiguous network.
	create := func(kind, name, form string) (target, error) {
		if len(nets) > 1 {
			var opts []string
			for _, n := range nets {
				opts = append(opts, h.rerun(n.Name+"/"+form))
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
		return create("channel", chanName, chanForm)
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
	var lines []string
	if c := h.join(netPrefix + chanForm); c != "" {
		lines = append(lines, fmt.Sprintf("to join %s: %s", chanName, c))
	}
	if !isChan {
		if c := h.nick(netPrefix + "@" + arg); c != "" {
			lines = append(lines, fmt.Sprintf("to talk to nick %s: %s", arg, c))
		}
	}
	msg := fmt.Sprintf("nothing called %q", arg)
	for _, l := range lines {
		msg += "\n  " + l
	}
	return target{}, errors.New(msg)
}
