package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebURL(t *testing.T) {
	for ws, want := range map[string]string{
		"ws://127.0.0.1:8080/ws":          "http://127.0.0.1:8080/",
		"wss://bricks.example:7020/ws":    "https://bricks.example:7020/",
		"wss://example.com/yrc/ws":        "https://example.com/yrc/",
		"ws://localhost:8080/ws?x=1#frag": "http://localhost:8080/",
		"ws://[::1]:8080/ws":              "http://[::1]:8080/",
		"http://127.0.0.1:8080/":          "http://127.0.0.1:8080/",
	} {
		if got, err := webURL(ws); err != nil || got != want {
			t.Errorf("webURL(%q) = %q, %v; want %q", ws, got, err, want)
		}
	}
	if _, err := webURL("ftp://x/ws"); err == nil {
		t.Error("ftp:// should be refused")
	}
}

func TestBrowserCommand(t *testing.T) {
	const u = "http://127.0.0.1:8080/"
	for goos, want := range map[string]string{
		"darwin":  "open " + u,
		"windows": "rundll32 url.dll,FileProtocolHandler " + u,
		"linux":   "xdg-open " + u,
		"freebsd": "xdg-open " + u,
	} {
		name, args := browserCommand(goos, u)
		if got := strings.Join(append([]string{name}, args...), " "); got != want {
			t.Errorf("%s: %q, want %q", goos, got, want)
		}
	}
}

func TestWebRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	var opened []string
	defer func(f func(string) error) { openBrowser = f }(openBrowser)
	openBrowser = func(u string) error { opened = append(opened, u); return nil }

	ws := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if err := (&webCmd{}).Run(&cli{URL: ws}); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 1 || opened[0] != srv.URL+"/" {
		t.Fatalf("opened %v, want %s/", opened, srv.URL)
	}

	// Nothing listening: say so, and don't open anything.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	err := (&webCmd{}).Run(&cli{URL: "ws://" + dead + "/ws"})
	if err == nil || !strings.Contains(err.Error(), "no yrc server is running") || len(opened) != 1 {
		t.Fatalf("dead server: %v, opened %v", err, opened)
	}
}
