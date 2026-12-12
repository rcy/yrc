package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type webCmd struct{}

// webURL is the web UI's address on the server whose websocket URL is ws:
// the same host, over http(s), at the path the websocket endpoint is under.
func webURL(ws string) (string, error) {
	u, err := url.Parse(ws)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("%s isn't a ws:// or wss:// URL", ws)
	}
	u.Path = strings.TrimSuffix(u.Path, "ws")
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// browserCommand is how to open a URL in the default browser on goos.
func browserCommand(goos, url string) (string, []string) {
	switch goos {
	case "darwin":
		return "open", []string{url}
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", url}
	default: // Linux, the BSDs: whatever the desktop is set to use
		return "xdg-open", []string{url}
	}
}

// openBrowser hands url to the default browser. The openers return once
// they've done that (the browser keeps running), and fail if there's no
// browser to hand it to. Tests replace it.
var openBrowser = func(url string) error {
	name, args := browserCommand(runtime.GOOS, url)
	return exec.Command(name, args...).Run()
}

func (w *webCmd) Run(g *cli) error {
	addr, err := webURL(g.URL)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(addr)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("no yrc server is running at %s (start one with: yrc server start)", addr)
	}
	if err != nil {
		return fmt.Errorf("can't reach the yrc server at %s: %w", addr, err)
	}
	resp.Body.Close()
	fmt.Println(addr)
	if err := openBrowser(addr); err != nil {
		return fmt.Errorf("couldn't open a browser (%v); open the address above yourself", err)
	}
	return nil
}
