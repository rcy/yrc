package server

import (
	"fmt"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/discord"
	"github.com/rcy/yrc/internal/irc"
	"github.com/rcy/yrc/internal/store"
)

// connector makes the connection for a network's kind of backend.
func connector(s store.NetworkSettings) core.Connection {
	switch {
	case s.IsIRC():
		return irc.New(irc.Config{Name: s.Name, Addr: s.Addr, TLS: s.TLS, Nick: s.Nick, User: s.User,
			RealName: s.RealName, Password: s.Password, SASLUser: s.SASLUser, SASLPass: s.SASLPass})
	case s.Kind == "discord":
		return discord.New(s)
	default:
		return &unsupported{err: fmt.Errorf("unsupported network kind %q", s.Kind)}
	}
}

// unsupported stands in for a backend this build doesn't have (say, a
// database from a newer yrc). Each connect fails with the reason, so the
// network shows why it's down, and adding one is undone.
type unsupported struct {
	h   *core.NetHandle
	err error
}

func (u *unsupported) Attach(h *core.NetHandle) { u.h = h }

func (u *unsupported) Run() {
	u.h.Do(func(tx *core.Tx) {
		tx.SetStatus("connecting")
		tx.Emit(tx.ServerBuffer(), store.Event{Kind: "status", Text: "connect failed: " + u.err.Error()})
		tx.ConnectionEnded(u.err)
		tx.SetStatus("disconnected")
	})
}

func (u *unsupported) Close() {}

func (u *unsupported) Privmsg(string, string) error { return u.err }
func (u *unsupported) Action(string, string) error  { return u.err }
func (u *unsupported) Join(string) error            { return u.err }
func (u *unsupported) Part(string, string) error    { return u.err }
func (u *unsupported) HasEcho() bool                { return false }
