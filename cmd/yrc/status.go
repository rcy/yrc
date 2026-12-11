package main

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"charm.land/lipgloss/v2"

	"yrc/internal/core"
)

var (
	good = lipgloss.NewStyle().Foreground(lipgloss.Green)
	bad  = lipgloss.NewStyle().Foreground(lipgloss.Red)
)

// bufferStatus describes a buffer's liveness: whether yrcd's network is up
// and, for channels, whether it's actually in the channel.
func bufferStatus(kind string, joined bool, netStatus string) string {
	switch {
	case netStatus != "connected":
		return bad.Render("○ network " + netStatus)
	case kind == "channel" && joined:
		return good.Render("● joined")
	case kind == "channel":
		return warn.Render("○ not joined")
	default:
		return good.Render("● private")
	}
}

// printBuffers writes every network and its channels/queries with status.
func printBuffers(w io.Writer, snap core.Snapshot) {
	if len(snap.Networks) == 0 {
		lipgloss.Fprintln(w, "yrcd has no networks configured")
		return
	}
	byNet := map[int64][]core.BufferView{}
	for _, b := range snap.Buffers {
		if b.Kind != "server" {
			byNet[b.Network] = append(byNet[b.Network], b)
		}
	}
	for i, n := range snap.Networks {
		if i > 0 {
			lipgloss.Fprintln(w)
		}
		state := good.Render("connected") + dim.Render(" as "+n.Nick)
		if n.Status != "connected" {
			state = bad.Render(n.Status)
		}
		lipgloss.Fprintln(w, bold.Render(n.Name)+"  "+state)

		bufs := byNet[n.ID]
		if len(bufs) == 0 {
			lipgloss.Fprintln(w, dim.Render("  (no channels)"))
			continue
		}
		sort.Slice(bufs, func(i, j int) bool {
			if bufs[i].Kind != bufs[j].Kind {
				return bufs[i].Kind == "channel" // channels before queries
			}
			return strings.ToLower(bufs[i].Name) < strings.ToLower(bufs[j].Name)
		})
		width := 0
		for _, b := range bufs {
			width = max(width, lipgloss.Width(b.Name))
		}
		for _, b := range bufs {
			status := bufferStatus(b.Kind, b.Joined, n.Status)
			if n.Status != "connected" {
				status = dim.Render("–") // the network line already says why
			}
			line := "  " + b.Name + strings.Repeat(" ", width-lipgloss.Width(b.Name)+2) + status
			if b.Kind == "channel" && b.Joined {
				line += dim.Render(fmt.Sprintf("  %d members", len(b.Members)))
			}
			lipgloss.Fprintln(w, line)
		}
	}
}
