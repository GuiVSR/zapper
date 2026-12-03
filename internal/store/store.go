// Package store provides a SQLite-backed store for WhatsApp conversations and
// messages. It is independent of the whatsmeow connection layer so it can be
// reused for both live message capture and history-sync backfills.
package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/mattn/go-sqlite3" // register the "sqlite3" database/sql driver
)

// Message is a simplified, JSON-friendly view of a stored WhatsApp message.
type Message struct {
	ID        string `json:"id"`
	Chat      string `json:"chat"`
	Sender    string `json:"sender"`
	FromMe    bool   `json:"from_me"`
	IsGroup   bool   `json:"is_group"`
	Timestamp int64  `json:"timestamp"` // Unix seconds
	Type      string `json:"type"`
	Text      string `json:"text"`
}

// Conversation is a chat with its last-known activity time.
type Conversation struct {
	Chat         string `json:"chat"`
	Name         string `json:"name"`
	LastActivity int64  `json:"last_activity"` // Unix seconds
}

// Store wraps a SQLite database for conversations and messages.
type Store struct {
	db *sql.DB
}

// Open opens (and initializes if necessary) the conversation store at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open conversations db: %w", err)
	}
	// SQLite serializes writes anyway; a single connection avoids SQLITE_BUSY
	// and simplifies the CGO driver's locking story for a small tool like this.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
	} {
		if _, err := db.Exec(pragma); err != nil {
			return fmt.Errorf("apply pragma %q: %w", pragma, err)
		}
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS conversations (
			chat_jid TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			last_activity INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS messages (
			chat_jid TEXT NOT NULL,
			id TEXT NOT NULL,
			sender TEXT NOT NULL DEFAULT '',
			from_me INTEGER NOT NULL DEFAULT 0,
			is_group INTEGER NOT NULL DEFAULT 0,
			timestamp INTEGER NOT NULL,
			type TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (chat_jid, id)
		)`,
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_timestamp ON messages(timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_chat_timestamp ON messages(chat_jid, timestamp)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveMessage upserts a message and bumps the conversation's last-activity
// time to the message timestamp if it is newer.
func (s *Store) SaveMessage(m Message) error {
	if _, err := s.db.Exec(`
		INSERT INTO messages (chat_jid, id, sender, from_me, is_group, timestamp, type, text)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_jid, id) DO UPDATE SET
			sender = excluded.sender,
			from_me = excluded.from_me,
			is_group = excluded.is_group,
			timestamp = excluded.timestamp,
			type = excluded.type,
			text = excluded.text`,
		m.Chat, m.ID, m.Sender, boolToInt(m.FromMe), boolToInt(m.IsGroup), m.Timestamp, m.Type, m.Text,
	); err != nil {
		return err
	}
	return s.upsertConversation(m.Chat, "", m.Timestamp)
}

// SaveConversation upserts conversation metadata (name and last activity).
func (s *Store) SaveConversation(c Conversation) error {
	return s.upsertConversation(c.Chat, c.Name, c.LastActivity)
}

func (s *Store) upsertConversation(chat, name string, lastActivity int64) error {
	_, err := s.db.Exec(`
		INSERT INTO conversations (chat_jid, name, last_activity) VALUES (?, ?, ?)
		ON CONFLICT(chat_jid) DO UPDATE SET
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE conversations.name END,
			last_activity = MAX(conversations.last_activity, excluded.last_activity)`,
		chat, name, lastActivity,
	)
	return err
}

// Wipe deletes all conversations and messages, leaving the schema and meta
// table intact. It is used when the linked account changes so data from the
// previous account doesn't mix with the new one.
func (s *Store) Wipe() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM conversations`); err != nil {
		return err
	}
	return tx.Commit()
}

// GetMeta returns the value for a key, or "" if the key is not present.
func (s *Store) GetMeta(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetMeta upserts a key/value pair in the meta table.
func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// MessagesBetween returns messages with timestamps in [from, to], optionally
// filtered to a single chat JID. If limit is > 0, at most limit rows are
// returned (oldest first).
func (s *Store) MessagesBetween(chat string, from, to time.Time, limit int) ([]Message, error) {
	q := `SELECT chat_jid, id, sender, from_me, is_group, timestamp, type, text
		FROM messages WHERE timestamp >= ? AND timestamp <= ?`
	args := []any{from.Unix(), to.Unix()}
	if chat != "" {
		q += ` AND chat_jid = ?`
		args = append(args, chat)
	}
	q += ` ORDER BY timestamp ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// LastMessages returns the most recent `limit` messages for a chat, newest
// first. If limit is <= 0, an empty slice is returned.
func (s *Store) LastMessages(chat string, limit int) ([]Message, error) {
	if limit <= 0 {
		return []Message{}, nil
	}
	rows, err := s.db.Query(`
		SELECT chat_jid, id, sender, from_me, is_group, timestamp, type, text
		FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?`, chat, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ConversationsActiveBetween returns chats whose last-activity time falls
// within [from, to], ordered by last activity ascending.
func (s *Store) ConversationsActiveBetween(from, to time.Time) ([]Conversation, error) {
	rows, err := s.db.Query(`
		SELECT chat_jid, name, last_activity FROM conversations
		WHERE last_activity >= ? AND last_activity <= ?
		ORDER BY last_activity ASC`,
		from.Unix(), to.Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.Chat, &c.Name, &c.LastActivity); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListConversations returns all known conversations, most recently active
// first.
func (s *Store) ListConversations() ([]Conversation, error) {
	rows, err := s.db.Query(`
		SELECT chat_jid, name, last_activity FROM conversations
		ORDER BY last_activity DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Conversation
	for rows.Next() {
		var c Conversation
		if err := rows.Scan(&c.Chat, &c.Name, &c.LastActivity); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// OldestMessage returns the earliest stored message for a chat, or nil if the
// chat has no stored messages. It is used as the cursor for on-demand history
// sync, which fetches messages older than the cursor.
func (s *Store) OldestMessage(chat string) (*Message, error) {
	row := s.db.QueryRow(`
		SELECT chat_jid, id, sender, from_me, is_group, timestamp, type, text
		FROM messages WHERE chat_jid = ? ORDER BY timestamp ASC LIMIT 1`, chat)
	m, err := scanMessage(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanMessage(sc scanner) (Message, error) {
	var m Message
	var fromMe, isGroup int64
	if err := sc.Scan(&m.Chat, &m.ID, &m.Sender, &fromMe, &isGroup, &m.Timestamp, &m.Type, &m.Text); err != nil {
		return m, err
	}
	m.FromMe = fromMe != 0
	m.IsGroup = isGroup != 0
	return m, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
