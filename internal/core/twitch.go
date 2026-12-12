package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rcy/yrc/internal/store"
	"github.com/rcy/yrc/internal/twitch"
)

// Twitch access tokens are renewed when they're within refreshEarly of
// expiring, and refreshes (successful or not) are at least refreshEvery
// apart, so a rejected login or a bad refresh token doesn't hammer Twitch.
var (
	refreshEarly = 10 * time.Minute
	refreshEvery = 5 * time.Minute
)

// SetTwitchURLs points token refreshes and validation at other endpoints
// (for tests).
func (c *Core) SetTwitchURLs(token, validate string) {
	c.twitchTokenURL, c.twitchValidateURL = token, validate
}

// LoginPassword returns the server password for the next connection
// attempt. For a network with Twitch auth, it first gets a new access token
// if the current one has expired or is about to, its expiry is unknown, or
// the server rejected the last login, and saves it.
func (h *NetHandle) LoginPassword(ctx context.Context) (string, error) {
	c, n := h.c, h.n
	n.refreshMu.Lock()
	defer n.refreshMu.Unlock()

	c.mu.Lock()
	s, now := n.settings, time.Now()
	t := s.Twitch
	due := t.Expires == 0 || now.UnixMilli() >= t.Expires-refreshEarly.Milliseconds() || n.loginFailed
	if !t.Enabled() || !due {
		c.mu.Unlock()
		return s.Password, nil
	}
	if !n.lastRefresh.IsZero() && now.Sub(n.lastRefresh) < refreshEvery {
		err := n.refreshErr
		c.mu.Unlock()
		if err != nil {
			return "", err
		}
		return s.Password, nil // just refreshed; retrying won't help yet
	}
	c.mu.Unlock()

	tok, err := twitch.Refresh(ctx, c.twitchTokenURL, t.ClientID, t.ClientSecret, t.RefreshToken)
	// Twitch only says "Login unsuccessful" to a token that can't chat, so
	// ask it what the token is for. If asking fails, just try to log in.
	var problem string
	if err == nil {
		if v, verr := twitch.Validate(ctx, c.twitchValidateURL, tok.AccessToken); verr == nil {
			problem = v.ChatProblem(s.Nick)
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if n.removed || n.settings.Twitch.RefreshToken != t.RefreshToken {
		return n.settings.Password, nil // the login was changed meanwhile
	}
	n.lastRefresh = time.Now()
	tx := &Tx{c: c, n: n}
	if err != nil {
		n.refreshErr = fmt.Errorf("couldn't renew the Twitch token: %w", err)
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: n.refreshErr.Error()})
		return "", n.refreshErr
	}
	n.refreshErr = nil
	refresh := tok.RefreshToken
	if refresh == "" {
		refresh = t.RefreshToken
	}
	var expires int64
	if tok.ExpiresIn > 0 {
		expires = n.lastRefresh.Add(time.Duration(tok.ExpiresIn) * time.Second).UnixMilli()
	}
	pw := "oauth:" + tok.AccessToken
	if err := c.store.SaveTwitchToken(n.ID, pw, refresh, expires); err != nil {
		return "", fmt.Errorf("saving the new Twitch token: %w", err)
	}
	n.settings.Password, n.settings.Twitch.RefreshToken, n.settings.Twitch.Expires = pw, refresh, expires
	n.loginFailed = false
	n.TokenExpires = expires
	if problem != "" {
		// Kept anyway: Twitch may have replaced the refresh token.
		n.refreshErr = errors.New(problem)
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "renewed the Twitch token, but " + problem})
		c.publish("network", n.Network)
		return "", n.refreshErr
	}
	text := "renewed the Twitch token"
	if expires != 0 {
		text += time.UnixMilli(expires).Format(" (valid until Jan 2 15:04)")
	}
	tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: text})
	c.publish("network", n.Network)
	return pw, nil
}
