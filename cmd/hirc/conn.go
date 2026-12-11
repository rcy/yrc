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

	"hirc/internal/core"
	"hirc/internal/store"
)

// Messages delivered to the UI.
type (
	eventMsg   store.Event
	historyMsg []store.Event
	statusMsg  string
	noticeMsg  string
	// joinedMsg reports whether hircd is currently in the channel.
	joinedMsg bool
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
	lastID     atomic.Int64 // newest event seen on any buffer: the resume cursor
	seq        atomic.Int64

	mu   sync.Mutex
	conn *websocket.Conn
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
			return nil, snap, errors.New("unauthorized: check HIRC_TOKEN")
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

// run reads from conn and, when it drops, reconnects and resumes forever.
func (c *client) run(p *tea.Program, conn *websocket.Conn) {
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
						p.Send(joinedMsg(b.Kind != "channel" || b.Joined))
					}
				}
				break
			}
		}
	}
}

func (c *client) read(ctx context.Context, conn *websocket.Conn, p *tea.Program, first bool) error {
	defer conn.CloseNow()
	var historyID string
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
				p.Send(joinedMsg(b.Kind != "channel" || b.Joined))
			}
		case "replay_gap":
			// We were gone too long for a replay; just refetch recent history.
			first = true
		case "ready":
			p.Send(statusMsg("connected"))
			if first {
				historyID = c.request("history", map[string]any{"buffer": c.bufID, "limit": 500})
			}
		case "reply":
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
	id := op + strconv.FormatInt(c.seq.Add(1), 10)
	msg := map[string]any{"op": op, "id": id}
	for k, v := range args {
		msg[k] = v
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsjson.Write(ctx, conn, msg) // on failure, read will notice and reconnect
	return id
}

func (c *client) send(text string, action bool) {
	c.request("send", map[string]any{"buffer": c.bufID, "text": text, "action": action})
}

// join (re)joins this buffer's channel; hircd remembers it across restarts.
func (c *client) join() {
	c.request("join", map[string]any{"network": c.netID, "channel": c.bufName})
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
