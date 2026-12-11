package main

import (
	"fmt"
	"os"
	"strings"
)

// searchCmd prints the messages in one channel or private chat that match
// a query, oldest first.
type searchCmd struct {
	Limit  int      `short:"n" default:"50" help:"At most this many matches (the newest)."`
	JSON   bool     `help:"Print one JSON object per match."`
	Target string   `arg:"" help:"Channel or private chat to search."`
	Query  []string `arg:"" passthrough:"" help:"Words that must all appear, each as a word or the start of one; case doesn't matter."`
}

func (c *searchCmd) query() string { return strings.Join(c.Query, " ") }

func (c *searchCmd) hints() hints {
	q := ""
	for _, w := range c.Query {
		q += " " + shellArg(w)
	}
	cmd := func(f string) string { return "yrc search " + f + q }
	return hints{rerun: cmd, nick: cmd, join: joinHint}
}

func (c *searchCmd) Run(g *cli) error {
	if strings.TrimSpace(c.query()) == "" {
		return fmt.Errorf("nothing to search for; e.g. yrc search %s kernel panic", shellArg(c.Target))
	}
	s, err := g.connect()
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolve(c.Target, false, c.hints())
	if err != nil {
		return err
	}
	if t.buf == nil {
		return fmt.Errorf("no conversation with %s yet", t.name)
	}
	limit := max(c.Limit, 1)
	// One extra tells us whether older matches were left out.
	evs, err := s.fetchBack("search", map[string]any{"buffer": t.buf.ID, "query": c.query()}, "before",
		func(oldest int64) int64 { return oldest }, limit+1)
	if err != nil {
		return err
	}
	more := len(evs) > limit
	if more {
		evs = evs[1:]
	}
	p := &printer{json: c.JSON, network: t.net.Name, buffer: t.buf.Name}
	for _, ev := range evs {
		p.print(ev)
	}
	if c.JSON || !isTerminal(os.Stderr) {
		return nil
	}
	switch {
	case len(evs) == 0:
		fmt.Fprintf(os.Stderr, "no messages in %s match %q\n", t.buf.Name, c.query())
	case more:
		fmt.Fprintf(os.Stderr, "\n(showing the newest %d matches; -n shows more)\n", len(evs))
	}
	return nil
}
