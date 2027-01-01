// Package api serves the frontend protocol over WebSocket.
//
// Every frame is a JSON object. Server -> client:
//
//	{"type": "snapshot",    "data": core.Snapshot}
//	{"type": "event",       "data": store.Event}
//	{"type": "replay_gap"}  // too far behind; drop cached events, refetch history
//	{"type": "ready"}       // replay finished, live from here
//	{"type": "network" | "buffer" | "members" | "member" | "read_marker", "data": ...}
//	{"type": "reply", "id": "...", "data": ..., "error": "..."}
//
// Client -> server: {"op": "...", "id": "...", ...args}. The first frame must
// be {"op": "hello", "token": "...", "since": <last event id seen, optional>}.
//
// Notify level:
//
//	{"op": "set_notify", "buffer": <id>, "notify": "all" | "none"}
//
// replies with the updated BufferView, and every connected client gets a
// "buffer" frame with it. notify is a hint for clients about whether to
// announce activity in the buffer; unread counts still include buffers set
// to "none".
package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/store"
)

// maxReplay is how many missed events we'll replay on resume before telling
// the client to resync from history instead.
const maxReplay = 5000

type Server struct {
	Core  *core.Core
	Token string
}

type request struct {
	ID        string `json:"id,omitempty"`
	Op        string `json:"op"`
	Token     string `json:"token,omitempty"`
	Since     *int64 `json:"since,omitempty"`
	Buffer    int64  `json:"buffer,omitempty"`
	Network   int64  `json:"network,omitempty"`
	Target    string `json:"target,omitempty"`
	Channel   string `json:"channel,omitempty"`
	Text      string `json:"text,omitempty"`
	Line      string `json:"line,omitempty"`
	Action    bool   `json:"action,omitempty"`
	Before    int64  `json:"before,omitempty"`
	SinceTime int64  `json:"since_time,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Query     string `json:"query,omitempty"`
	EventID   int64  `json:"event_id,omitempty"`
	Upto      int64  `json:"upto,omitempty"`
	Notify    string `json:"notify,omitempty"`

	// net_add
	Kind     string            `json:"kind,omitempty"`   // irc unless set
	Config   map[string]string `json:"config,omitempty"` // a non-IRC backend's settings
	Name     string            `json:"name,omitempty"`
	Addr     string            `json:"addr,omitempty"`
	TLS      bool              `json:"tls,omitempty"`
	Nick     string            `json:"nick,omitempty"`
	Password string            `json:"password,omitempty"`
	SASLUser string            `json:"sasl_user,omitempty"`
	SASLPass string            `json:"sasl_pass,omitempty"`

	TwitchClientID     string `json:"twitch_client_id,omitempty"`
	TwitchClientSecret string `json:"twitch_client_secret,omitempty"`
	TwitchRefreshToken string `json:"twitch_refresh_token,omitempty"`

	// net_set: only the settings to change
	Set core.NetChange `json:"set"`
}

type frame struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if err := s.session(ctx, c); err != nil && !isClosed(err) {
		log.Printf("api: %s: %v", r.RemoteAddr, err)
	}
}

func (s *Server) session(ctx context.Context, c *websocket.Conn) error {
	// Handshake.
	hctx, hcancel := context.WithTimeout(ctx, 10*time.Second)
	var hello request
	err := wsjson.Read(hctx, c, &hello)
	hcancel()
	if err != nil {
		return err
	}
	if hello.Op != "hello" || subtle.ConstantTimeCompare([]byte(hello.Token), []byte(s.Token)) != 1 {
		c.Close(websocket.StatusPolicyViolation, "unauthorized")
		return nil
	}

	snap, sub := s.Core.Attach()
	defer s.Core.Detach(sub)

	if err := wsjson.Write(ctx, c, frame{Type: "snapshot", Data: snap}); err != nil {
		return err
	}
	if hello.Since != nil && *hello.Since < snap.LastID {
		evs, err := s.Core.EventsBetween(*hello.Since, snap.LastID, maxReplay+1)
		if err != nil {
			return err
		}
		if len(evs) > maxReplay {
			if err := wsjson.Write(ctx, c, frame{Type: "replay_gap"}); err != nil {
				return err
			}
		} else {
			for _, ev := range evs {
				if err := wsjson.Write(ctx, c, frame{Type: "event", Data: ev}); err != nil {
					return err
				}
			}
		}
	}
	if err := wsjson.Write(ctx, c, frame{Type: "ready"}); err != nil {
		return err
	}

	// Steady state: one writer goroutine (this one) owns all writes so
	// replies and live messages are never interleaved mid-frame.
	replies := make(chan frame, 16)
	readErr := make(chan error, 1)
	go func() { readErr <- s.readLoop(ctx, c, replies) }()

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-sub.C:
			if !ok {
				// Dropped for being too slow; the client will reconnect and resume.
				c.Close(websocket.StatusTryAgainLater, "too slow")
				return nil
			}
			if err := c.Write(ctx, websocket.MessageText, msg); err != nil {
				return err
			}
		case f := <-replies:
			if err := wsjson.Write(ctx, c, f); err != nil {
				return err
			}
		case <-ping.C:
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(pctx)
			pcancel()
			if err != nil {
				return err
			}
		case err := <-readErr:
			return err
		}
	}
}

func (s *Server) readLoop(ctx context.Context, c *websocket.Conn, replies chan<- frame) error {
	for {
		var req request
		if err := wsjson.Read(ctx, c, &req); err != nil {
			return err
		}
		data, err := s.dispatch(req)
		f := frame{Type: "reply", ID: req.ID, Data: data}
		if err != nil {
			f.Error = err.Error()
		}
		select {
		case replies <- f:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Server) dispatch(req request) (any, error) {
	cr := s.Core
	switch req.Op {
	case "send":
		if req.Text == "" {
			return nil, errors.New("empty message")
		}
		if req.Target != "" {
			return nil, cr.SendTo(req.Network, req.Target, req.Text, req.Action)
		}
		return nil, cr.Send(req.Buffer, req.Text, req.Action)
	case "join":
		return cr.Join(req.Network, req.Channel)
	case "open":
		return cr.Open(req.Network, req.Target)
	case "part":
		return nil, cr.Part(req.Buffer, req.Text) // text: optional part reason
	case "remove":
		return nil, cr.Remove(req.Buffer)
	case "raw":
		return nil, cr.Raw(req.Network, req.Line)
	case "channels": // the channels a network's user could join, if it can say
		return cr.Channels(req.Network)
	case "mark_read":
		return nil, cr.MarkRead(req.Buffer, req.EventID)
	case "history":
		if req.SinceTime > 0 {
			return cr.HistorySince(req.Buffer, req.Before, req.SinceTime, req.Limit)
		}
		return cr.History(req.Buffer, req.Before, req.Limit)
	case "unread":
		return cr.UnreadMessages(req.Buffer, req.Upto, req.Limit)
	case "mark_all_read": // upto: event ID (0 = now); replies with the ID used
		return cr.MarkAllRead(req.Upto)
	case "set_notify":
		return cr.SetNotify(req.Buffer, req.Notify)
	case "net_add":
		return cr.NetAdd(store.NetworkSettings{Name: req.Name, Kind: req.Kind, Config: req.Config,
			Addr: req.Addr, TLS: req.TLS, Nick: req.Nick,
			Password: req.Password, SASLUser: req.SASLUser, SASLPass: req.SASLPass,
			Twitch: store.TwitchAuth{ClientID: req.TwitchClientID, ClientSecret: req.TwitchClientSecret, RefreshToken: req.TwitchRefreshToken}})
	case "net_set":
		return cr.NetSet(req.Network, req.Set)
	case "net_connect":
		return cr.NetConnect(req.Network)
	case "net_disconnect":
		return cr.NetDisconnect(req.Network)
	case "net_remove":
		return nil, cr.NetRemove(req.Network)
	case "search":
		return cr.Search(req.Buffer, req.Before, req.Query, req.Limit)
	case "ping": // clients check the connection is alive; see the client ping loops
		return "pong", nil
	default:
		return nil, errors.New("unknown op: " + req.Op)
	}
}

func isClosed(err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	switch websocket.CloseStatus(err) {
	case websocket.StatusNormalClosure, websocket.StatusGoingAway:
		return true
	}
	return false
}
