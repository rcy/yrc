package discord

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// fakeRemoteAuth plays Discord's login service and ticket endpoint.
type fakeRemoteAuth struct {
	t       *testing.T
	ending  string // "login" (approve), "cancel", or "badprint"
	captcha bool

	mu     sync.Mutex
	pub    *rsa.PublicKey
	origin string
}

func (f *fakeRemoteAuth) encrypt(b []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ct, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, f.pub, b, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(ct)
}

func (f *fakeRemoteAuth) gateway(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.origin = r.Header.Get("Origin")
	f.mu.Unlock()
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"discord.com"}})
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()
	read := func(op string) raMsg {
		for {
			var m raMsg
			if err := wsjson.Read(ctx, c, &m); err != nil {
				f.t.Errorf("reading %s: %v", op, err)
				return m
			}
			if m.Op != "heartbeat" {
				if m.Op != op {
					f.t.Errorf("got %q, want %q", m.Op, op)
				}
				return m
			}
			wsjson.Write(ctx, c, raMsg{Op: "heartbeat_ack"})
		}
	}
	wsjson.Write(ctx, c, raMsg{Op: "hello", HeartbeatInterval: 20, TimeoutMS: 60000})
	spki, _ := base64.StdEncoding.DecodeString(read("init").EncodedPublicKey)
	pub, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		f.t.Errorf("public key: %v", err)
		return
	}
	f.mu.Lock()
	f.pub = pub.(*rsa.PublicKey)
	f.mu.Unlock()

	nonce := []byte("the nonce, 32 bytes or so, ok!!")
	wsjson.Write(ctx, c, raMsg{Op: "nonce_proof", EncryptedNonce: f.encrypt(nonce)})
	if got := read("nonce_proof").Nonce; got != base64.RawURLEncoding.EncodeToString(nonce) {
		f.t.Errorf("nonce proof = %q", got)
	}
	sum := sha256.Sum256(spki)
	print := base64.RawURLEncoding.EncodeToString(sum[:])
	if f.ending == "badprint" {
		print = "not-yours"
	}
	wsjson.Write(ctx, c, raMsg{Op: "pending_remote_init", Fingerprint: print})
	wsjson.Write(ctx, c, raMsg{Op: "pending_ticket", EncryptedUserPayload: f.encrypt([]byte("1234:0:0:alice"))})
	if f.ending == "cancel" {
		wsjson.Write(ctx, c, raMsg{Op: "cancel"})
		c.Close(websocket.StatusNormalClosure, "")
		return
	}
	wsjson.Write(ctx, c, raMsg{Op: "pending_login", Ticket: "TICKET"})
	c.Close(websocket.StatusNormalClosure, "")
}

func (f *fakeRemoteAuth) login(w http.ResponseWriter, r *http.Request) {
	var body struct{ Ticket string }
	json.NewDecoder(r.Body).Decode(&body)
	if f.captcha {
		w.WriteHeader(400)
		w.Write([]byte(`{"captcha_key":["captcha-required"]}`))
		return
	}
	if body.Ticket != "TICKET" {
		w.WriteHeader(400)
		w.Write([]byte(`{"message":"Invalid ticket"}`))
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"encrypted_token": f.encrypt([]byte("the-token"))})
}

func runQR(t *testing.T, f *fakeRemoteAuth) (token, shown, scanned string, err error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/gw", f.gateway)
	mux.HandleFunc("/login", f.login)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldGW, oldTicket := remoteAuthURL, ticketURL
	remoteAuthURL, ticketURL = "ws"+strings.TrimPrefix(srv.URL, "http")+"/gw", srv.URL+"/login"
	defer func() { remoteAuthURL, ticketURL = oldGW, oldTicket }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token, err = QRLogin{
		ShowCode: func(url string) { shown = url },
		Scanned:  func(u string) { scanned = u },
	}.Run(ctx)
	return token, shown, scanned, err
}

func TestQRLogin(t *testing.T) {
	f := &fakeRemoteAuth{t: t, ending: "login"}
	token, shown, scanned, err := runQR(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if token != "the-token" || scanned != "alice" || !strings.HasPrefix(shown, "https://discord.com/ra/") {
		t.Fatalf("token %q, scanned %q, shown %q", token, scanned, shown)
	}
	if f.origin != "https://discord.com" {
		t.Errorf("origin = %q", f.origin)
	}
}

func TestQRLoginFailures(t *testing.T) {
	if _, _, _, err := runQR(t, &fakeRemoteAuth{t: t, ending: "cancel"}); err != ErrQRCancelled {
		t.Errorf("cancel: %v", err)
	}
	if _, shown, _, err := runQR(t, &fakeRemoteAuth{t: t, ending: "badprint"}); err == nil || shown != "" {
		t.Errorf("bad fingerprint: %v, shown %q; want an error and no code shown", err, shown)
	}
	if _, _, _, err := runQR(t, &fakeRemoteAuth{t: t, ending: "login", captcha: true}); err == nil || !strings.Contains(err.Error(), "--with-token") {
		t.Errorf("captcha: %v", err)
	}
}
