package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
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
		lipgloss.Fprintln(w, "no networks yet; add one with: yrc net add <name> <host>")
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
			if why := failureText(n, time.Now()); why != "" {
				state += bad.Render(": " + why)
			}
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
		statuses := make([]string, len(bufs))
		statusWidth := 0
		for i, b := range bufs {
			statuses[i] = bufferStatus(b.Kind, b.Joined, n.Status)
			if n.Status != "connected" {
				statuses[i] = dim.Render("–") // the network line already says why
			}
			statusWidth = max(statusWidth, lipgloss.Width(statuses[i]))
		}
		// Right-align the counts so members and unread line up down the list.
		countWidth, unreadWidth := 0, 0
		for _, b := range bufs {
			if b.Kind == "channel" && b.Joined {
				countWidth = max(countWidth, len(fmt.Sprint(len(b.Members))))
			}
			if b.Unread > 0 {
				unreadWidth = max(unreadWidth, len(fmt.Sprint(b.Unread)))
			}
		}
		for i, b := range bufs {
			line := "  " + pad(b.Name, width) + "  " + pad(statuses[i], statusWidth)
			sep := "  "
			if b.Kind == "channel" && b.Joined {
				line += "  " + dim.Render(fmt.Sprintf("%*d members", countWidth, len(b.Members)))
				sep = "\t"
			}
			if u := unreadTextWidth(b, unreadWidth); u != "" {
				line += sep + u
			}
			lipgloss.Fprintln(w, strings.TrimRight(line, " "))
		}
	}
}

// unreadText summarizes unread messages: mentions stand out, plain unread
// is quieter. In a private chat every message is addressed to us.
func unreadText(b core.BufferView) string { return unreadTextWidth(b, 0) }

// unreadTextWidth is unreadText with the count right-aligned to width digits.
func unreadTextWidth(b core.BufferView, width int) string {
	n := fmt.Sprintf("%*d unread", width, b.Unread)
	switch {
	case ignored(b) && b.Unread == 0:
		return dim.Render("ignored")
	case ignored(b):
		return dim.Render(n + " (ignored)")
	case b.Unread == 0:
		return ""
	case b.Kind == "query":
		return warn.Render(n)
	case b.Highlights > 0:
		return n + ", " + warn.Render(plural(b.Highlights, "mention"))
	default:
		return n
	}
}

// ignored reports whether the buffer is left out of yrc unread (yrc
// ignore). An empty level, from an older server, means not ignored.
func ignored(b core.BufferView) bool { return b.Notify == store.NotifyNone }

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}

// failureText says why a network that keeps failing isn't connected, e.g.
// "Login authentication failed (86 tries since 14:54)", or "" if it isn't
// failing.
func failureText(n core.Network, now time.Time) string {
	if n.LastError == "" || n.Status == "connected" {
		return ""
	}
	if n.Failures <= 1 {
		return fmt.Sprintf("%s (at %s)", n.LastError, clock(n.LastErrorAt, now))
	}
	return fmt.Sprintf("%s (%d tries since %s)", n.LastError, n.Failures, clock(n.FailingSince, now))
}

// clock formats a unix-ms time as 15:04 if it's today, else Jan 2 15:04.
func clock(ms int64, now time.Time) string {
	t := time.UnixMilli(ms).In(now.Location())
	if y, m, d := t.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2 15:04")
}
