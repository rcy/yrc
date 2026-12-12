package core

import (
	"strings"
	"testing"

	"github.com/rcy/yrc/internal/store"
)

func TestNetChangeApply(t *testing.T) {
	str := func(s string) *string { return &s }
	yes, no := true, false
	cur := store.NetworkSettings{Name: "n", Addr: "a:1", TLS: true, Nick: "me", Password: "pw", SASLUser: "acct", SASLPass: "sp"}
	cases := []struct {
		ch      NetChange
		want    func(store.NetworkSettings) bool
		changed string
		wantErr string
	}{
		{ch: NetChange{SASLUser: str("")}, changed: "SASL login",
			want: func(s store.NetworkSettings) bool { return s.SASLUser == "" && s.SASLPass == "" && s.Password == "pw" }},
		{ch: NetChange{SASLUser: str("other"), SASLPass: str("new")}, changed: "SASL login",
			want: func(s store.NetworkSettings) bool { return s.SASLUser == "other" && s.SASLPass == "new" }},
		{ch: NetChange{SASLUser: str("acct"), SASLPass: str("rotated")}, changed: "SASL login", // new password, same account
			want: func(s store.NetworkSettings) bool { return s.SASLPass == "rotated" }},
		{ch: NetChange{Password: str("")}, changed: "server password",
			want: func(s store.NetworkSettings) bool { return s.Password == "" && s.SASLUser == "acct" }},
		{ch: NetChange{Addr: str("b:2"), TLS: &no, Nick: str("me2")}, changed: "address, TLS, nick",
			want: func(s store.NetworkSettings) bool { return s.Addr == "b:2" && !s.TLS && s.Nick == "me2" }},
		{ch: NetChange{Addr: str("a:1"), TLS: &yes, Nick: str("me"), Password: str("pw"), SASLUser: str("acct"), SASLPass: str("sp")}},
		{ch: NetChange{}},
		{ch: NetChange{SASLUser: str("x")}, wantErr: "needs a password"},
		{ch: NetChange{SASLPass: str("x")}, wantErr: "needs the account"},
		{ch: NetChange{Addr: str("nohost")}, wantErr: "host:port"},
		{ch: NetChange{Nick: str("")}, wantErr: "not a valid nick"},
	}
	for i, c := range cases {
		got, changed, err := c.ch.apply(cur)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%d: err = %v, want %q", i, err, c.wantErr)
			}
			continue
		}
		if err != nil || strings.Join(changed, ", ") != c.changed || (c.want != nil && !c.want(got)) {
			t.Errorf("%d: apply = %+v, %v, %v", i, got, changed, err)
		}
	}
}
