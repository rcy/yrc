// Command yrc is a minimal, ephemeral terminal client for yrcd: it shows
// one buffer's recent messages, streams new ones, and lets you post.
//
//	yrc emb            # matches buffer "emb" or "#emb" on any network
//	yrc libera/#emb    # disambiguate by network
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"

	"yrc/internal/core"
)

func main() {
	url := flag.String("url", envOr("YRC_URL", "ws://127.0.0.1:8080/ws"), "yrcd websocket URL (env YRC_URL)")
	token := flag.String("token", os.Getenv("YRC_TOKEN"), "yrcd token (env YRC_TOKEN)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: yrc [flags] <buffer>   e.g. yrc emb, yrc libera/#emb\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || *token == "" {
		flag.Usage()
		os.Exit(2)
	}

	c := &client{url: *url, token: *token}
	conn, snap, err := c.dial(context.Background(), false)
	if err != nil {
		fatal(err)
	}
	buf, netName, err := resolve(snap, flag.Arg(0))
	if err != nil {
		fatal(err)
	}
	c.bufID, c.netID, c.bufName = buf.ID, buf.Network, buf.Name

	m := newModel(c, buf.Name+" · "+netName)
	m.joined = buf.Kind != "channel" || buf.Joined
	p := tea.NewProgram(m)
	go c.run(p, conn)
	if _, err := p.Run(); err != nil {
		fatal(err)
	}
}

// resolve finds the buffer named by arg ("emb", "#emb", or "net/#emb").
func resolve(snap core.Snapshot, arg string) (core.BufferView, string, error) {
	nets := map[int64]string{}
	for _, n := range snap.Networks {
		nets[n.ID] = n.Name
	}
	wantNet, name, hasNet := strings.Cut(arg, "/")
	if !hasNet {
		name, wantNet = arg, ""
	}

	var matches []core.BufferView
	var all []string
	for _, b := range snap.Buffers {
		if b.Kind == "server" {
			continue
		}
		all = append(all, nets[b.Network]+"/"+b.Name)
		if wantNet != "" && !strings.EqualFold(nets[b.Network], wantNet) {
			continue
		}
		if strings.EqualFold(b.Name, name) || (b.Kind == "channel" && strings.EqualFold(b.Name, "#"+name)) {
			matches = append(matches, b)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nets[matches[0].Network], nil
	case 0:
		if len(all) == 0 {
			return core.BufferView{}, "", fmt.Errorf("no buffer matching %q (yrcd has no buffers yet)", arg)
		}
		return core.BufferView{}, "", fmt.Errorf("no buffer matching %q; have:\n  %s", arg, strings.Join(all, "\n  "))
	default:
		var names []string
		for _, b := range matches {
			names = append(names, nets[b.Network]+"/"+b.Name)
		}
		return core.BufferView{}, "", fmt.Errorf("%q is ambiguous: %s", arg, strings.Join(names, ", "))
	}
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
