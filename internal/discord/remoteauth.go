package discord

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Discord's "remote authentication": the login a desktop client offers as a
// QR code, which the phone app scans and approves. Written from the
// protocol as documented by discord-userdoccers (docs.discord.food).
var (
	remoteAuthURL = "wss://remote-auth-gateway.discord.gg/?v=2"
	ticketURL     = "https://discord.com/api/v9/users/@me/remote-auth/login"
	authOrigin    = "https://discord.com" // the gateway insists on one of Discord's own
)

// QRLogin is the callbacks of one QR login.
type QRLogin struct {
	// ShowCode is called with the URL to show as a QR code.
	ShowCode func(url string)
	// Scanned is called with the username of whoever scanned it, while
	// they're asked to confirm in the app.
	Scanned func(username string)
}

// ErrQRCancelled means the login was cancelled in the app.
var ErrQRCancelled = errors.New("the login was cancelled in the Discord app")

type raMsg struct {
	Op                   string `json:"op"`
	HeartbeatInterval    int    `json:"heartbeat_interval,omitempty"`
	TimeoutMS            int    `json:"timeout_ms,omitempty"`
	EncodedPublicKey     string `json:"encoded_public_key,omitempty"`
	EncryptedNonce       string `json:"encrypted_nonce,omitempty"`
	Nonce                string `json:"nonce,omitempty"`
	Fingerprint          string `json:"fingerprint,omitempty"`
	EncryptedUserPayload string `json:"encrypted_user_payload,omitempty"`
	Ticket               string `json:"ticket,omitempty"`
}

// Run does the login and returns the user's token. It ends when the code
// is approved, cancelled, expires (a few minutes) or ctx is done.
func (q QRLogin) Run(ctx context.Context) (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", err
	}
	decrypt := func(b64 string) ([]byte, error) {
		ct, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, err
		}
		return rsa.DecryptOAEP(sha256.New(), nil, key, ct, nil)
	}

	conn, _, err := websocket.Dial(ctx, remoteAuthURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {authOrigin}},
	})
	if err != nil {
		return "", fmt.Errorf("connecting to Discord's login service: %w", err)
	}
	defer conn.CloseNow()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	send := func(m raMsg) error { return wsjson.Write(ctx, conn, m) }

	var ticket string
	for ticket == "" {
		var m raMsg
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			if ctx.Err() != nil {
				return "", errors.New("login cancelled")
			}
			return "", raClosed(err)
		}
		switch m.Op {
		case "hello":
			go heartbeat(ctx, send, time.Duration(m.HeartbeatInterval)*time.Millisecond)
			if err := send(raMsg{Op: "init", EncodedPublicKey: base64.StdEncoding.EncodeToString(spki)}); err != nil {
				return "", err
			}
		case "nonce_proof":
			nonce, err := decrypt(m.EncryptedNonce)
			if err != nil {
				return "", fmt.Errorf("decrypting the login nonce: %w", err)
			}
			if err := send(raMsg{Op: "nonce_proof", Nonce: base64.RawURLEncoding.EncodeToString(nonce)}); err != nil {
				return "", err
			}
		case "pending_remote_init":
			sum := sha256.Sum256(spki)
			if m.Fingerprint != base64.RawURLEncoding.EncodeToString(sum[:]) {
				return "", errors.New("Discord's login service answered for a different key; try again")
			}
			q.ShowCode("https://discord.com/ra/" + m.Fingerprint)
		case "pending_ticket":
			payload, err := decrypt(m.EncryptedUserPayload)
			if err != nil {
				return "", fmt.Errorf("decrypting who scanned the code: %w", err)
			}
			// id:discriminator:avatar:username
			if parts := strings.SplitN(string(payload), ":", 4); len(parts) == 4 && q.Scanned != nil {
				q.Scanned(parts[3])
			}
		case "pending_login":
			ticket = m.Ticket
		case "cancel":
			return "", ErrQRCancelled
		}
	}
	conn.Close(websocket.StatusNormalClosure, "")

	encrypted, err := exchangeTicket(ctx, ticket)
	if err != nil {
		return "", err
	}
	token, err := decrypt(encrypted)
	if err != nil {
		return "", fmt.Errorf("decrypting the token: %w", err)
	}
	return string(token), nil
}

func heartbeat(ctx context.Context, send func(raMsg) error, every time.Duration) {
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if send(raMsg{Op: "heartbeat"}) != nil {
				return
			}
		}
	}
}

// raClosed explains how the login service ended the session.
func raClosed(err error) error {
	switch websocket.CloseStatus(err) {
	case 4003:
		return errors.New("the QR code expired before it was approved; run it again")
	case websocket.StatusNormalClosure:
		return ErrQRCancelled
	case -1:
		return fmt.Errorf("Discord's login service: %w", err)
	default:
		return fmt.Errorf("Discord's login service closed the session (%d); run it again", websocket.CloseStatus(err))
	}
}

// exchangeTicket trades the approved login's ticket for the encrypted token.
func exchangeTicket(ctx context.Context, ticket string) (string, error) {
	body, _ := json.Marshal(map[string]string{"ticket": ticket})
	req, err := http.NewRequestWithContext(ctx, "POST", ticketURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", authOrigin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("getting the token: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		EncryptedToken string   `json:"encrypted_token"`
		Message        string   `json:"message"`
		CaptchaKey     []string `json:"captcha_key"`
	}
	json.Unmarshal(data, &out)
	switch {
	case out.EncryptedToken != "":
		return out.EncryptedToken, nil
	case len(out.CaptchaKey) > 0:
		return "", errors.New("Discord wants a captcha for this login, which yrc can't show; log in with a token instead: yrc discord login --with-token")
	case out.Message != "":
		return "", fmt.Errorf("Discord refused the login: %s", out.Message)
	default:
		return "", fmt.Errorf("Discord refused the login (HTTP %d)", resp.StatusCode)
	}
}
