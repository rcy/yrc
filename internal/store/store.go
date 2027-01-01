// Package store persists networks, buffers, events and read markers in SQLite.
//
// Event IDs are the global sync cursor: they are assigned by SQLite
// (AUTOINCREMENT, so never reused) and are strictly increasing in commit order
// as long as all writes go through a single writer (see core.Core).
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS networks (
	id   INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE
);

CREATE TABLE IF NOT EXISTS buffers (
	id         INTEGER PRIMARY KEY,
	network_id INTEGER NOT NULL REFERENCES networks(id),
	name       TEXT NOT NULL,   -- display name, e.g. "#Go-Nuts"
	key        TEXT NOT NULL,   -- casefolded name, used for lookup
	kind       TEXT NOT NULL,   -- server | channel | query
	UNIQUE (network_id, key)
);

CREATE TABLE IF NOT EXISTS events (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	buffer_id INTEGER NOT NULL REFERENCES buffers(id),
	time      INTEGER NOT NULL, -- unix milliseconds
	kind      TEXT NOT NULL,
	nick      TEXT NOT NULL DEFAULT '',
	text      TEXT NOT NULL DEFAULT '',
	self      INTEGER NOT NULL DEFAULT 0,
	data      TEXT              -- JSON, kind-specific extras
);
CREATE INDEX IF NOT EXISTS events_buffer_id ON events (buffer_id, id);

CREATE VIRTUAL TABLE IF NOT EXISTS events_fts USING fts5 (
	text, content = 'events', content_rowid = 'id'
);
CREATE TRIGGER IF NOT EXISTS events_fts_insert AFTER INSERT ON events
WHEN new.text != '' BEGIN
	INSERT INTO events_fts (rowid, text) VALUES (new.id, new.text);
END;

CREATE TABLE IF NOT EXISTS read_markers (
	buffer_id INTEGER PRIMARY KEY REFERENCES buffers(id),
	event_id  INTEGER NOT NULL
);
`

type Store struct {
	db *sql.DB
}

type Buffer struct {
	ID        int64  `json:"id"`
	NetworkID int64  `json:"network"`
	Name      string `json:"name"`
	Key       string `json:"-"`
	Kind      string `json:"kind"`
	// RemoteID is the backend's own ID for the channel or chat (e.g. a
	// Discord channel ID), which survives renames. Empty for IRC.
	RemoteID string `json:"-"`
	// Notify is whether clients should announce activity in the buffer:
	// NotifyAll or NotifyNone.
	Notify string `json:"-"`
}

// Notify levels for a buffer. Stored as text so more can be added (such as
// "mentions") without a migration.
const (
	NotifyAll  = "all"
	NotifyNone = "none"
)

// ValidNotify reports whether level is a known notify level.
func ValidNotify(level string) bool {
	switch level {
	case NotifyAll, NotifyNone:
		return true
	}
	return false
}

type Event struct {
	ID       int64  `json:"id"`
	BufferID int64  `json:"buffer"`
	Time     int64  `json:"time"` // unix ms
	Kind     string `json:"kind"`
	Nick     string `json:"nick,omitempty"`
	Text     string `json:"text,omitempty"`
	Self     bool   `json:"self,omitempty"`
	// Highlight marks a message that mentions us or is a private message.
	Highlight bool              `json:"highlight,omitempty"`
	Data      map[string]string `json:"data,omitempty"`
}

func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := migrateAutojoin(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate autojoin: %w", err)
	}
	if err := migrateHighlight(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate highlight: %w", err)
	}
	if err := migrateNetworkSettings(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate network settings: %w", err)
	}
	if err := migrateBufferRemoteID(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate buffer remote id: %w", err)
	}
	if err := migrateBufferNotify(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate buffer notify: %w", err)
	}
	if err := migrateConfigNetworks(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate config networks: %w", err)
	}
	return &Store{db: db}, nil
}

// migrateAutojoin creates the autojoin table. When it's new, it's seeded
// from the log: channels whose latest self join/part was a join, which is
// what an earlier, in-memory-only autojoin would have rejoined.
func migrateAutojoin(db *sql.DB) error {
	var exists int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'autojoin'`).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return nil
	}
	_, err := db.Exec(`
		CREATE TABLE autojoin (
			network_id INTEGER NOT NULL REFERENCES networks(id),
			key        TEXT NOT NULL, -- casefolded channel name
			name       TEXT NOT NULL,
			PRIMARY KEY (network_id, key)
		);
		INSERT INTO autojoin (network_id, key, name)
		SELECT b.network_id, b.key, b.name FROM buffers b
		WHERE b.kind = 'channel' AND (
			SELECT e.kind FROM events e
			WHERE e.buffer_id = b.id AND e.self = 1 AND e.kind IN ('join', 'part')
			ORDER BY e.id DESC LIMIT 1
		) = 'join';`)
	return err
}

// migrateHighlight adds events.highlight. Existing private messages from
// others are marked as highlights; old nick mentions can't be recovered
// (the nick at the time isn't recorded), so they stay plain.
func migrateHighlight(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('events') WHERE name = 'highlight'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(`
		ALTER TABLE events ADD COLUMN highlight INTEGER NOT NULL DEFAULT 0;
		UPDATE events SET highlight = 1
		WHERE self = 0 AND kind IN ('privmsg', 'notice', 'action')
		  AND buffer_id IN (SELECT id FROM buffers WHERE kind = 'query');`)
	return err
}

// migrateNetworkSettings adds connection settings to networks, so networks
// added at runtime (not in the config) can be remembered. Existing rows all
// came from the config, so source defaults to 'config'.
func migrateNetworkSettings(db *sql.DB) error {
	cols := []struct{ name, def string }{
		{"addr", "TEXT NOT NULL DEFAULT ''"},
		{"tls", "INTEGER NOT NULL DEFAULT 0"},
		{"nick", "TEXT NOT NULL DEFAULT ''"},
		{"user", "TEXT NOT NULL DEFAULT ''"},
		{"realname", "TEXT NOT NULL DEFAULT ''"},
		{"password", "TEXT NOT NULL DEFAULT ''"},
		{"sasl_user", "TEXT NOT NULL DEFAULT ''"},
		{"sasl_pass", "TEXT NOT NULL DEFAULT ''"},
		{"enabled", "INTEGER NOT NULL DEFAULT 1"},
		{"removed", "INTEGER NOT NULL DEFAULT 0"},
		{"source", "TEXT NOT NULL DEFAULT 'config'"},
		{"twitch_client_id", "TEXT NOT NULL DEFAULT ''"},
		{"twitch_client_secret", "TEXT NOT NULL DEFAULT ''"},
		{"twitch_refresh_token", "TEXT NOT NULL DEFAULT ''"},
		{"token_expires", "INTEGER NOT NULL DEFAULT 0"},
		{"kind", "TEXT NOT NULL DEFAULT 'irc'"},
		{"config", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range cols {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('networks') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE networks ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateBufferRemoteID adds buffers.remote_id, a non-IRC backend's own ID
// for a channel, unique per network when set.
func migrateBufferRemoteID(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('buffers') WHERE name = 'remote_id'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(`
		ALTER TABLE buffers ADD COLUMN remote_id TEXT NOT NULL DEFAULT '';
		CREATE UNIQUE INDEX buffers_remote_id ON buffers (network_id, remote_id) WHERE remote_id != '';`)
	return err
}

// migrateBufferNotify adds buffers.notify, whether clients should announce
// activity in the buffer. Existing buffers get "all".
func migrateBufferNotify(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('buffers') WHERE name = 'notify'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(`ALTER TABLE buffers ADD COLUMN notify TEXT NOT NULL DEFAULT 'all'`)
	return err
}

// migrateConfigNetworks turns networks that came from yrcd's old config
// file (or YRC_NETWORKS) into ordinary ones that clients manage. Their
// channels lived only in the config, so they're recovered from the log:
// channels whose latest self join/part was a join are added to autojoin.
// Once converted no 'config' rows remain, so this does nothing afterwards.
func migrateConfigNetworks(db *sql.DB) error {
	_, err := db.Exec(`
		INSERT INTO autojoin (network_id, key, name)
		SELECT b.network_id, b.key, b.name FROM buffers b
		JOIN networks n ON n.id = b.network_id
		WHERE n.source = 'config' AND b.kind = 'channel' AND (
			SELECT e.kind FROM events e
			WHERE e.buffer_id = b.id AND e.self = 1 AND e.kind IN ('join', 'part')
			ORDER BY e.id DESC LIMIT 1
		) = 'join'
		ON CONFLICT DO NOTHING;
		UPDATE networks SET source = 'yrc' WHERE source = 'config';`)
	return err
}

// NetworkSettings is how to connect to a network.
type NetworkSettings struct {
	ID   int64
	Name string
	// Kind is the backend: "irc" (also when empty), or another one such
	// as "discord". The fields below Config are IRC's.
	Kind string
	// Config holds a non-IRC backend's settings and credentials.
	Config map[string]string

	Addr     string // host:port
	TLS      bool
	Nick     string
	User     string
	RealName string
	Password string // server password (PASS)
	SASLUser string
	SASLPass string
	Enabled  bool // connect on startup
	Removed  bool // forgotten with "net rm"; history is kept

	Twitch TwitchAuth // set: the server password is a Twitch token, refreshed as needed
}

// TwitchAuth is what it takes to get new Twitch user access tokens: the
// app's client ID (and secret, unless it's a public client) and a refresh
// token. The current access token is the server password ("oauth:...").
type TwitchAuth struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
	Expires      int64 // unix ms when the access token expires; 0 = unknown
}

// Enabled reports whether tokens are refreshed for this network.
func (t TwitchAuth) Enabled() bool { return t.ClientID != "" && t.RefreshToken != "" }

// IsIRC reports whether the network is an IRC network.
func (n NetworkSettings) IsIRC() bool { return n.Kind == "" || n.Kind == "irc" }

func (n NetworkSettings) kind() string {
	if n.IsIRC() {
		return "irc"
	}
	return n.Kind
}

func encodeConfig(c map[string]string) (string, error) {
	if len(c) == 0 {
		return "", nil
	}
	b, err := json.Marshal(c)
	return string(b), err
}

func decodeConfig(s string) (map[string]string, error) {
	if s == "" {
		return nil, nil
	}
	var c map[string]string
	return c, json.Unmarshal([]byte(s), &c)
}

// networks.source is no longer read: it told networks from yrcd's old
// config file apart, and migrateConfigNetworks sets every row to 'yrc'.
const networkCols = `id, name, addr, tls, nick, user, realname, password, sasl_user, sasl_pass, enabled, removed,
	twitch_client_id, twitch_client_secret, twitch_refresh_token, token_expires, kind, config`

// Networks returns every network, including removed ones.
func (s *Store) Networks() ([]NetworkSettings, error) {
	rows, err := s.db.Query(`SELECT ` + networkCols + ` FROM networks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NetworkSettings
	for rows.Next() {
		var n NetworkSettings
		var config string
		if err := rows.Scan(&n.ID, &n.Name, &n.Addr, &n.TLS, &n.Nick, &n.User, &n.RealName, &n.Password,
			&n.SASLUser, &n.SASLPass, &n.Enabled, &n.Removed,
			&n.Twitch.ClientID, &n.Twitch.ClientSecret, &n.Twitch.RefreshToken, &n.Twitch.Expires,
			&n.Kind, &config); err != nil {
			return nil, err
		}
		var err error
		if n.Config, err = decodeConfig(config); err != nil {
			return nil, fmt.Errorf("network %s: config: %w", n.Name, err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// PutNetwork saves a network's settings by name, creating it or updating
// (and un-removing) an existing one, and returns its ID.
func (s *Store) PutNetwork(n NetworkSettings) (id int64, err error) {
	config, err := encodeConfig(n.Config)
	if err != nil {
		return 0, err
	}
	err = s.db.QueryRow(`INSERT INTO networks (name, addr, tls, nick, user, realname, password, sasl_user, sasl_pass, enabled, removed, source,
			twitch_client_id, twitch_client_secret, twitch_refresh_token, token_expires, kind, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 'yrc', ?, ?, ?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET addr = excluded.addr, tls = excluded.tls, nick = excluded.nick,
			user = excluded.user, realname = excluded.realname, password = excluded.password,
			sasl_user = excluded.sasl_user, sasl_pass = excluded.sasl_pass, removed = 0, enabled = excluded.enabled,
			twitch_client_id = excluded.twitch_client_id, twitch_client_secret = excluded.twitch_client_secret,
			twitch_refresh_token = excluded.twitch_refresh_token, token_expires = excluded.token_expires,
			kind = excluded.kind, config = excluded.config
		RETURNING id`,
		n.Name, n.Addr, n.TLS, n.Nick, n.User, n.RealName, n.Password, n.SASLUser, n.SASLPass, n.Enabled,
		n.Twitch.ClientID, n.Twitch.ClientSecret, n.Twitch.RefreshToken, n.Twitch.Expires,
		n.kind(), config).Scan(&id)
	return id, err
}

func (s *Store) SetNetworkEnabled(id int64, enabled bool) error {
	_, err := s.db.Exec(`UPDATE networks SET enabled = ? WHERE id = ?`, enabled, id)
	return err
}

// RemoveNetwork forgets a network's connection settings (including
// credentials) but keeps the row, so its buffers and history survive and
// come back if a network with the same name is added again.
func (s *Store) RemoveNetwork(id int64) error {
	_, err := s.db.Exec(`UPDATE networks SET removed = 1, enabled = 0, addr = '', password = '',
		sasl_user = '', sasl_pass = '', twitch_client_id = '', twitch_client_secret = '',
		twitch_refresh_token = '', token_expires = 0, config = '' WHERE id = ?`, id)
	return err
}

// SaveTwitchToken stores a refreshed Twitch login: the new access token
// (as the server password), the refresh token (Twitch may rotate it) and
// when the access token expires.
func (s *Store) SaveTwitchToken(id int64, password, refreshToken string, expires int64) error {
	_, err := s.db.Exec(`UPDATE networks SET password = ?, twitch_refresh_token = ?, token_expires = ?
		WHERE id = ? AND removed = 0`, password, refreshToken, expires, id)
	return err
}

// DeleteNetwork deletes a network and everything recorded for it: buffers,
// events (and their search index entries), read markers and autojoin.
// Buffer settings (such as the notify level) go with the buffer rows.
// Used when a newly added network fails to connect, so nothing is left.
func (s *Store) DeleteNetwork(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const bufs = `SELECT id FROM buffers WHERE network_id = ?`
	for _, q := range []string{
		// events_fts is an external-content index: entries are removed by
		// inserting a 'delete' command with the original text.
		`INSERT INTO events_fts (events_fts, rowid, text)
			SELECT 'delete', id, text FROM events WHERE text != '' AND buffer_id IN (` + bufs + `)`,
		`DELETE FROM events WHERE buffer_id IN (` + bufs + `)`,
		`DELETE FROM read_markers WHERE buffer_id IN (` + bufs + `)`,
		`DELETE FROM buffers WHERE network_id = ?`,
		`DELETE FROM autojoin WHERE network_id = ?`,
		`DELETE FROM networks WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteBuffer deletes a buffer and everything recorded in it: events
// (and their search index entries), its read marker and its autojoin entry.
// Its settings (such as the notify level) go with the row.
func (s *Store) DeleteBuffer(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`INSERT INTO events_fts (events_fts, rowid, text)
			SELECT 'delete', id, text FROM events WHERE text != '' AND buffer_id = ?`,
		`DELETE FROM events WHERE buffer_id = ?`,
		`DELETE FROM read_markers WHERE buffer_id = ?`,
		`DELETE FROM autojoin WHERE (network_id, key) IN (SELECT network_id, key FROM buffers WHERE id = ?)`,
		`DELETE FROM buffers WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CheckSearchIndex runs SQLite's integrity check on the full-text index,
// which fails if it has entries for deleted events.
func (s *Store) CheckSearchIndex() error {
	_, err := s.db.Exec(`INSERT INTO events_fts (events_fts, rank) VALUES ('integrity-check', 1)`)
	return err
}

// MessageKinds are the event kinds that count as unread messages.
var MessageKinds = map[string]bool{"privmsg": true, "notice": true, "action": true}

// UnreadCounts counts messages from others in a buffer after the given
// event ID, and how many of those are highlights.
func (s *Store) UnreadCounts(bufferID, after int64) (unread, highlights int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(highlight), 0) FROM events
		WHERE buffer_id = ? AND id > ? AND self = 0 AND kind IN ('privmsg', 'notice', 'action')`,
		bufferID, after).Scan(&unread, &highlights)
	return unread, highlights, err
}

// UnreadMessages returns the newest limit messages from others with
// after < id <= upto (upto <= 0: no upper bound), oldest first.
func (s *Store) UnreadMessages(bufferID, after, upto int64, limit int) ([]Event, error) {
	if upto <= 0 {
		upto = 1<<63 - 1
	}
	evs, err := s.queryEvents(`SELECT `+eventCols+` FROM events e
		WHERE e.buffer_id = ? AND e.id > ? AND e.id <= ? AND e.self = 0 AND e.kind IN ('privmsg', 'notice', 'action')
		ORDER BY e.id DESC LIMIT ?`, bufferID, after, upto, limit)
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, err
}

// SetAutojoin records whether a channel should be joined on connect.
func (s *Store) SetAutojoin(networkID int64, key, name string, on bool) error {
	if on {
		_, err := s.db.Exec(`INSERT INTO autojoin (network_id, key, name) VALUES (?, ?, ?)
			ON CONFLICT DO UPDATE SET name = excluded.name`, networkID, key, name)
		return err
	}
	_, err := s.db.Exec(`DELETE FROM autojoin WHERE network_id = ? AND key = ?`, networkID, key)
	return err
}

// Autojoins reports whether a channel (by casefolded key) is joined on connect.
func (s *Store) Autojoins(networkID int64, key string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM autojoin WHERE network_id = ? AND key = ?`, networkID, key).Scan(&n)
	return n > 0, err
}

func (s *Store) Autojoin(networkID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM autojoin WHERE network_id = ? ORDER BY name`, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) EnsureNetwork(name string) (int64, error) {
	if _, err := s.db.Exec(`INSERT INTO networks (name, source) VALUES (?, 'yrc') ON CONFLICT DO NOTHING`, name); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.QueryRow(`SELECT id FROM networks WHERE name = ?`, name).Scan(&id)
	return id, err
}

// EnsureBuffer returns the buffer with the given casefolded key, creating it
// if necessary. created reports whether it was newly inserted.
func (s *Store) EnsureBuffer(networkID int64, key, name, kind string) (b Buffer, created bool, err error) {
	res, err := s.db.Exec(`INSERT INTO buffers (network_id, name, key, kind) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		networkID, name, key, kind)
	if err != nil {
		return b, false, err
	}
	n, _ := res.RowsAffected()
	err = s.db.QueryRow(`SELECT id, network_id, name, key, kind, remote_id, notify FROM buffers WHERE network_id = ? AND key = ?`, networkID, key).
		Scan(&b.ID, &b.NetworkID, &b.Name, &b.Key, &b.Kind, &b.RemoteID, &b.Notify)
	return b, n > 0, err
}

// EventIDForMessage returns the newest event in a buffer whose backend
// message ID ("msgid") is at most msgid, or 0: where yrc's read marker goes
// when the backend says the user read up to that message.
func (s *Store) EventIDForMessage(bufferID int64, msgid uint64) (int64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(id) FROM events
		WHERE buffer_id = ? AND data IS NOT NULL AND CAST(json_extract(data, '$.msgid') AS INTEGER) <= ?`,
		bufferID, int64(msgid)).Scan(&id)
	return id.Int64, err
}

// MessageIDAt returns the newest backend message ID among a buffer's events
// up to eventID, or 0: what to tell the backend when yrc marks read there.
func (s *Store) MessageIDAt(bufferID, eventID int64) (uint64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(CAST(json_extract(data, '$.msgid') AS INTEGER)) FROM events
		WHERE buffer_id = ? AND id <= ? AND data IS NOT NULL AND json_extract(data, '$.msgid') IS NOT NULL`,
		bufferID, eventID).Scan(&id)
	return uint64(id.Int64), err
}

// RenameBuffer gives a buffer a new display name and key, carrying its
// autojoin entry along, so a renamed channel is still rejoined. The row is
// updated in place, so settings such as the notify level stay with it.
func (s *Store) RenameBuffer(b Buffer, name, key string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE buffers SET name = ?, key = ? WHERE id = ?`, name, key, b.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE autojoin SET name = ?, key = ? WHERE network_id = ? AND key = ?`,
		name, key, b.NetworkID, b.Key); err != nil {
		return err
	}
	return tx.Commit()
}

// SetBufferNotify records a buffer's notify level. Callers check it with
// ValidNotify.
func (s *Store) SetBufferNotify(bufferID int64, level string) error {
	_, err := s.db.Exec(`UPDATE buffers SET notify = ? WHERE id = ?`, level, bufferID)
	return err
}

// SetBufferRemoteID records a buffer's backend ID.
func (s *Store) SetBufferRemoteID(bufferID int64, remoteID string) error {
	_, err := s.db.Exec(`UPDATE buffers SET remote_id = ? WHERE id = ?`, remoteID, bufferID)
	return err
}

// LatestMessageID returns the largest numeric "msgid" in a buffer's events'
// data (a backend's own message ID, e.g. a Discord snowflake), or 0. Used to
// catch up on what was missed while disconnected.
func (s *Store) LatestMessageID(bufferID int64) (uint64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(CAST(json_extract(data, '$.msgid') AS INTEGER)) FROM events
		WHERE buffer_id = ? AND data IS NOT NULL AND json_extract(data, '$.msgid') IS NOT NULL`, bufferID).Scan(&id)
	return uint64(id.Int64), err
}

func (s *Store) Buffers(networkID int64) ([]Buffer, error) {
	rows, err := s.db.Query(`SELECT id, network_id, name, key, kind, remote_id, notify FROM buffers WHERE network_id = ? ORDER BY id`, networkID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Buffer
	for rows.Next() {
		var b Buffer
		if err := rows.Scan(&b.ID, &b.NetworkID, &b.Name, &b.Key, &b.Kind, &b.RemoteID, &b.Notify); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) InsertEvent(e *Event) error {
	var data any
	if len(e.Data) > 0 {
		b, err := json.Marshal(e.Data)
		if err != nil {
			return err
		}
		data = string(b)
	}
	res, err := s.db.Exec(`INSERT INTO events (buffer_id, time, kind, nick, text, self, highlight, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.BufferID, e.Time, e.Kind, e.Nick, e.Text, e.Self, e.Highlight, data)
	if err != nil {
		return err
	}
	e.ID, err = res.LastInsertId()
	return err
}

func (s *Store) MaxEventID() (int64, error) {
	var id sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(id) FROM events`).Scan(&id)
	return id.Int64, err
}

const eventCols = `e.id, e.buffer_id, e.time, e.kind, e.nick, e.text, e.self, e.highlight, e.data`

// EventsBetween returns events with after < id <= upto in ascending order,
// at most limit of them.
func (s *Store) EventsBetween(after, upto int64, limit int) ([]Event, error) {
	return s.queryEvents(`SELECT `+eventCols+` FROM events e WHERE e.id > ? AND e.id <= ? ORDER BY e.id LIMIT ?`, after, upto, limit)
}

// History returns up to limit events in a buffer with id < before, in
// ascending order. before <= 0 means "from the newest".
func (s *Store) History(bufferID, before int64, limit int) ([]Event, error) {
	if before <= 0 {
		before = 1<<63 - 1
	}
	evs, err := s.queryEvents(`SELECT `+eventCols+` FROM events e WHERE e.buffer_id = ? AND e.id < ? ORDER BY e.id DESC LIMIT ?`,
		bufferID, before, limit)
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, err
}

// HistorySince is History, but only events at or after since, a unix-ms
// time. Events are still returned oldest first.
func (s *Store) HistorySince(bufferID, before, since int64, limit int) ([]Event, error) {
	if before <= 0 {
		before = 1<<63 - 1
	}
	evs, err := s.queryEvents(`SELECT `+eventCols+` FROM events e WHERE e.buffer_id = ? AND e.id < ? AND e.time >= ? ORDER BY e.id DESC LIMIT ?`,
		bufferID, before, since, limit)
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, err
}

// Search finds the newest limit messages (privmsg, notice, action) that
// contain every word of query, each as a word or the start of one ("emb"
// matches "embyyy"), case aside. It searches one buffer, or all of them
// when bufferID is 0, and only events with id < before (before <= 0: no
// bound), so callers can page back. Results are oldest first. Each word is
// quoted so user input can't be misparsed as FTS5 query syntax.
func (s *Store) Search(bufferID, before int64, query string, limit int) ([]Event, error) {
	var terms []string
	for _, w := range strings.Fields(query) {
		terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
	}
	if len(terms) == 0 {
		return nil, nil
	}
	if before <= 0 {
		before = 1<<63 - 1
	}
	evs, err := s.queryEvents(`SELECT `+eventCols+` FROM events_fts f JOIN events e ON e.id = f.rowid
		WHERE events_fts MATCH ? AND e.id < ? AND (? = 0 OR e.buffer_id = ?)
		  AND e.kind IN ('privmsg', 'notice', 'action')
		ORDER BY e.id DESC LIMIT ?`, strings.Join(terms, " "), before, bufferID, bufferID, limit)
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs, err
}

func (s *Store) queryEvents(q string, args ...any) ([]Event, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var data sql.NullString
		if err := rows.Scan(&e.ID, &e.BufferID, &e.Time, &e.Kind, &e.Nick, &e.Text, &e.Self, &e.Highlight, &data); err != nil {
			return nil, err
		}
		if data.Valid {
			if err := json.Unmarshal([]byte(data.String), &e.Data); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetReadMarker advances the read marker for a buffer. It never moves
// backwards; the returned value is the marker after the update.
func (s *Store) SetReadMarker(bufferID, eventID int64) (int64, error) {
	var cur int64
	err := s.db.QueryRow(`INSERT INTO read_markers (buffer_id, event_id) VALUES (?, ?)
		ON CONFLICT (buffer_id) DO UPDATE SET event_id = MAX(event_id, excluded.event_id)
		RETURNING event_id`, bufferID, eventID).Scan(&cur)
	return cur, err
}

func (s *Store) ReadMarkers() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT buffer_id, event_id FROM read_markers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var b, e int64
		if err := rows.Scan(&b, &e); err != nil {
			return nil, err
		}
		out[b] = e
	}
	return out, rows.Err()
}
