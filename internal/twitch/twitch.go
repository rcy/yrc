// Package twitch gets new Twitch user access tokens from refresh tokens.
package twitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TokenURL is Twitch's OAuth token endpoint.
const TokenURL = "https://id.twitch.tv/oauth2/token"

// Token is a new access token. Twitch may rotate the refresh token, so the
// one it returns replaces the old one.
type Token struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"` // seconds
}

// Refresh exchanges a refresh token for a new access token at tokenURL.
// clientSecret may be empty for a public client.
func Refresh(ctx context.Context, tokenURL, clientID, clientSecret, refreshToken string) (Token, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Token{}, err
	}
	if resp.StatusCode != http.StatusOK {
		// e.g. {"status":400,"message":"Invalid refresh token"}
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			return Token{}, fmt.Errorf("twitch said: %s (HTTP %d)", e.Message, resp.StatusCode)
		}
		return Token{}, fmt.Errorf("twitch token endpoint: HTTP %d", resp.StatusCode)
	}
	var t Token
	if err := json.Unmarshal(body, &t); err != nil {
		return Token{}, fmt.Errorf("twitch token endpoint: %w", err)
	}
	if t.AccessToken == "" {
		return Token{}, errors.New("twitch token endpoint returned no access token")
	}
	return t, nil
}

// ValidateURL is Twitch's endpoint for checking an access token.
const ValidateURL = "https://id.twitch.tv/oauth2/validate"

// Validation is what Twitch says about an access token.
type Validation struct {
	Login  string   `json:"login"`
	Scopes []string `json:"scopes"`
}

// Validate asks Twitch which user an access token is for and what it may do.
func Validate(ctx context.Context, validateURL, accessToken string) (Validation, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, validateURL, nil)
	if err != nil {
		return Validation{}, err
	}
	req.Header.Set("Authorization", "OAuth "+accessToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Validation{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Validation{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Validation{}, fmt.Errorf("twitch token validation: HTTP %d", resp.StatusCode)
	}
	var v Validation
	if err := json.Unmarshal(body, &v); err != nil {
		return Validation{}, fmt.Errorf("twitch token validation: %w", err)
	}
	return v, nil
}

// ChatProblem says why a token can't be used to chat as nick, or "".
func (v Validation) ChatProblem(nick string) string {
	has := map[string]bool{}
	for _, s := range v.Scopes {
		has[s] = true
	}
	var missing []string
	for _, s := range []string{"chat:read", "chat:edit"} {
		if !has[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		scopes := strings.Join(v.Scopes, " ")
		if scopes == "" {
			scopes = "none"
		}
		return fmt.Sprintf("the Twitch token lacks the %s scope (it has: %s); get a refresh token with the scopes \"chat:read chat:edit\"",
			strings.Join(missing, " and "), scopes)
	}
	if v.Login != "" && !strings.EqualFold(v.Login, nick) {
		return fmt.Sprintf("the Twitch token is for %s, but the nick is %s; they must match", v.Login, nick)
	}
	return ""
}
