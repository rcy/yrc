package discord

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diamondburned/arikawa/v3/discord"

	"github.com/rcy/yrc/internal/core"
	"github.com/rcy/yrc/internal/hub"
	"github.com/rcy/yrc/internal/store"
)

func TestSlugs(t *testing.T) {
	for in, want := range map[string]string{
		"Rust Programming Language": "rust-programming-language",
		"  Go!! ":                   "go",
		"日本語":                       "server",
		"r/place":                   "r-place",
	} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
	got := serverSlugs([]discord.Guild{{ID: 30, Name: "Go"}, {ID: 10, Name: "go"}, {ID: 20, Name: "GO!"}})
	if got[10] != "go" || got[20] != "go-2" || got[30] != "go-3" {
		t.Fatalf("clashes = %v; want the oldest server to keep the plain name", got)
	}
}

func TestDMNames(t *testing.T) {
	me := discord.UserID(1)
	dm := discord.Channel{ID: 5, Type: discord.DirectMessage, DMRecipients: []discord.User{{ID: 2, Username: "bob"}}}
	if name, kind := dmName(dm, me); name != "bob" || kind != "query" || isIDName(dm, name) {
		t.Errorf("DM = %q %q", name, kind)
	}
	group := discord.Channel{ID: 6, Type: discord.GroupDM, DMRecipients: []discord.User{{ID: 3, Username: "carol"}, {ID: 2, Username: "bob"}}}
	if name, kind := dmName(group, me); name != "&bob,carol" || kind != "channel" {
		t.Errorf("group = %q %q", name, kind)
	}
	unknown := discord.Channel{ID: 7, Type: discord.DirectMessage, DMRecipients: []discord.User{{ID: 9}}}
	if name, _ := dmName(unknown, me); !isIDName(unknown, name) {
		t.Errorf("unknown DM = %q; want its ID", name)
	}
	group.Name = "Weekend Plans"
	if name, _ := dmName(group, me); name != "&weekend-plans" {
		t.Errorf("named group = %q", name)
	}
}

func TestRender(t *testing.T) {
	names := func(id discord.ChannelID) string {
		if id == 42 {
			return "#rust/help"
		}
		return ""
	}
	m := &discord.Message{
		Content:           "hi <@7>, see <#42> and <#99> <:ferris:123> <@&5>\n\nsecond line",
		Mentions:          []discord.GuildUser{{User: discord.User{ID: 7, Username: "ann"}}},
		Attachments:       []discord.Attachment{{URL: "https://cdn.example/pic.png"}},
		ReferencedMessage: &discord.Message{Author: discord.User{Username: "bob"}},
	}
	got := strings.Join(render(m, names), " | ")
	want := "↪ bob: hi @ann, see #rust/help and #channel :ferris: @role | second line | https://cdn.example/pic.png"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := render(&discord.Message{}, names); len(got) != 1 || got[0] != "[message with no text]" {
		t.Errorf("empty = %q", got)
	}
	long := &discord.Message{Content: strings.Repeat("x\n", 40)}
	if got := render(long, names); len(got) != maxLines || got[maxLines-1] != "[…]" {
		t.Errorf("long = %d lines, last %q", len(got), got[len(got)-1])
	}
}

// fakeClient is a Discord account with one server and one DM.
type fakeClient struct {
	me       discord.User
	guilds   []discord.Guild
	channels map[discord.GuildID][]discord.Channel
	dms      []discord.Channel
	history  map[discord.ChannelID][]discord.Message // oldest first
	sent     []string
	after    []discord.MessageID // MessagesAfter calls
	subs     []discord.GuildID
	users    []discord.User // findable by username: friends, server members

	mu      sync.Mutex
	readTo  map[discord.ChannelID]discord.MessageID // Discord's read state
	acks    []string                                // MarkRead calls
	muted   map[discord.ChannelID]bool
	members map[discord.ChannelID][]core.Member
	asked   []discord.ChannelID // RequestMembers calls
	panicky bool                // RequestMembers panics, like a library bug
}

func (f *fakeClient) ReadUpTo(ch discord.ChannelID) discord.MessageID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readTo[ch]
}

func (f *fakeClient) MarkRead(ch discord.ChannelID, m discord.MessageID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readTo == nil {
		f.readTo = map[discord.ChannelID]discord.MessageID{}
	}
	f.readTo[ch] = m
	f.acks = append(f.acks, ch.String()+" "+m.String())
}

func (f *fakeClient) Muted(ch discord.ChannelID) bool { return f.muted[ch] }

func (f *fakeClient) RequestMembers(_ discord.GuildID, ch discord.ChannelID) error {
	f.asked = append(f.asked, ch)
	if f.panicky {
		panic("library bug")
	}
	return nil
}

func (f *fakeClient) Members(_ discord.GuildID, ch discord.ChannelID) []core.Member {
	return f.members[ch]
}

func (f *fakeClient) FindUser(name string) (*discord.User, bool) {
	for _, u := range f.users {
		if strings.EqualFold(u.Username, name) {
			return &u, true
		}
	}
	return nil, false
}

func (f *fakeClient) CreateDM(u discord.UserID) (*discord.Channel, error) {
	for _, ch := range f.dms {
		if ch.Type == discord.DirectMessage && ch.DMRecipients[0].ID == u {
			return &ch, nil
		}
	}
	for _, x := range f.users {
		if x.ID == u {
			ch := discord.Channel{ID: discord.ChannelID(400 + len(f.dms)), Type: discord.DirectMessage, DMRecipients: []discord.User{x}}
			f.dms = append(f.dms, ch)
			return &ch, nil
		}
	}
	return nil, errors.New("unknown user")
}

func (f *fakeClient) Me() (*discord.User, error)       { return &f.me, nil }
func (f *fakeClient) Guilds() ([]discord.Guild, error) { return f.guilds, nil }
func (f *fakeClient) Channels(g discord.GuildID) ([]discord.Channel, error) {
	return f.channels[g], nil
}
func (f *fakeClient) PrivateChannels() ([]discord.Channel, error) { return f.dms, nil }
func (f *fakeClient) Channel(id discord.ChannelID) (*discord.Channel, error) {
	for _, chs := range f.channels {
		for _, ch := range chs {
			if ch.ID == id {
				return &ch, nil
			}
		}
	}
	for _, ch := range f.dms {
		if ch.ID == id {
			return &ch, nil
		}
	}
	return nil, nil
}
func (f *fakeClient) Messages(ch discord.ChannelID, limit uint) ([]discord.Message, error) {
	h := f.history[ch]
	out := append([]discord.Message(nil), h[max(0, len(h)-int(limit)):]...)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // newest first, like Discord
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
func (f *fakeClient) MessagesAfter(ch discord.ChannelID, after discord.MessageID, limit uint) ([]discord.Message, error) {
	f.after = append(f.after, after)
	var out []discord.Message
	for _, m := range f.history[ch] {
		if m.ID > after {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeClient) SendMessage(ch discord.ChannelID, text string) error {
	f.sent = append(f.sent, ch.String()+" "+text)
	return nil
}
func (f *fakeClient) Mentions(m *discord.Message) bool {
	for _, u := range m.Mentions {
		if u.ID == f.me.ID {
			return true
		}
	}
	return false
}
func (f *fakeClient) Subscribe(g discord.GuildID) { f.subs = append(f.subs, g) }

const (
	guild   = discord.GuildID(100)
	general = discord.ChannelID(200)
	random  = discord.ChannelID(201)
	dmBob   = discord.ChannelID(300)
	dmCarol = discord.ChannelID(301)
)

func msg(id discord.MessageID, ch discord.ChannelID, author string, text string) discord.Message {
	m := discord.Message{ID: id, ChannelID: ch, Author: discord.User{ID: discord.UserID(len(author)), Username: author},
		Content: text, Timestamp: discord.NewTimestamp(time.Unix(int64(id), 0))}
	if ch < 300 {
		m.GuildID = guild
	}
	return m
}

func newFake() *fakeClient {
	return &fakeClient{
		me:     discord.User{ID: 1, Username: "me"},
		guilds: []discord.Guild{{ID: guild, Name: "Rust"}},
		channels: map[discord.GuildID][]discord.Channel{guild: {
			{ID: general, GuildID: guild, Type: discord.GuildText, Name: "general", Topic: "all things rust"},
			{ID: random, GuildID: guild, Type: discord.GuildText, Name: "random"},
		}},
		dms: []discord.Channel{{ID: dmBob, Type: discord.DirectMessage, DMRecipients: []discord.User{{ID: 3, Username: "bob"}}}},
		history: map[discord.ChannelID][]discord.Message{
			general: {msg(1001, general, "ann", "old one"), msg(1002, general, "ann", "old two")},
		},
	}
}

type harness struct {
	t   *testing.T
	st  *store.Store
	c   *core.Core
	n   *Network
	net int64
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c, err := core.New(st, hub.New())
	if err != nil {
		t.Fatal(err)
	}
	n := New(store.NetworkSettings{Kind: "discord", Config: map[string]string{"token": "t"}})
	h, err := c.AddNetwork("discord", "", n)
	if err != nil {
		t.Fatal(err)
	}
	n.Attach(h)
	snap, sub := c.Attach()
	c.Detach(sub)
	return &harness{t: t, st: st, c: c, n: n, net: snap.Networks[0].ID}
}

func (h *harness) snap() core.Snapshot {
	s, sub := h.c.Attach()
	h.c.Detach(sub)
	return s
}

// buffer finds a buffer by name, or nil.
func (h *harness) buffer(name string) *core.BufferView {
	for _, b := range h.snap().Buffers {
		if b.Name == name {
			return &b
		}
	}
	return nil
}

// texts is a buffer's messages as "nick: text", oldest first.
func (h *harness) texts(name string) []string {
	h.t.Helper()
	b := h.buffer(name)
	if b == nil {
		return nil
	}
	evs, err := h.st.History(b.ID, 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind == "privmsg" {
			out = append(out, ev.Nick+": "+ev.Text)
		}
	}
	return out
}

func TestRecording(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	if err := h.n.connected(f); err != nil {
		t.Fatal(err)
	}
	if n := h.snap().Networks[0]; n.Nick != "me" || n.Status != "connected" {
		t.Fatalf("network = %+v", n)
	}
	if h.buffer("#rust/general") != nil {
		t.Fatal("a channel was recorded before being joined")
	}

	// Unjoined channel: ignored, unless it mentions us.
	m := msg(2000, random, "ann", "chatter")
	h.n.message(&m, nil)
	if h.buffer("#rust/random") != nil {
		t.Fatal("unjoined chatter was recorded")
	}
	m = msg(2001, random, "ann", "hey <@1>")
	m.Mentions = []discord.GuildUser{{User: f.me}}
	h.n.message(&m, &discord.Member{Nick: "Annie"})
	if got := h.texts("#rust/random"); len(got) != 1 || got[0] != "Annie: hey @me" {
		t.Fatalf("mention = %q", got)
	}
	if b := h.buffer("#rust/random"); b.Joined || b.Highlights != 1 {
		t.Fatalf("mention buffer = %+v; want not joined, 1 highlight", b)
	}

	// DMs are always recorded, as a private chat.
	m = msg(2002, dmBob, "bob", "psst")
	h.n.message(&m, nil)
	if got := h.texts("bob"); len(got) != 1 || h.buffer("bob").Kind != "query" {
		t.Fatalf("dm = %q, %+v", got, h.buffer("bob"))
	}

	// Joining shows recent history, then records live messages once.
	if _, err := h.c.Join(h.net, "#rust/general"); err != nil {
		t.Fatal(err)
	}
	m = msg(2003, general, "ann", "live")
	h.n.message(&m, nil)
	h.n.message(&m, nil) // a duplicate
	want := []string{"ann: old one", "ann: old two", "ann: live"}
	if got := h.texts("#rust/general"); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("general = %q, want %q", got, want)
	}
	if b := h.buffer("#rust/general"); !b.Joined || b.Topic != "all things rust" {
		t.Fatalf("general = %+v", b)
	}
	if len(f.subs) != 1 || f.subs[0] != guild {
		t.Errorf("subscribed to %v", f.subs)
	}

	// Sending goes to the right channel; our echo is recorded as ours.
	if err := h.c.Send(h.buffer("#rust/general").ID, "hello", false); err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 1 || f.sent[0] != "200 hello" {
		t.Fatalf("sent = %q", f.sent)
	}
	m = msg(2004, general, "me", "hello")
	m.Author = f.me
	h.n.message(&m, nil)
	evs, _ := h.st.History(h.buffer("#rust/general").ID, 0, 100)
	if last := evs[len(evs)-1]; !last.Self || last.Data["msgid"] != "2004" {
		t.Fatalf("echo = %+v", last)
	}

	// Unknown channels can't be joined, and leave nothing behind.
	if _, err := h.c.Join(h.net, "#rust/nope"); err == nil || !strings.Contains(err.Error(), "yrc discord channels") {
		t.Fatalf("join nope = %v", err)
	}
	if h.buffer("#rust/nope") != nil {
		t.Fatal("a failed join left a buffer")
	}
	if auto, _ := h.st.Autojoin(h.net); len(auto) != 1 {
		t.Fatalf("autojoin = %v; want only #rust/general", auto)
	}

	// Channels lists both, marking the joined one.
	chans, err := h.n.Channels()
	if err != nil || len(chans) != 3 || !chans[0].Joined || chans[1].Joined || chans[0].Group != "Rust" || !chans[2].Private {
		t.Fatalf("channels = %+v, %v", chans, err)
	}

	// Parting stops recording.
	if err := h.c.Part(h.buffer("#rust/general").ID, ""); err != nil {
		t.Fatal(err)
	}
	m = msg(2005, general, "ann", "after part")
	h.n.message(&m, nil)
	if got := h.texts("#rust/general"); got[len(got)-1] == "ann: after part" {
		t.Fatal("recorded after parting")
	}
}

// After a reconnect, joined channels catch up from the newest message
// recorded, not from scratch.
func TestCatchUp(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	h.n.connected(f)
	if _, err := h.c.Join(h.net, "#rust/general"); err != nil {
		t.Fatal(err)
	}
	h.n.disconnected()

	f.history[general] = append(f.history[general], msg(1003, general, "ann", "missed"))
	f.after = nil
	if err := h.n.connected(f); err != nil {
		t.Fatal(err)
	}
	if len(f.after) != 1 || f.after[0] != 1002 {
		t.Fatalf("caught up after %v; want after 1002", f.after)
	}
	want := "ann: old one|ann: old two|ann: missed"
	if got := strings.Join(h.texts("#rust/general"), "|"); got != want {
		t.Fatalf("general = %q, want %q", got, want)
	}
	if !h.buffer("#rust/general").Joined {
		t.Fatal("not rejoined")
	}
}

// DMs show their conversation so far when they first appear in yrc,
// whether by a new message or by opening them, and catch up after a
// reconnect. New ones can be started with anyone findable.
func TestDMs(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	f.dms = append(f.dms, discord.Channel{ID: dmCarol, Type: discord.DirectMessage, DMRecipients: []discord.User{{ID: 4, Username: "carol"}}})
	f.history[dmBob] = []discord.Message{msg(900, dmBob, "bob", "earlier")}
	f.history[dmCarol] = []discord.Message{msg(901, dmCarol, "carol", "hi from carol")}
	f.users = []discord.User{{ID: 8, Username: "dave"}}
	h.n.connected(f)

	// A message in a DM yrc hasn't shown yet brings the history with it.
	m := msg(2002, dmBob, "bob", "psst")
	f.history[dmBob] = append(f.history[dmBob], m)
	h.n.message(&m, nil)
	if got := strings.Join(h.texts("bob"), "|"); got != "bob: earlier|bob: psst" {
		t.Fatalf("bob = %q", got)
	}

	// Opening an existing DM fetches it.
	if _, err := h.c.Open(h.net, "carol"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.texts("carol"), "|"); got != "carol: hi from carol" {
		t.Fatalf("carol = %q", got)
	}

	// Nobody by that name: an error, and no empty chat left behind.
	if _, err := h.c.Open(h.net, "zed"); err == nil || !strings.Contains(err.Error(), "no Discord user zed") {
		t.Fatalf("open zed = %v", err)
	}
	if h.buffer("zed") != nil {
		t.Fatal("left a chat with nobody")
	}

	// Someone findable: the DM is made on Discord when the first message goes.
	if _, err := h.c.Open(h.net, "dave"); err != nil {
		t.Fatal(err)
	}
	if err := h.c.Send(h.buffer("dave").ID, "hey dave", false); err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 1 || f.sent[0] != "402 hey dave" {
		t.Fatalf("sent = %q", f.sent)
	}

	// The list has the DMs, as private chats.
	chans, err := h.n.Channels()
	if err != nil {
		t.Fatal(err)
	}
	var dms []string
	for _, ch := range chans {
		if ch.Private {
			dms = append(dms, ch.Name)
		}
	}
	if strings.Join(dms, " ") != "bob carol dave" {
		t.Fatalf("dms = %q", dms)
	}

	// After a reconnect, DMs in yrc catch up.
	h.n.disconnected()
	f.history[dmBob] = append(f.history[dmBob], msg(2010, dmBob, "bob", "while you were out"))
	h.n.connected(f)
	if got := h.texts("bob"); got[len(got)-1] != "bob: while you were out" {
		t.Fatalf("bob after reconnect = %q", got)
	}
}

// Read state follows Discord both ways: what was read on the phone is read
// in yrc, and reading in yrc is acked on Discord. Muted channels don't
// count as unread unless they mention you.
func TestReadSyncAndMutes(t *testing.T) {
	ackDelay = 10 * time.Millisecond
	h := newHarness(t)
	f := newFake()
	f.readTo = map[discord.ChannelID]discord.MessageID{general: 1001} // read the first on the phone
	f.muted = map[discord.ChannelID]bool{random: true}
	f.members = map[discord.ChannelID][]core.Member{general: {{Nick: "ann"}, {Nick: "bob"}}}
	h.n.connected(f)
	if _, err := h.c.Join(h.net, "#rust/general"); err != nil {
		t.Fatal(err)
	}
	if b := h.buffer("#rust/general"); b.Unread != 1 {
		t.Fatalf("unread after join = %d; want 1 (1001 was read on Discord)", b.Unread)
	}

	// Read on the phone while yrc is connected.
	h.n.acked(general, 1002)
	if b := h.buffer("#rust/general"); b.Unread != 0 {
		t.Fatalf("unread after a Discord ack = %d", b.Unread)
	}

	// Read in yrc: Discord hears about it.
	m := msg(2003, general, "ann", "new")
	h.n.message(&m, nil)
	b := h.buffer("#rust/general")
	evs, _ := h.st.History(b.ID, 0, 100)
	if err := h.c.MarkRead(b.ID, evs[len(evs)-1].ID); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		acks := strings.Join(f.acks, ",")
		f.mu.Unlock()
		if acks == "200 2003" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("acks = %q, want 200 2003", acks)
		}
	}

	// Muted: shown, but not unread, unless it mentions you.
	if _, err := h.c.Join(h.net, "#rust/random"); err != nil {
		t.Fatal(err)
	}
	m = msg(3000, random, "ann", "noise")
	h.n.message(&m, nil)
	if b := h.buffer("#rust/random"); b.Unread != 0 || len(h.texts("#rust/random")) != 1 {
		t.Fatalf("muted = %+v, %q", b, h.texts("#rust/random"))
	}
	m = msg(3001, random, "ann", "hey <@1>")
	m.Mentions = []discord.GuildUser{{User: f.me}}
	h.n.message(&m, nil)
	if b := h.buffer("#rust/random"); b.Unread != 1 || b.Highlights != 1 {
		t.Fatalf("muted mention = %+v", b)
	}

	// Member lists come as Discord sends them.
	if len(f.asked) == 0 || f.asked[0] != general {
		t.Fatalf("member list requests = %v", f.asked)
	}
	h.n.membersChanged(guild)
	if got := h.buffer("#rust/general").Members; len(got) != 2 || got[0].Nick != "ann" {
		t.Fatalf("members = %+v", got)
	}
}

// A panic while handling a Discord event is contained, logged, and noted
// in the network's server buffer.
func TestRecovered(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	h.n.connected(f)
	f.panicky = true
	func() {
		defer h.n.recovered("message")
		h.n.mu.Lock()
		defer h.n.mu.Unlock()
		h.n.joinLocked(general)
	}()
	h.n.mu.Lock() // not left locked
	h.n.mu.Unlock()
	evs, _ := h.st.History(h.buffer("*").ID, 0, 100)
	if last := evs[len(evs)-1]; !strings.Contains(last.Text, "went wrong handling a Discord message") {
		t.Fatalf("server buffer ends with %q", last.Text)
	}
}

// Reading message by message sends Discord one ack, for the newest.
func TestAcksBatched(t *testing.T) {
	ackDelay = 20 * time.Millisecond
	h := newHarness(t)
	f := newFake()
	h.n.connected(f)
	for _, m := range []uint64{5001, 5002, 5003} {
		h.n.MarkedRead(general.String(), m)
	}
	h.n.MarkedRead(general.String(), 5002) // older than pending: ignored
	time.Sleep(100 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := strings.Join(f.acks, ","); got != "200 5003" {
		t.Fatalf("acks = %q, want one for 5003", got)
	}
}

// rename renames a fake channel.
func (f *fakeClient) rename(id discord.ChannelID, name string) {
	for g, chs := range f.channels {
		for i := range chs {
			if chs[i].ID == id {
				f.channels[g][i].Name = name
			}
		}
	}
}

// Renames on Discord, while yrc was away or live, rename the buffer: its
// history stays and it's still rejoined.
func TestRenames(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	f.history[dmBob] = []discord.Message{msg(900, dmBob, "bob", "hi")}
	h.n.connected(f)
	if _, err := h.c.Join(h.net, "#rust/general"); err != nil {
		t.Fatal(err)
	}
	m := msg(2002, dmBob, "bob", "psst")
	h.n.message(&m, nil)

	// While away: the channel and bob's username were renamed.
	h.n.disconnected()
	f.rename(general, "chat")
	f.dms[0].DMRecipients[0].Username = "robert"
	if err := h.n.connected(f); err != nil {
		t.Fatal(err)
	}
	b := h.buffer("#rust/chat")
	if b == nil || !b.Joined || h.buffer("#rust/general") != nil {
		t.Fatalf("after a rename while away: %+v", h.snap().Buffers)
	}
	if got := h.texts("#rust/chat"); len(got) != 2 || got[0] != "ann: old one" {
		t.Fatalf("history = %q", got)
	}
	if auto, _ := h.st.Autojoin(h.net); len(auto) != 1 || auto[0] != "#rust/chat" {
		t.Fatalf("autojoin = %v", auto)
	}
	if h.buffer("robert") == nil || h.buffer("bob") != nil {
		t.Fatal("the DM didn't follow bob's new username")
	}

	// Live: the server is renamed, so every channel name changes.
	f.guilds[0].Name = "Rust Lang"
	h.n.changed(nil)
	if b := h.buffer("#rust-lang/chat"); b == nil || !b.Joined {
		t.Fatalf("after a server rename: %+v", h.snap().Buffers)
	}
	m = msg(2100, general, "ann", "still here")
	h.n.message(&m, nil)
	if got := h.texts("#rust-lang/chat"); got[len(got)-1] != "ann: still here" {
		t.Fatalf("messages after the rename = %q", got)
	}

	// A channel made while connected can be joined right away.
	f.channels[guild] = append(f.channels[guild], discord.Channel{ID: 202, GuildID: guild, Type: discord.GuildText, Name: "news"})
	h.n.changed(nil)
	if _, err := h.c.Join(h.net, "#rust-lang/news"); err != nil {
		t.Fatalf("joining a new channel: %v", err)
	}

	// Deleted: no longer joined or rejoined, history kept, and said so.
	f.channels[guild] = f.channels[guild][1:] // general/chat gone
	h.n.changed([]discord.ChannelID{general})
	b = h.buffer("#rust-lang/chat")
	if b == nil || b.Joined || len(h.texts("#rust-lang/chat")) == 0 {
		t.Fatalf("after delete: %+v", b)
	}
	if auto, _ := h.st.Autojoin(h.net); len(auto) != 1 || auto[0] != "#rust-lang/news" {
		t.Fatalf("autojoin after delete = %v", auto)
	}
	evs, _ := h.st.History(h.buffer("*").ID, 0, 100)
	if last := evs[len(evs)-1].Text; !strings.Contains(last, "was deleted on Discord") {
		t.Fatalf("server buffer ends with %q", last)
	}
}

// A rename onto a name another buffer has keeps both apart.
func TestRenameClash(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	h.n.connected(f)
	h.c.Join(h.net, "#rust/general")
	h.c.Join(h.net, "#rust/random")
	f.rename(general, "random")
	h.n.changed(nil)
	names := map[string]bool{}
	for _, b := range h.snap().Buffers {
		names[b.Name] = true
	}
	if len(names) != 3 || !names["#rust/random"] { // the server buffer, and the two channels
		t.Fatalf("buffers = %v", names)
	}
	for name := range names {
		if strings.HasPrefix(name, "#rust/random~") {
			return
		}
	}
	t.Fatalf("no suffixed name in %v", names)
}

func (f *fakeClient) User(id discord.UserID) (*discord.User, error) {
	for _, u := range f.users {
		if u.ID == id {
			return &u, nil
		}
	}
	return nil, errors.New("unknown user")
}

// DMs whose recipients came without usernames (as the gateway can send
// them) are named by looking the people up; one that can't be named isn't
// renamed to its ID.
func TestDMNamesLookedUp(t *testing.T) {
	h := newHarness(t)
	f := newFake()
	f.dms[0].DMRecipients = []discord.User{{ID: 3}} // bob, nameless
	f.users = []discord.User{{ID: 3, Username: "bob"}}
	h.n.connected(f)
	chans, _ := h.n.Channels()
	var dms []string
	for _, ch := range chans {
		if ch.Private {
			dms = append(dms, ch.Name)
		}
	}
	if strings.Join(dms, " ") != "bob" {
		t.Fatalf("dms = %q, want bob", dms)
	}
	m := msg(2002, dmBob, "bob", "psst")
	h.n.message(&m, nil)
	if h.buffer("bob") == nil {
		t.Fatal("no buffer for bob")
	}

	// A later session can't look bob up: his chat keeps its name.
	h.n.disconnected()
	f.users = nil
	h.n.users = nil
	h.n.connected(f)
	if h.buffer("bob") == nil || h.buffer("&300") != nil {
		t.Fatalf("buffers = %+v", h.snap().Buffers)
	}
	if err := h.c.Send(h.buffer("bob").ID, "still reachable", false); err != nil {
		t.Fatalf("sending to bob: %v", err)
	}
}
