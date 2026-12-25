package main

// The message store: chats and messages for the WhatsApp space, in one SQLite file on the box that holds the link.
// Message text and the raw message proto are sealed with AES-256-GCM so a copied database file is unreadable without
// the key; everything else (chat ids, names, timestamps, counts) is metadata and stays plain so lists stay cheap.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db         *sql.DB
	aead       cipher.AEAD
	mu         sync.Mutex // serialises writes; SQLite is happiest with one writer
	pollExpiry time.Duration
	now        func() time.Time
}

type Chat struct {
	JID          string `json:"jid"`
	Name         string `json:"name"`
	IsGroup      bool   `json:"isGroup"`
	LastTS       int64  `json:"lastTs"`
	Unread       int    `json:"unread"`
	MarkedUnread bool   `json:"markedUnread,omitempty"`
	Archived     bool   `json:"archived,omitempty"`
	Pinned       bool   `json:"pinned,omitempty"`
	MutedUntil   int64  `json:"mutedUntil,omitempty"`
	Preview      string `json:"preview,omitempty"`
	PreviewFrom  bool   `json:"previewFromMe,omitempty"`
	PreviewKind  string `json:"previewKind,omitempty"`
}

type Message struct {
	ChatJID       string   `json:"chat"`
	ID            string   `json:"id"`
	Sender        string   `json:"sender,omitempty"`
	SenderName    string   `json:"senderName,omitempty"`
	FromMe        bool     `json:"fromMe"`
	TS            int64    `json:"ts"`
	Kind          string   `json:"kind"` // text image video audio document sticker location contact other
	Text          string   `json:"text,omitempty"`
	Mime          string   `json:"mime,omitempty"`
	FileName      string   `json:"fileName,omitempty"`
	HasThumb      bool     `json:"hasThumb,omitempty"`
	HasMedia      bool     `json:"hasMedia,omitempty"`
	QuotedID      string   `json:"quotedId,omitempty"`
	MentionedJIDs []string `json:"mentionedJids,omitempty"`
	MediaBytes    int64    `json:"mediaBytes,omitempty"`
	MediaSeconds  int      `json:"mediaSeconds,omitempty"`
	Deleted       bool     `json:"deleted,omitempty"`
	Edited        bool     `json:"edited,omitempty"`
	Agent         bool     `json:"agent,omitempty"` // 0.6: sent through the agent token (the send ledger says so, not the text)
	Raw           []byte   `json:"-"`
}

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS chats (
  jid TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', is_group INTEGER NOT NULL DEFAULT 0,
  last_ts INTEGER NOT NULL DEFAULT 0, unread INTEGER NOT NULL DEFAULT 0, marked_unread INTEGER NOT NULL DEFAULT 0,
  archived INTEGER NOT NULL DEFAULT 0, pinned INTEGER NOT NULL DEFAULT 0, muted_until INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages (
  chat TEXT NOT NULL, id TEXT NOT NULL, sender TEXT NOT NULL DEFAULT '', sender_name TEXT NOT NULL DEFAULT '',
  from_me INTEGER NOT NULL DEFAULT 0, ts INTEGER NOT NULL, kind TEXT NOT NULL, text_enc BLOB, raw_enc BLOB,
  mime TEXT NOT NULL DEFAULT '', file_name TEXT NOT NULL DEFAULT '', has_thumb INTEGER NOT NULL DEFAULT 0,
  has_media INTEGER NOT NULL DEFAULT 0, quoted_id TEXT NOT NULL DEFAULT '', deleted INTEGER NOT NULL DEFAULT 0,
  edited INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (chat, id)
);
CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages(chat, ts);
CREATE TABLE IF NOT EXISTS sends (ts INTEGER NOT NULL, chat TEXT NOT NULL, id TEXT NOT NULL, ok INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS inbound_reactions (chat TEXT PRIMARY KEY, ts INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS outbox (
  qid TEXT PRIMARY KEY, chat TEXT NOT NULL, key TEXT NOT NULL, kind TEXT NOT NULL,
  body_enc BLOB, fp TEXT NOT NULL, created INTEGER NOT NULL, not_before INTEGER NOT NULL,
  state TEXT NOT NULL DEFAULT 'queued', sent_id TEXT NOT NULL DEFAULT '', tries INTEGER NOT NULL DEFAULT 0,
  why TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS outbox_key ON outbox(chat, key) WHERE state IN ('queued','sent');
CREATE INDEX IF NOT EXISTS outbox_due ON outbox(state, not_before);
CREATE TABLE IF NOT EXISTS agent_pause (chat TEXT PRIMARY KEY, since INTEGER NOT NULL, why TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS agent_reopen (chat TEXT NOT NULL, ts INTEGER NOT NULL, why TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS transcripts (
  chat TEXT NOT NULL, id TEXT NOT NULL, text_enc BLOB, seconds INTEGER NOT NULL DEFAULT 0,
  engine TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL, PRIMARY KEY (chat, id)
);
`

func ensureColumn(db *sql.DB, table, col, colDef string) error {
	var has int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('`+table+`') WHERE name=?`, col).Scan(&has); err != nil {
		return fmt.Errorf("schema: check %s.%s: %w", table, col, err)
	}
	if has == 0 {
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + colDef); err != nil {
			return fmt.Errorf("schema: %s.%s: %w", table, col, err)
		}
	}
	return nil
}

func OpenStore(path string, key []byte) (*Store, error) {
	if len(key) != 32 {
		return nil, errors.New("body key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Additive migrations, checked on every step so startup never continues with a partial schema.
	migrations := []struct{ table, col, def string }{
		{"sends", "agent", "INTEGER NOT NULL DEFAULT 0"},
		{"sends", "key", "TEXT NOT NULL DEFAULT ''"},
		{"sends", "kind", "TEXT NOT NULL DEFAULT ''"},
		{"sends", "fp", "TEXT NOT NULL DEFAULT ''"},
		{"sends", "revoked", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "mentioned_jids_json", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "media_bytes", "INTEGER NOT NULL DEFAULT 0"},
		{"messages", "media_seconds", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, m := range migrations {
		if err := ensureColumn(db, m.table, m.col, m.def); err != nil {
			return nil, err
		}
	}
	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS sends_chat_ts ON sends(chat, ts)`,
		`CREATE INDEX IF NOT EXISTS sends_chat_fp ON sends(chat, fp, ts)`,
		`CREATE INDEX IF NOT EXISTS messages_chat_ts_id ON messages(chat, ts, id)`,
	} {
		if _, err := db.Exec(idx); err != nil {
			return nil, fmt.Errorf("schema index: %w", err)
		}
	}
	s := &Store{db: db, aead: aead}
	if err := s.initPollSchema(); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) seal(b []byte) []byte {
	if b == nil {
		return nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return s.aead.Seal(nonce, nonce, b, nil)
}

func (s *Store) open(b []byte) []byte {
	if len(b) < s.aead.NonceSize() {
		return nil
	}
	n := s.aead.NonceSize()
	out, err := s.aead.Open(nil, b[:n], b[n:], nil)
	if err != nil {
		return nil
	}
	return out
}

// UpsertChat merges what is known about a chat. Empty name never overwrites a real one; a later lastTs wins.
func (s *Store) UpsertChat(c Chat) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO chats (jid,name,is_group,last_ts,unread,archived,pinned,muted_until) VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(jid) DO UPDATE SET name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE chats.name END,
 is_group=excluded.is_group, last_ts=MAX(chats.last_ts, excluded.last_ts)`,
		c.JID, c.Name, b2i(c.IsGroup), c.LastTS, c.Unread, b2i(c.Archived), b2i(c.Pinned), c.MutedUntil)
	return err
}

// SetChatState writes the state WhatsApp itself reports for a chat (history sync, app state). Unread is absolute.
func (s *Store) SetChatState(jid string, unread *int, archived, pinned *bool, mutedUntil *int64, markedUnread *bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sets, args := []string{}, []any{}
	if unread != nil {
		sets, args = append(sets, "unread=?"), append(args, *unread)
	}
	if archived != nil {
		sets, args = append(sets, "archived=?"), append(args, b2i(*archived))
	}
	if pinned != nil {
		sets, args = append(sets, "pinned=?"), append(args, b2i(*pinned))
	}
	if mutedUntil != nil {
		sets, args = append(sets, "muted_until=?"), append(args, *mutedUntil)
	}
	if markedUnread != nil {
		sets, args = append(sets, "marked_unread=?"), append(args, b2i(*markedUnread))
	}
	if len(sets) == 0 {
		return nil
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO chats (jid) VALUES (?)`, jid); err != nil {
		return err
	}
	_, err := s.db.Exec(`UPDATE chats SET `+strings.Join(sets, ",")+` WHERE jid=?`, append(args, jid)...)
	return err
}

// PutMessage stores a message. live=true means it arrived now (not from history): it moves the chat's unread count
// the way the phone does (incoming +1, anything sent from his own devices clears it).
func (s *Store) PutMessage(m Message, live bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var textEnc []byte
	if m.Text != "" {
		textEnc = s.seal([]byte(m.Text))
	}
	mentionedJSON := ""
	if len(m.MentionedJIDs) > 0 {
		if b, err := json.Marshal(m.MentionedJIDs); err == nil {
			mentionedJSON = string(b)
		}
	}
	res, err := s.db.Exec(`INSERT INTO messages (chat,id,sender,sender_name,from_me,ts,kind,text_enc,raw_enc,mime,file_name,has_thumb,has_media,quoted_id,mentioned_jids_json,media_bytes,media_seconds)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(chat,id) DO NOTHING`,
		m.ChatJID, m.ID, m.Sender, m.SenderName, b2i(m.FromMe), m.TS, m.Kind, textEnc, s.seal(m.Raw), m.Mime, m.FileName,
		b2i(m.HasThumb), b2i(m.HasMedia), m.QuotedID, mentionedJSON, m.MediaBytes, m.MediaSeconds)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO chats (jid,is_group) VALUES (?,?)`, m.ChatJID, b2i(strings.HasSuffix(m.ChatJID, "@g.us"))); err != nil {
		return true, err
	}
	if _, err := s.db.Exec(`UPDATE chats SET last_ts=MAX(last_ts,?) WHERE jid=?`, m.TS, m.ChatJID); err != nil {
		return true, err
	}
	if live {
		if m.FromMe {
			_, err = s.db.Exec(`UPDATE chats SET unread=0, marked_unread=0 WHERE jid=?`, m.ChatJID)
		} else {
			_, err = s.db.Exec(`UPDATE chats SET unread=unread+1 WHERE jid=?`, m.ChatJID)
		}
	}
	return true, err
}

func (s *Store) EditMessage(chat, id, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET text_enc=?, edited=1 WHERE chat=? AND id=?`, s.seal([]byte(text)), chat, id)
	return err
}

func (s *Store) DeleteMessage(chat, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET text_enc=NULL, raw_enc=NULL, has_thumb=0, has_media=0, deleted=1 WHERE chat=? AND id=?`, chat, id)
	return err
}

// Chats lists chats newest first with the last message as a preview. archived: include archived chats.
func (s *Store) Chats(limit, offset int, archived bool) ([]Chat, error) {
	where := "WHERE c.archived=0"
	if archived {
		where = ""
	}
	rows, err := s.db.Query(`SELECT c.jid,c.name,c.is_group,c.last_ts,c.unread,c.marked_unread,c.archived,c.pinned,c.muted_until,
 m.text_enc,m.from_me,m.kind,m.deleted
FROM chats c LEFT JOIN messages m ON m.rowid = (SELECT rowid FROM messages WHERE chat=c.jid ORDER BY ts DESC LIMIT 1)
`+where+` ORDER BY c.pinned DESC, c.last_ts DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		var c Chat
		var isGroup, mu, arch, pin int
		var textEnc []byte
		var fromMe, del sql.NullInt64
		var kind sql.NullString
		if err := rows.Scan(&c.JID, &c.Name, &isGroup, &c.LastTS, &c.Unread, &mu, &arch, &pin, &c.MutedUntil, &textEnc, &fromMe, &kind, &del); err != nil {
			return nil, err
		}
		c.IsGroup, c.MarkedUnread, c.Archived, c.Pinned = isGroup == 1, mu == 1, arch == 1, pin == 1
		c.Preview, c.PreviewFrom, c.PreviewKind = string(s.open(textEnc)), fromMe.Int64 == 1, kind.String
		if del.Int64 == 1 {
			c.PreviewKind = "deleted"
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) Chat(jid string) (Chat, bool) {
	var c Chat
	var isGroup int
	err := s.db.QueryRow(`SELECT jid,name,is_group,last_ts,unread FROM chats WHERE jid=?`, jid).Scan(&c.JID, &c.Name, &isGroup, &c.LastTS, &c.Unread)
	c.IsGroup = isGroup == 1
	return c, err == nil
}

const msgCols = `chat,id,sender,sender_name,from_me,ts,kind,text_enc,mime,file_name,has_thumb,has_media,quoted_id,mentioned_jids_json,media_bytes,media_seconds,deleted,edited`

func (s *Store) scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var fromMe, thumb, media, del, ed int
		var textEnc []byte
		var mentionedJSON string
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.Sender, &m.SenderName, &fromMe, &m.TS, &m.Kind, &textEnc, &m.Mime, &m.FileName, &thumb, &media, &m.QuotedID, &mentionedJSON, &m.MediaBytes, &m.MediaSeconds, &del, &ed); err != nil {
			return nil, err
		}
		m.FromMe, m.HasThumb, m.HasMedia, m.Deleted, m.Edited = fromMe == 1, thumb == 1, media == 1, del == 1, ed == 1
		m.Text = string(s.open(textEnc))
		if mentionedJSON != "" {
			var mj []string
			if json.Unmarshal([]byte(mentionedJSON), &mj) == nil && len(mj) > 0 {
				m.MentionedJIDs = mj
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Messages returns up to limit messages older than before (0 = newest), oldest first.
func (s *Store) Messages(chat string, before int64, limit int) ([]Message, error) {
	return s.MessagesBefore(chat, before, "", limit)
}

// MessagesBefore returns up to limit messages strictly before (before, beforeID), oldest first.
// When beforeID is empty, paging is backwards-compatible (ts < before); when set, ties on ts break on id < beforeID.
func (s *Store) MessagesBefore(chat string, before int64, beforeID string, limit int) ([]Message, error) {
	var (
		rows *sql.Rows
		err  error
	)
	switch {
	case before <= 0:
		rows, err = s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? ORDER BY ts DESC, id DESC LIMIT ?`, chat, limit)
	case beforeID == "":
		rows, err = s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? AND ts<? ORDER BY ts DESC, id DESC LIMIT ?`, chat, before, limit)
	default:
		rows, err = s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? AND (ts<? OR (ts=? AND id<?)) ORDER BY ts DESC, id DESC LIMIT ?`, chat, before, before, beforeID, limit)
	}
	if err != nil {
		return nil, err
	}
	ms, err := s.scanMessages(rows)
	for i, j := 0, len(ms)-1; i < j; i, j = i+1, j-1 {
		ms[i], ms[j] = ms[j], ms[i]
	}
	return ms, err
}

func (s *Store) Oldest(chat string) (Message, bool) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? ORDER BY ts ASC LIMIT 1`, chat)
	if err != nil {
		return Message{}, false
	}
	ms, _ := s.scanMessages(rows)
	if len(ms) == 0 {
		return Message{}, false
	}
	return ms[0], true
}

func (s *Store) Raw(chat, id string) []byte {
	var enc []byte
	if err := s.db.QueryRow(`SELECT raw_enc FROM messages WHERE chat=? AND id=?`, chat, id).Scan(&enc); err != nil {
		return nil
	}
	return s.open(enc)
}

// Search scans decrypted text newest first (bodies are sealed, so there is no SQL index over them).
func (s *Store) Search(q, chat string, limit int) ([]Message, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return []Message{}, nil
	}
	where, args := "WHERE text_enc IS NOT NULL", []any{}
	if chat != "" {
		where, args = where+" AND chat=?", append(args, chat)
	}
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages `+where+` ORDER BY ts DESC`, args...)
	if err != nil {
		return nil, err
	}
	all, err := s.scanMessages(rows)
	if err != nil {
		return nil, err
	}
	out := []Message{}
	for _, m := range all {
		if strings.Contains(strings.ToLower(m.Text), q) || strings.Contains(strings.ToLower(m.FileName), q) {
			out = append(out, m)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

type RolodexRow struct {
	JID      string `json:"jid"`
	Phone    string `json:"phone,omitempty"`
	Name     string `json:"name"`
	IsGroup  bool   `json:"isGroup"`
	LastTS   int64  `json:"lastTs"`
	LastIn   int64  `json:"lastIn"`
	LastOut  int64  `json:"lastOut"`
	Messages int    `json:"messages"`
	Sent     int    `json:"sent"`
}

// Rolodex is the people feed: counts and dates only, never bodies.
func (s *Store) Rolodex() ([]RolodexRow, error) {
	rows, err := s.db.Query(`SELECT c.jid,c.name,c.is_group,c.last_ts,
 COALESCE(MAX(CASE WHEN m.from_me=0 THEN m.ts END),0), COALESCE(MAX(CASE WHEN m.from_me=1 THEN m.ts END),0),
 COUNT(m.id), COALESCE(SUM(m.from_me),0)
FROM chats c LEFT JOIN messages m ON m.chat=c.jid GROUP BY c.jid ORDER BY c.last_ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RolodexRow{}
	for rows.Next() {
		var r RolodexRow
		var g int
		if err := rows.Scan(&r.JID, &r.Name, &g, &r.LastTS, &r.LastIn, &r.LastOut, &r.Messages, &r.Sent); err != nil {
			return nil, err
		}
		r.IsGroup = g == 1
		if strings.HasSuffix(r.JID, "@s.whatsapp.net") {
			r.Phone = "+" + strings.TrimSuffix(r.JID, "@s.whatsapp.net")
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type Counts struct {
	Chats    int `json:"chats"`
	Groups   int `json:"groups"`
	Messages int `json:"messages"`
	Unread   int `json:"unreadChats"`
}

func (s *Store) Counts() Counts {
	var c Counts
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(is_group),0), COALESCE(SUM(CASE WHEN (unread>0 OR marked_unread=1) AND archived=0 THEN 1 ELSE 0 END),0) FROM chats`).Scan(&c.Chats, &c.Groups, &c.Unread)
	s.db.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&c.Messages)
	return c
}

// Send ledger: the rate limiter's memory and the audit trail (chat id, message id, and whether the agent token sent
// it; never the text).
func (s *Store) LogSend(chat, id string, ok, agent bool, key string) {
	s.LogSendKind(chat, id, ok, agent, key, "", "")
}

// LogSendKind is LogSend with the agent send's kind and the fingerprint of its words (never the words).
func (s *Store) LogSendKind(chat, id string, ok, agent bool, key, kind, fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`INSERT INTO sends (ts,chat,id,ok,agent,key,kind,fp) VALUES (?,?,?,?,?,?,?,?)`, time.Now().Unix(), chat, id, b2i(ok),
		b2i(agent), key, kind, fp)
}

// SentWithKey is the id of a send that went through to chat with this idempotency key since t.
func (s *Store) SentWithKey(chat, key string, t time.Time) (string, bool) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM sends WHERE chat=? AND key=? AND ok=1 AND ts>=? ORDER BY ts DESC LIMIT 1`,
		chat, key, t.Unix()).Scan(&id)
	return id, err == nil && key != ""
}

// AgentSentToChat counts the agent token's sends that went through to one chat since t, and when the oldest was.
// Only sends that reached WhatsApp count: a failed try must not hold back the retry that follows it.
func (s *Store) AgentSentToChat(chat string, t time.Time) (n int, oldest int64) {
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(ts),0) FROM sends WHERE chat=? AND agent=1 AND ok=1 AND kind NOT IN ('react','edit') AND ts>=?`,
		chat, t.Unix()).Scan(&n, &oldest)
	return
}

// AgentSend finds a message the agent token sent to chat by its id: the kind it was sent as ("proactive" or "reply").
// A reaction or an edit is a ledger row too, but never the message itself.
func (s *Store) AgentSend(chat, id string) (kind string, ok bool) {
	err := s.db.QueryRow(`SELECT kind FROM sends WHERE chat=? AND id=? AND agent=1 AND ok=1 AND kind NOT IN ('react','edit') ORDER BY ts LIMIT 1`,
		chat, id).Scan(&kind)
	return kind, err == nil && id != ""
}

// OwnerSend reports whether message id in chat was sent through this API with the main/owner token (never a reaction,
// an edit, a poll, or a message typed on the phone). Used to let the owner token edit API-sent drafts without ever
// touching messages the owner typed himself.
func (s *Store) OwnerSend(chat, id string) bool {
	if id == "" {
		return false
	}
	var n int
	err := s.db.QueryRow(`SELECT 1 FROM sends WHERE chat=? AND id=? AND agent=0 AND ok=1 AND kind IN ('','text','draft') ORDER BY ts LIMIT 1`,
		chat, id).Scan(&n)
	return err == nil && n == 1
}

// Own is one of this account's own stored messages in chat (not deleted), with its words.
func (s *Store) Own(chat, id string) (Message, bool) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? AND id=? AND from_me=1 AND deleted=0`, chat, id)
	if err != nil {
		return Message{}, false
	}
	ms, _ := s.scanMessages(rows)
	if len(ms) != 1 {
		return Message{}, false
	}
	return ms[0], true
}

// SetRaw replaces a stored message's proto (after an edit of our own, so a later quote of it shows the new words).
func (s *Store) SetRaw(chat, id string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE messages SET raw_enc=? WHERE chat=? AND id=?`, s.seal(raw), chat, id)
	return err
}

// recentInbound is the newest messages in chat that came from someone else (from_me=0), newest first. The caller decides
// which of them are a real client's words (isClientMessage): a sticker, another bot or an agent's own label is not.
// In a sandbox or internalOps group (gate.go who) his own rows come too, each marked when the agent token sent it.
func (s *Store) recentInbound(chat string, limit int, allowSelf bool) []Message {
	own := ` AND from_me=0`
	if allowSelf {
		own = ``
	}
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=?`+own+` AND deleted=0 ORDER BY ts DESC LIMIT ?`, chat, limit)
	if err != nil {
		return nil
	}
	ms, _ := s.scanMessages(rows)
	if allowSelf {
		s.MarkAgent(chat, ms)
	}
	return ms
}

// LastClientMessage is the time of the newest real client message in chat (0: none): the one thing that opens the
// "unanswered" breaker. Time alone never does, and neither does a reaction, a sticker, a history backfill row, another
// bot or a message that carries an agent label (isClientMessage). Out of the last 200 inbound rows; a chat with 200
// bot posts in a row and no person is not one a person is reading.
func (s *Store) LastClientMessage(chat string, w who) int64 {
	for _, m := range s.recentInbound(chat, 200, w.allowSelf()) {
		if isClientMessage(m, w) {
			return m.TS
		}
	}
	return 0
}

// InboundMeta finds one real client message (inbound, not deleted, not an agent's label) by id.
func (s *Store) InboundMeta(chat, id string, w who) (Message, bool) {
	own := ` AND from_me=0`
	if w.allowSelf() {
		own = ``
	}
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages WHERE chat=? AND id=?`+own+` AND deleted=0`, chat, id)
	if err != nil {
		return Message{}, false
	}
	ms, _ := s.scanMessages(rows)
	if w.allowSelf() {
		s.MarkAgent(chat, ms)
	}
	if len(ms) == 1 && isClientMessage(ms[0], w) {
		return ms[0], true
	}
	return Message{}, false
}

// LastOutbound is when this account last wrote in chat (an agent send, an API send, or one typed on the phone).
func (s *Store) LastOutbound(chat string) (ts int64) {
	s.db.QueryRow(`SELECT COALESCE(MAX(ts),0) FROM messages WHERE chat=? AND from_me=1`, chat).Scan(&ts)
	return
}

// ClientMessagesSince are the real client messages in chat newer than since, oldest first (at most limit).
func (s *Store) ClientMessagesSince(chat string, since int64, w who, limit int) []Message {
	var out []Message
	for _, m := range s.recentInbound(chat, 200, w.allowSelf()) {
		if m.TS >= since && isClientMessage(m, w) {
			out = append(out, m)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// AgentIDs marks which of ids (message ids in chat) went out through the agent token: the send ledger, not the words.
func (s *Store) AgentIDs(chat string, ids []string) map[string]bool {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out
	}
	q := `SELECT id FROM sends WHERE chat=? AND agent=1 AND ok=1 AND id IN (?` + strings.Repeat(",?", len(ids)-1) + `)`
	args := []any{chat}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// MarkAgent sets Message.Agent on every message in ms (all from chat) that the agent token sent.
func (s *Store) MarkAgent(chat string, ms []Message) {
	ids := make([]string, 0, len(ms))
	for _, m := range ms {
		if m.FromMe {
			ids = append(ids, m.ID)
		}
	}
	set := s.AgentIDs(chat, ids)
	for i := range ms {
		ms[i].Agent = set[ms[i].ID]
	}
}

// KeySeen: the id (or queue id) of a send, or a queued item, in chat with this idempotency key since t.
func (s *Store) KeySeen(chat, key string, t time.Time) (string, bool) {
	if key == "" {
		return "", false
	}
	if id, ok := s.SentWithKey(chat, key, t); ok {
		return id, true
	}
	var qid string
	err := s.db.QueryRow(`SELECT qid FROM outbox WHERE chat=? AND key=? AND state IN ('queued','sent') AND created>=?`, chat, key, t.Unix()).Scan(&qid)
	return qid, err == nil
}

// SentWithFP: the id of an agent send to chat with these words (their fingerprint) since t, or a queued item with them.
func (s *Store) SentWithFP(chat, fp string, t time.Time) (string, bool) {
	var id string
	if s.db.QueryRow(`SELECT id FROM sends WHERE chat=? AND fp=? AND ok=1 AND ts>=? ORDER BY ts DESC LIMIT 1`, chat, fp, t.Unix()).Scan(&id) == nil {
		return id, true
	}
	err := s.db.QueryRow(`SELECT qid FROM outbox WHERE chat=? AND fp=? AND state='queued' AND created>=? LIMIT 1`, chat, fp, t.Unix()).Scan(&id)
	return id, err == nil
}

// AgentKindSince counts the agent's sends of one kind to chat that reached WhatsApp since t and still stand (not
// revoked), and when the oldest of them went.
func (s *Store) AgentKindSince(chat, kind string, t time.Time) (n int, oldest int64) {
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(ts),0) FROM sends WHERE chat=? AND agent=1 AND ok=1 AND revoked=0 AND kind=? AND ts>=?`,
		chat, kind, t.Unix()).Scan(&n, &oldest)
	return
}

// AgentStanding counts the agent's messages to chat since t that still stand: sent, not a reaction or an edit, not
// revoked. The unanswered rule's number (AgentSentToChat, which the burst rule reads, counts a revoked one too).
func (s *Store) AgentStanding(chat string, t time.Time) (n int) {
	s.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE chat=? AND agent=1 AND ok=1 AND revoked=0 AND kind NOT IN ('react','edit') AND ts>=?`,
		chat, t.Unix()).Scan(&n)
	return
}

// MarkRevoked notes that message id in chat was deleted for everyone: its ledger rows stop counting as standing.
func (s *Store) MarkRevoked(chat, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`UPDATE sends SET revoked=1 WHERE chat=? AND id=?`, chat, id)
}

// Reopen records the owner reopening a chat the breaker holds (breaker.go): when and why, never a message's words.
// It reports false, and records nothing, when the chat was already reopened within `every`: the check and the write
// are one statement, so two calls at the same moment cannot both pass.
func (s *Store) Reopen(chat, why string, at time.Time, every time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`INSERT INTO agent_reopen (chat,ts,why) SELECT ?,?,? WHERE NOT EXISTS
		(SELECT 1 FROM agent_reopen WHERE chat=? AND ts>?)`, chat, at.Unix(), why, chat, at.Add(-every).Unix())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// LastReopen is when chat was last reopened (0: never), and how many times since t.
func (s *Store) LastReopen(chat string, t time.Time) (last int64, since int) {
	s.db.QueryRow(`SELECT COALESCE(MAX(ts),0), COALESCE(SUM(ts>=?),0) FROM agent_reopen WHERE chat=?`, t.Unix(), chat).Scan(&last, &since)
	return
}

// Pause stops the agent in chat until Unpause (a client told us to stop; only the owner lifts it).
func (s *Store) Pause(chat, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`INSERT INTO agent_pause (chat,since,why) VALUES (?,?,?) ON CONFLICT(chat) DO NOTHING`, chat, time.Now().Unix(), why)
}

func (s *Store) Unpause(chat string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`DELETE FROM agent_pause WHERE chat=?`, chat)
}

func (s *Store) Paused(chat string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM agent_pause WHERE chat=?`, chat).Scan(&n)
	return n > 0
}

// NoteReaction remembers that someone else reacted in chat at ts (a reaction is not stored as a message). Only the latest
// time is kept: the breaker needs when the chat last reacted, never what or who.
func (s *Store) NoteReaction(chat string, ts int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db.Exec(`INSERT INTO inbound_reactions (chat,ts) VALUES (?,?) ON CONFLICT(chat) DO UPDATE SET ts=MAX(ts,excluded.ts)`, chat, ts)
}

// Quote is what a reply or a reaction needs of the message it points at: its chat, id, who wrote it and its proto.
type Quote struct {
	Chat   string
	ID     string
	Sender string
	FromMe bool
	Raw    []byte
}

// QuoteOf finds a stored, undeleted message in chat to reply to or react to.
func (s *Store) QuoteOf(chat, id string) (Quote, bool) {
	q := Quote{Chat: chat, ID: id}
	var fromMe, deleted int
	var enc []byte
	if err := s.db.QueryRow(`SELECT sender, from_me, deleted, raw_enc FROM messages WHERE chat=? AND id=?`, chat, id).
		Scan(&q.Sender, &fromMe, &deleted, &enc); err != nil || deleted == 1 {
		return q, false
	}
	q.FromMe, q.Raw = fromMe == 1, s.open(enc)
	return q, true
}

// AgentSendsSince counts the agent token's sends (tries included, as SendsSince does) since t.
func (s *Store) AgentSendsSince(t time.Time) (n int) {
	s.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE agent=1 AND ts>=?`, t.Unix()).Scan(&n)
	return
}

func (s *Store) SendsSince(t time.Time) (n int, last int64) {
	s.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(ts),0) FROM sends WHERE ts>=?`, t.Unix()).Scan(&n, &last)
	return
}

// Transcripts of voice notes (transcribe.go): the words sealed like a message's text, with the note's length, the
// engine and when it was made. An additive table, so an older binary ignores it.
func (s *Store) Transcript(chat, id string) (Transcript, bool) {
	var enc []byte
	t := Transcript{ID: id}
	err := s.db.QueryRow(`SELECT text_enc, seconds, engine, at FROM transcripts WHERE chat=? AND id=?`, chat, id).
		Scan(&enc, &t.Seconds, &t.Engine, &t.At)
	if err != nil {
		return t, false
	}
	b := s.open(enc)
	if b == nil && len(enc) > 0 {
		return t, false
	}
	t.Text = string(b)
	return t, true
}

func (s *Store) PutTranscript(chat string, t Transcript) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT OR REPLACE INTO transcripts (chat,id,text_enc,seconds,engine,at) VALUES (?,?,?,?,?,?)`,
		chat, t.ID, s.seal([]byte(t.Text)), t.Seconds, t.Engine, t.At)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
