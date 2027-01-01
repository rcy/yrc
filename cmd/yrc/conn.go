package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

// Messages delivered to the UI.
type (
	eventMsg   store.Event
	historyMsg []store.Event
	statusMsg  string
	noticeMsg  string
	// joinedMsg reports whether yrcd is currently in the channel.
	joinedMsg bool
	// netStatusMsg is the IRC network's status (connected, connecting, ...).
	netStatusMsg string
	// unreadMsg is the server's unread count for the buffer, and how many
	// of those mention us.
	unreadMsg struct{ unread, highlights int }
)

type frame struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

type client struct {
	url, token string
	bufID      int64
	netID      int64
	bufName    string
	// historyLimit is how many messages to load when a session starts.
	historyLimit int
	// historySince, when > 0, loads only messages at or after this unix-ms
	// time (the log command's --since).
	historySince int64
	lastID       atomic.Int64 // newest event seen on any buffer: the resume cursor
	seq          atomic.Int64

	mu   sync.Mutex
	conn *websocket.Conn
	// The ping awaiting its reply, and the timer that drops the connection
	// if none comes (see pingLoop).
	pingID    string
	pingTimer *time.Timer

	// Buffer/network patches seen by call, before run takes over reading.
	seenBufs map[int64]core.BufferView
	seenNets map[int64]core.Network
}

// call sends a request on conn and waits for its reply. It must only be used
// before run starts reading conn. Frames read meanwhile are not lost in
// effect: events are covered by the history fetched when run starts, and
// buffer/network patches are recorded in seenBufs/seenNets.
func (c *client) call(conn *websocket.Conn, op string, args map[string]any) (json.RawMessage, error) {
	return c.callFor(conn, 10*time.Second, op, args)
}

// callFor is call with a custom timeout, for requests yrcd takes a while
// to answer (net_add waits for the IRC server).
func (c *client) callFor(conn *websocket.Conn, timeout time.Duration, op string, args map[string]any) (json.RawMessage, error) {
	id := c.request(op, args)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if c.seenBufs == nil {
		c.seenBufs, c.seenNets = map[int64]core.BufferView{}, map[int64]core.Network{}
	}
	for {
		var f frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			return nil, err
		}
		switch f.Type {
		case "reply":
			if f.ID == id {
				if f.Error != "" {
					return nil, errors.New(f.Error)
				}
				return f.Data, nil
			}
		case "event":
			var ev store.Event
			if json.Unmarshal(f.Data, &ev) == nil && ev.ID > c.lastID.Load() {
				c.lastID.Store(ev.ID)
			}
		case "buffer":
			var b core.BufferView
			if json.Unmarshal(f.Data, &b) == nil {
				c.seenBufs[b.ID] = b
			}
		case "network":
			var n core.Network
			if json.Unmarshal(f.Data, &n) == nil {
				c.seenNets[n.ID] = n
			}
		}
	}
}

// dial connects, says hello and reads the snapshot. When resume is set it
// asks the server to replay everything after lastID.
func (c *client) dial(ctx context.Context, resume bool) (*websocket.Conn, core.Snapshot, error) {
	var snap core.Snapshot
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(dctx, c.url, nil)
	if err != nil {
		return nil, snap, err
	}
	conn.SetReadLimit(16 << 20) // snapshots carry member lists
	hello := map[string]any{"op": "hello", "token": c.token}
	if resume {
		hello["since"] = c.lastID.Load()
	}
	if err := wsjson.Write(dctx, conn, hello); err != nil {
		conn.CloseNow()
		return nil, snap, err
	}
	var f frame
	if err := wsjson.Read(dctx, conn, &f); err != nil {
		conn.CloseNow()
		if websocket.CloseStatus(err) == websocket.StatusPolicyViolation {
			return nil, snap, errors.New("unauthorized: check YRC_TOKEN")
		}
		return nil, snap, err
	}
	if f.Type != "snapshot" {
		conn.CloseNow()
		return nil, snap, fmt.Errorf("expected snapshot, got %q", f.Type)
	}
	if err := json.Unmarshal(f.Data, &snap); err != nil {
		conn.CloseNow()
		return nil, snap, err
	}
	if !resume {
		c.lastID.Store(snap.LastID)
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	return conn, snap, nil
}

// waitFor reads frames from conn until match reports done or an error, or
// the timeout passes. Like call, only for use before run starts reading.
func (c *client) waitFor(conn *websocket.Conn, timeout time.Duration, match func(frame) (bool, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		var f frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			if ctx.Err() != nil {
				return errors.New("timed out waiting for the IRC server")
			}
			return err
		}
		if done, err := match(f); done || err != nil {
			return err
		}
	}
}

// run reads from conn and, when it drops, reconnects and resumes forever.
// sink receives what the connection learns: a *tea.Program for the TUI, or
// a printer for "yrc log -f".
type sink interface{ Send(tea.Msg) }

func (c *client) run(p sink, conn *websocket.Conn) {
	ctx := context.Background()
	first := true
	for {
		err := c.read(ctx, conn, p, first)
		first = false
		for {
			p.Send(statusMsg("disconnected (" + shortErr(err) + "), retrying…"))
			time.Sleep(2 * time.Second)
			var snap core.Snapshot
			conn, snap, err = c.dial(ctx, true)
			if err == nil {
				for _, b := range snap.Buffers {
					if b.ID == c.bufID {
						p.Send(joinedMsg(b.Joined))
						p.Send(unreadMsg{b.Unread, b.Highlights})
					}
				}
				for _, n := range snap.Networks {
					if n.ID == c.netID {
						p.Send(netStatusMsg(n.Status))
					}
				}
				break
			}
		}
	}
}

func (c *client) read(ctx context.Context, conn *websocket.Conn, p sink, first bool) error {
	defer conn.CloseNow()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() { c.pingLoop(conn, stop, pingEvery, pingTimeout); close(stopped) }()
	defer func() { close(stop); <-stopped }()
	var historyID string
	refetch := false
	if first {
		// The initial "ready" may already have been consumed by call, so
		// don't wait for it: we're connected, fetch history now.
		p.Send(statusMsg("connected"))
		historyID = c.request("history", c.historyArgs())
	}
	for {
		var f frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			return err
		}
		switch f.Type {
		case "event":
			var ev store.Event
			if err := json.Unmarshal(f.Data, &ev); err != nil {
				continue
			}
			if ev.ID > c.lastID.Load() {
				c.lastID.Store(ev.ID)
			}
			if ev.BufferID == c.bufID {
				p.Send(eventMsg(ev))
			}
		case "buffer":
			var b core.BufferView
			if json.Unmarshal(f.Data, &b) == nil && b.ID == c.bufID {
				p.Send(joinedMsg(b.Joined))
			}
		case "network":
			var n core.Network
			if json.Unmarshal(f.Data, &n) == nil && n.ID == c.netID {
				p.Send(netStatusMsg(n.Status))
			}
		case "unread":
			var u struct {
				Buffer             int64
				Unread, Highlights int
			}
			if json.Unmarshal(f.Data, &u) == nil && u.Buffer == c.bufID {
				p.Send(unreadMsg{u.Unread, u.Highlights})
			}
		case "buffer_removed":
			var r struct{ ID int64 }
			if json.Unmarshal(f.Data, &r) == nil && r.ID == c.bufID {
				p.Send(noticeMsg("this was removed from the yrc server (yrc rm); its history is gone"))
			}
		case "replay_gap":
			// We were gone too long for a replay; just refetch recent history.
			refetch = true
		case "ready":
			p.Send(statusMsg("connected"))
			if refetch {
				historyID = c.request("history", c.historyArgs())
			}
		case "reply":
			if f.ID != "" && c.pong(f.ID) {
				continue
			}
			if f.ID == historyID && f.ID != "" {
				var evs []store.Event
				json.Unmarshal(f.Data, &evs)
				p.Send(historyMsg(evs))
			} else if f.Error != "" {
				p.Send(noticeMsg(f.Error))
			}
		}
	}
}

// request sends a command on the current connection and returns its ID.
// Replies arrive asynchronously through read.
func (c *client) request(op string, args map[string]any) string {
	id := c.newID(op)
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	write(conn, id, op, args)
	return id
}

func (c *client) newID(op string) string {
	return op + strconv.FormatInt(c.seq.Add(1), 10)
}

// write sends one request; on failure, read notices and reconnects.
func write(conn *websocket.Conn, id, op string, args map[string]any) {
	msg := map[string]any{"op": op, "id": id}
	for k, v := range args {
		msg[k] = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsjson.Write(ctx, conn, msg)
}

// How often the client checks the connection is alive, and how long it
// waits for the answer. Without this, a connection that died quietly
// (the laptop slept, the network changed) can look open for minutes.
var (
	pingEvery   = 15 * time.Second
	pingTimeout = 10 * time.Second
)

// pingLoop sends a "ping" request every so often until stop is closed.
// If one goes timeout without a reply, it closes conn, so read fails
// and run reconnects and resumes. Any reply counts, even an error from a
// server too old to know the op.
func (c *client) pingLoop(conn *websocket.Conn, stop <-chan struct{}, every, timeout time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	defer c.pong("")
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			id := c.newID("ping")
			c.mu.Lock()
			if c.pingTimer != nil { // the last one is still waiting: let it
				c.mu.Unlock()
				continue
			}
			c.pingID = id
			c.pingTimer = time.AfterFunc(timeout, func() { conn.CloseNow() })
			c.mu.Unlock()
			write(conn, id, "ping", nil)
		}
	}
}

// pong reports whether id is the ping awaiting a reply, and if so (or if
// id is empty) stops waiting for it.
func (c *client) pong(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != "" && id != c.pingID {
		return false
	}
	if c.pingTimer != nil {
		c.pingTimer.Stop()
	}
	c.pingID, c.pingTimer = "", nil
	return id != ""
}

func (c *client) send(text string, action bool) {
	c.request("send", map[string]any{"buffer": c.bufID, "text": text, "action": action})
}

// join (re)joins this buffer's channel; yrcd remembers it across restarts.
func (c *client) join() {
	c.request("join", map[string]any{"network": c.netID, "channel": c.bufName})
}

// part leaves this buffer's channel; yrcd also stops autojoining it.
func (c *client) part(reason string) {
	c.request("part", map[string]any{"buffer": c.bufID, "text": reason})
}

func (c *client) markRead(id int64) {
	c.request("mark_read", map[string]any{"buffer": c.bufID, "event_id": id})
}

func shortErr(err error) string {
	if s := websocket.CloseStatus(err); s != -1 {
		return s.String()
	}
	return err.Error()
}

func (c *client) history() int {
	if c.historyLimit > 0 {
		return c.historyLimit
	}
	return 500
}

func (c *client) historyArgs() map[string]any {
	args := map[string]any{"buffer": c.bufID, "limit": c.history()}
	if c.historySince > 0 {
		args["since_time"] = c.historySince
	}
	return args
}
