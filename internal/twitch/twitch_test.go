package twitch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRefresh(t *testing.T) {
	var got http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got = *r
		switch r.PostForm.Get("refresh_token") {
		case "good":
			w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","expires_in":14400,"token_type":"bearer"}`))
		case "empty":
			w.Write([]byte(`{"refresh_token":"x"}`))
		default:
			w.WriteHeader(400)
			w.Write([]byte(`{"status":400,"message":"Invalid refresh token"}`))
		}
	}))
	defer srv.Close()

	tok, err := Refresh(context.Background(), srv.URL, "cid", "sec", "good")
	if err != nil || tok.AccessToken != "new" || tok.RefreshToken != "rotated" || tok.ExpiresIn != 14400 {
		t.Fatalf("Refresh = %+v, %v", tok, err)
	}
	f := got.PostForm
	if got.Method != "POST" || f.Get("grant_type") != "refresh_token" || f.Get("client_id") != "cid" || f.Get("client_secret") != "sec" {
		t.Fatalf("request = %s %v", got.Method, f)
	}
	// A public client sends no secret.
	if _, err := Refresh(context.Background(), srv.URL, "cid", "", "good"); err != nil || got.PostForm.Has("client_secret") {
		t.Fatalf("public client: %v %v", got.PostForm, err)
	}
	if _, err := Refresh(context.Background(), srv.URL, "cid", "", "bad"); err == nil || !strings.Contains(err.Error(), "Invalid refresh token") {
		t.Fatalf("bad refresh token: %v", err)
	}
	if _, err := Refresh(context.Background(), srv.URL, "cid", "", "empty"); err == nil {
		t.Fatal("a reply without an access token should fail")
	}
}

func TestChatProblem(t *testing.T) {
	for _, c := range []struct {
		v    Validation
		nick string
		want string
	}{
		{Validation{Login: "ryborgh", Scopes: []string{"chat:edit", "chat:read"}}, "RyBorgh", ""},
		{Validation{Login: "ryborgh"}, "ryborgh", "lacks the chat:read and chat:edit scope (it has: none)"},
		{Validation{Login: "ryborgh", Scopes: []string{"chat:read"}}, "ryborgh", "lacks the chat:edit scope (it has: chat:read)"},
		{Validation{Login: "other", Scopes: []string{"chat:edit", "chat:read"}}, "ryborgh", "is for other, but the nick is ryborgh"},
	} {
		got := c.v.ChatProblem(c.nick)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("ChatProblem(%+v, %q) = %q, want %q", c.v, c.nick, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "OAuth good" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"client_id":"cid","login":"ryborgh","scopes":["chat:read"],"user_id":"1","expires_in":100}`))
	}))
	defer srv.Close()
	v, err := Validate(context.Background(), srv.URL, "good")
	if err != nil || v.Login != "ryborgh" || len(v.Scopes) != 1 {
		t.Fatalf("Validate = %+v, %v", v, err)
	}
	if _, err := Validate(context.Background(), srv.URL, "bad"); err == nil {
		t.Fatal("a rejected token should fail")
	}
}
