package discord

import (
	"regexp"
	"strings"

	"github.com/diamondburned/arikawa/v3/discord"
)

var (
	userMention    = regexp.MustCompile(`<@!?(\d+)>`)
	roleMention    = regexp.MustCompile(`<@&\d+>`)
	channelMention = regexp.MustCompile(`<#(\d+)>`)
	customEmoji    = regexp.MustCompile(`<a?:(\w+):\d+>`)
)

// maxLines caps how many lines one message becomes.
const maxLines = 15

// recorded reports whether a message is one people wrote (or a reply),
// not a system notice like "X joined the server".
func recorded(m *discord.Message) bool {
	return m.Type == discord.DefaultMessage || m.Type == discord.InlinedReplyMessage
}

// displayName is how a message's author is shown: their server nickname,
// else their display name, else their username.
func displayName(u discord.User, member *discord.Member) string {
	if member != nil && member.Nick != "" {
		return member.Nick
	}
	return u.DisplayOrUsername()
}

// render turns a message into the lines of text yrc shows: mentions as
// @name and #channel, custom emoji as :name:, a reply marked with who it
// answers, and attachments as their URLs.
func render(m *discord.Message, channelName func(discord.ChannelID) string) []string {
	text := userMention.ReplaceAllStringFunc(m.Content, func(s string) string {
		id := userMention.FindStringSubmatch(s)[1]
		for _, u := range m.Mentions {
			if u.ID.String() == id {
				return "@" + displayName(u.User, u.Member)
			}
		}
		return "@user"
	})
	text = roleMention.ReplaceAllString(text, "@role")
	text = channelMention.ReplaceAllStringFunc(text, func(s string) string {
		id, err := discord.ParseSnowflake(channelMention.FindStringSubmatch(s)[1])
		if err == nil {
			if name := channelName(discord.ChannelID(id)); name != "" {
				return name
			}
		}
		return "#channel"
	})
	text = customEmoji.ReplaceAllString(text, ":$1:")

	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	for _, a := range m.Attachments {
		lines = append(lines, a.URL)
	}
	for _, s := range m.Stickers {
		lines = append(lines, "[sticker: "+s.Name+"]")
	}
	if len(lines) == 0 {
		for _, e := range m.Embeds {
			if e.URL != "" {
				lines = append(lines, e.URL)
			} else if e.Title != "" {
				lines = append(lines, e.Title)
			}
		}
	}
	if len(lines) == 0 {
		lines = []string{"[message with no text]"}
	}
	if len(lines) > maxLines {
		lines = append(lines[:maxLines-1], "[…]")
	}
	if r := m.ReferencedMessage; r != nil {
		lines[0] = "↪ " + displayName(r.Author, nil) + ": " + lines[0]
	}
	return lines
}
