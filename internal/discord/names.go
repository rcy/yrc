package discord

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/diamondburned/arikawa/v3/discord"
)

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slug makes a server name short and typeable: "Rust Programming
// Language" becomes "rust-programming-language".
func slug(name string) string {
	s := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if s == "" {
		s = "server"
	}
	return s
}

// serverSlugs gives every server a unique slug. Clashes get -2, -3, ... in
// order of server ID (creation), so the names don't move around.
func serverSlugs(guilds []discord.Guild) map[discord.GuildID]string {
	sorted := append([]discord.Guild(nil), guilds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	out := make(map[discord.GuildID]string, len(sorted))
	used := map[string]bool{}
	for _, g := range sorted {
		base, s := slug(g.Name), slug(g.Name)
		for i := 2; used[s]; i++ {
			s = fmt.Sprintf("%s-%d", base, i)
		}
		used[s] = true
		out[g.ID] = s
	}
	return out
}

// channelName is a server channel's buffer name, e.g. "#rust/general".
// Typed without the "#" it still resolves: yrc open rust/general.
func channelName(serverSlug, channel string) string {
	return "#" + serverSlug + "/" + channel
}

// maxGroupName caps a group DM's name built from its members.
const maxGroupName = 40

// dmName is a private channel's buffer: a query named after the other
// user, or for a group DM a channel named "&" plus its name or members.
func dmName(ch discord.Channel, me discord.UserID) (name, kind string) {
	var others []string
	for _, u := range ch.DMRecipients {
		if u.ID != me && u.Username != "" {
			others = append(others, u.Username)
		}
	}
	if ch.Type == discord.DirectMessage && len(others) > 0 {
		return others[0], "query"
	}
	if ch.Name != "" {
		return "&" + slug(ch.Name), "channel"
	}
	sort.Strings(others)
	name = strings.Join(others, ",")
	if len(name) > maxGroupName {
		name = strings.TrimRight(name[:maxGroupName], ",")
	}
	if name == "" {
		name = ch.ID.String()
	}
	return "&" + name, "channel"
}

// isIDName reports whether a DM's name is only its channel ID: nobody in
// it could be named (yet).
func isIDName(ch discord.Channel, name string) bool {
	return name == "&"+ch.ID.String()
}
