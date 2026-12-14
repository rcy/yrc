package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type nopSink struct{}

func (nopSink) Send(tea.Msg) {}

// pingServer accepts one WebSocket and answers pings when answer is set;
// it never sends anything else.
func pingServer(t *testing.T, answer bool) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var req map[string]any
			if err := wsjson.Read(r.Context(), conn, &req); err != nil {
				return
			}
			if answer && req["op"] == "ping" {
				wsjson.Write(r.Context(), conn, map[string]any{"type": "reply", "id": req["id"], "data": "pong"})
			}
		}
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func shortPings(t *testing.T) {
	every, timeout := pingEvery, pingTimeout
	pingEvery, pingTimeout = 20*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { pingEvery, pingTimeout = every, timeout })
}

// readFor runs read on conn and reports whether it ended within d.
func readFor(c *client, conn *websocket.Conn, d time.Duration) bool {
	c.conn = conn
	done := make(chan error, 1)
	go func() { done <- c.read(context.Background(), conn, nopSink{}, false) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		conn.CloseNow()
		<-done
		return false
	}
}

func TestPingDropsSilentConnection(t *testing.T) {
	shortPings(t)
	if !readFor(&client{}, pingServer(t, false), 2*time.Second) {
		t.Fatal("a connection that never answers pings was kept open")
	}
}

func TestPingKeepsAnsweringConnection(t *testing.T) {
	shortPings(t)
	if readFor(&client{}, pingServer(t, true), 500*time.Millisecond) {
		t.Fatal("a connection that answers pings was dropped")
	}
}
