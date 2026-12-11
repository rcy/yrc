package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/term"

	"yrc/internal/core"
	"yrc/internal/store"
)

// netCmd manages the IRC networks yrcd connects to. Networks added here are
// remembered by yrcd; ones from yrcd's config can only be (dis)connected.
type netCmd struct {
	Ls         netLsCmd         `cmd:"" default:"1" help:"List networks with address, nick and status (the default)."`
	Add        netAddCmd        `cmd:"" help:"Add a network, connect to it now and on every restart."`
	Connect    netConnectCmd    `cmd:"" help:"Connect a network, and keep it connected across restarts."`
	Disconnect netDisconnectCmd `cmd:"" help:"Disconnect a network, and keep it disconnected across restarts."`
	Rm         netRmCmd         `cmd:"" aliases:"remove" help:"Disconnect a network and forget its settings (history is kept)."`
}

// network finds a network by name (case-insensitive).
func (s *session) network(name string) (core.Network, error) {
	var names []string
	for _, n := range s.snap.Networks {
		if strings.EqualFold(n.Name, name) {
			return n, nil
		}
		names = append(names, n.Name)
	}
	if len(names) == 0 {
		return core.Network{}, fmt.Errorf("no network called %q (there are none yet: yrc net add)", name)
	}
	return core.Network{}, fmt.Errorf("no network called %q; there are: %s", name, strings.Join(names, ", "))
}

// callNetwork runs a request whose reply is a network.
func (s *session) callNetwork(op string, args map[string]any) (core.Network, error) {
	timeout := 10 * time.Second
	if op == "net_add" {
		timeout = time.Minute // yrcd answers once the IRC server has (up to 45s)
	}
	data, err := s.c.callFor(s.conn, timeout, op, args)
	if err != nil {
		return core.Network{}, err
	}
	var n core.Network
	if len(data) == 0 || json.Unmarshal(data, &n) != nil || n.ID == 0 {
		return n, fmt.Errorf("yrcd sent no network in reply to %q; it is probably older than this client, restart it", op)
	}
	return n, nil
}

// waitConnected waits until a network is connected, or fails with the
// reason yrcd logged in its server buffer (connect errors, ERROR lines).
func (s *session) waitConnected(n core.Network) error {
	if seen, ok := s.c.seenNets[n.ID]; ok && seen.Status == "connected" {
		return nil
	}
	var serverBuf int64
	for id, b := range s.c.seenBufs {
		if b.Network == n.ID && b.Kind == "server" {
			serverBuf = id
		}
	}
	for _, b := range s.snap.Buffers {
		if b.Network == n.ID && b.Kind == "server" {
			serverBuf = b.ID
		}
	}
	err := s.c.waitFor(s.conn, 30*time.Second, func(f frame) (bool, error) {
		switch f.Type {
		case "network":
			var got core.Network
			return json.Unmarshal(f.Data, &got) == nil && got.ID == n.ID && got.Status == "connected", nil
		case "buffer":
			var b core.BufferView
			if json.Unmarshal(f.Data, &b) == nil && b.Network == n.ID && b.Kind == "server" {
				serverBuf = b.ID
			}
		case "event":
			var ev store.Event
			if json.Unmarshal(f.Data, &ev) != nil || serverBuf == 0 || ev.BufferID != serverBuf {
				return false, nil
			}
			// Numeric errors (nick in use, ...) aren't fatal; these are.
			if (ev.Kind == "status" && strings.HasPrefix(ev.Text, "connect failed")) ||
				(ev.Kind == "error" && ev.Data["numeric"] == "") {
				return true, errors.New(ev.Text)
			}
		}
		return false, nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "yrc: %s: %v\n  yrcd keeps retrying in the background; check with: yrc net ls\n  to give up: yrc net rm %s\n",
			n.Name, err, n.Name)
		return errReported
	}
	return nil
}

// ---- ls ----

type netLsCmd struct {
	JSON bool `help:"Print one JSON object per network."`
}

func (l *netLsCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	nets := append([]core.Network(nil), s.snap.Networks...)
	sort.Slice(nets, func(i, j int) bool { return strings.ToLower(nets[i].Name) < strings.ToLower(nets[j].Name) })
	if l.JSON {
		for _, n := range nets {
			out, _ := json.Marshal(n)
			fmt.Println(string(out))
		}
		return nil
	}
	if len(nets) == 0 {
		fmt.Println("no networks yet; add one with: yrc net add <name> <host>")
		return nil
	}
	nameW, addrW := 0, 0
	for _, n := range nets {
		nameW, addrW = max(nameW, len(n.Name)), max(addrW, len(addrText(n)))
	}
	for _, n := range nets {
		status := good.Render("● connected") + dim.Render(" as "+n.Nick)
		switch {
		case !n.Enabled:
			status = dim.Render("○ disconnected (yrc net connect " + n.Name + ")")
		case n.Status != "connected":
			status = bad.Render("○ " + n.Status)
			if why := failureText(n, time.Now()); why != "" {
				status += bad.Render(": " + why)
			}
		}
		line := pad(bold.Render(n.Name), nameW) + "  " + pad(addrText(n), addrW) + "  " + status
		if n.Managed {
			line += dim.Render("  [yrcd config]")
		}
		lipgloss.Fprintln(os.Stdout, line)
	}
	return nil
}

func addrText(n core.Network) string {
	if n.TLS {
		return n.Addr + " (tls)"
	}
	return n.Addr
}

// ---- add ----

type netAddCmd struct {
	Name     string `arg:"" help:"Name for the network, as used in network/#channel."`
	Addr     string `arg:"" help:"Server, as host or host:port. Without a port: 6697 with TLS."`
	Nick     string `help:"Nick to use. Defaults to your nick on your other networks, if they all use the same one."`
	TLS      bool   `help:"Use TLS. On by default, except for port 6667."`
	NoTLS    bool   `name:"no-tls" help:"Don't use TLS."`
	SASL     string `name:"sasl" placeholder:"ACCOUNT" help:"Log in with SASL as ACCOUNT. Asks for the password, or reads it from standard input."`
	ServerPW bool   `name:"server-password" help:"Ask for a server password (sent with PASS)."`
}

// serverAddr applies the defaults: port 6697 with TLS, 6667 without, and
// TLS unless the port is 6667 or --no-tls is given.
func serverAddr(addr string, tlsFlag, noTLS bool) (string, bool, error) {
	if tlsFlag && noTLS {
		return "", false, errors.New("--tls and --no-tls contradict each other")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil { // no port given
		host, port = addr, "6697"
		if noTLS {
			port = "6667"
		}
	}
	if host == "" || strings.ContainsAny(host, " /") {
		return "", false, fmt.Errorf("%q isn't a server address", addr)
	}
	useTLS := !noTLS && (tlsFlag || port != "6667")
	return net.JoinHostPort(host, port), useTLS, nil
}

// defaultNick is the nick used on every existing network, if there's one.
func defaultNick(nets []core.Network) (string, error) {
	nicks := map[string]bool{}
	for _, n := range nets {
		if n.Nick != "" {
			nicks[n.Nick] = true
		}
	}
	if len(nicks) == 1 {
		for n := range nicks {
			return n, nil
		}
	}
	if len(nicks) == 0 {
		return "", errors.New("--nick is required (there are no other networks to copy it from)")
	}
	return "", errors.New("--nick is required (your networks use different nicks)")
}

// readSecret prompts for a secret without echo, or reads a line from
// standard input when it isn't a terminal.
func readSecret(prompt string) (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("reading %s from standard input: %w", strings.TrimSuffix(strings.TrimSpace(prompt), ":"), err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (a *netAddCmd) Run(g *cli) error {
	addr, useTLS, err := serverAddr(a.Addr, a.TLS, a.NoTLS)
	if err != nil {
		return err
	}
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	nick := a.Nick
	if nick == "" {
		if nick, err = defaultNick(s.snap.Networks); err != nil {
			return err
		}
	}
	args := map[string]any{"name": a.Name, "addr": addr, "tls": useTLS, "nick": nick}
	if a.ServerPW {
		if args["password"], err = readSecret("server password for " + a.Name + ": "); err != nil {
			return err
		}
	}
	if a.SASL != "" {
		pw, err := readSecret("SASL password for " + a.SASL + ": ")
		if err != nil {
			return err
		}
		if pw == "" {
			return errors.New("empty SASL password")
		}
		args["sasl_user"], args["sasl_pass"] = a.SASL, pw
	}

	shown := addr
	if useTLS {
		shown += " (tls)"
	}
	fmt.Fprintf(os.Stderr, "connecting to %s (%s)…\n", a.Name, shown)
	// yrcd answers once the server has accepted us; if it can't connect, it
	// keeps nothing, so there's nothing to clean up here.
	n, err := s.callNetwork("net_add", args)
	if err != nil {
		// yrcd's report spans several lines (what was tried, what the
		// server said); indent everything after the first.
		lines := strings.Split(err.Error(), "\n")
		fmt.Fprintln(os.Stderr, "yrc: "+lines[0])
		for _, l := range lines[1:] {
			fmt.Fprintln(os.Stderr, "  "+l)
		}
		return errReported
	}
	fmt.Printf("connected to %s as %s; yrcd will reconnect it on restart\n", n.Name, n.Nick)
	return nil
}

// ---- connect / disconnect / rm ----

type netConnectCmd struct {
	Network string `arg:"" help:"Network name."`
}

func (c *netConnectCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	n, err := s.network(c.Network)
	if err != nil {
		return err
	}
	if n.Enabled && n.Status == "connected" {
		fmt.Printf("already connected to %s\n", n.Name)
		return nil
	}
	if n, err = s.callNetwork("net_connect", map[string]any{"network": n.ID}); err != nil {
		return err
	}
	if err := s.waitConnected(n); err != nil {
		return err
	}
	fmt.Printf("connected to %s as %s\n", n.Name, n.Nick)
	return nil
}

type netDisconnectCmd struct {
	Network string `arg:"" help:"Network name."`
}

func (d *netDisconnectCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	n, err := s.network(d.Network)
	if err != nil {
		return err
	}
	if !n.Enabled {
		fmt.Printf("%s is already disconnected\n", n.Name)
		return nil
	}
	if _, err := s.callNetwork("net_disconnect", map[string]any{"network": n.ID}); err != nil {
		return err
	}
	fmt.Printf("disconnected from %s; it stays disconnected until: yrc net connect %s\n", n.Name, n.Name)
	return nil
}

type netRmCmd struct {
	Network string `arg:"" help:"Network name."`
}

func (r *netRmCmd) Run(g *cli) error {
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	n, err := s.network(r.Network)
	if err != nil {
		return err
	}
	if _, err := s.c.call(s.conn, "net_remove", map[string]any{"network": n.ID}); err != nil {
		return err
	}
	fmt.Printf("removed %s; its history is kept, and adding %s again brings it back\n", n.Name, n.Name)
	return nil
}
