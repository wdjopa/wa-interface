package db

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

type Media struct {
	MimeType string `json:"mime_type,omitempty"`
	FileName string `json:"file_name,omitempty"`
	Size     uint64 `json:"size,omitempty"`
	Seconds  uint32 `json:"seconds,omitempty"`
	Voice    bool   `json:"voice,omitempty"`
	URL      string `json:"url,omitempty"` // API path to download, filled by the API layer
}

type Message struct {
	ID        string          `json:"id"` // WhatsApp message id
	NumberID  string          `json:"number_id"`
	Chat      string          `json:"chat"`
	ChatPhone *string         `json:"chat_phone"`
	From      *string         `json:"from"` // sender JID
	FromPhone *string         `json:"from_phone"`
	FromName  *string         `json:"from_name"`
	FromMe    bool            `json:"from_me"`
	IsGroup   bool            `json:"is_group"`
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Media     *Media          `json:"media,omitempty"`
	Extra     json.RawMessage `json:"extra,omitempty"`
	ReplyTo   *string         `json:"reply_to,omitempty"`
	Status    string          `json:"status"`
	Source    string          `json:"source"`
	Edited    bool            `json:"edited,omitempty"`
	Deleted   bool            `json:"deleted,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Raw       []byte          `json:"-"`
}

const messageCols = `wa_id, number_id, chat_jid, chat_phone, sender_jid, sender_phone, sender_name, from_me, is_group, type, text, media, extra, reply_to, status, source, edited, deleted, timestamp`

func scanMessage(r pgx.Row, withRaw bool) (*Message, error) {
	m := &Message{}
	var media, extra []byte
	dest := []any{&m.ID, &m.NumberID, &m.Chat, &m.ChatPhone, &m.From, &m.FromPhone, &m.FromName, &m.FromMe, &m.IsGroup, &m.Type,
		&m.Text, &media, &extra, &m.ReplyTo, &m.Status, &m.Source, &m.Edited, &m.Deleted, &m.Timestamp}
	if withRaw {
		dest = append(dest, &m.Raw)
	}
	if err := r.Scan(dest...); err != nil {
		return nil, notFound(err)
	}
	if len(media) > 0 {
		m.Media = &Media{}
		_ = json.Unmarshal(media, m.Media)
	}
	if len(extra) > 0 {
		m.Extra = extra
	}
	return m, nil
}

// SaveMessage inserts or refreshes a message. Returns true if it was new.
func (d *DB) SaveMessage(ctx context.Context, m *Message) (bool, error) {
	var media []byte
	if m.Media != nil {
		media, _ = json.Marshal(m.Media)
	}
	var extra []byte
	if len(m.Extra) > 0 {
		extra = m.Extra
	}
	var inserted bool
	err := d.Pool.QueryRow(ctx, `INSERT INTO wai_messages (wa_id, number_id, chat_jid, chat_phone, sender_jid, sender_phone, sender_name, from_me, is_group,
			type, text, media, extra, reply_to, status, source, timestamp, raw)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		ON CONFLICT (number_id, wa_id) DO UPDATE SET text=EXCLUDED.text, media=EXCLUDED.media, raw=COALESCE(EXCLUDED.raw, wai_messages.raw)
		RETURNING (xmax = 0)`,
		m.ID, m.NumberID, m.Chat, m.ChatPhone, m.From, m.FromPhone, m.FromName, m.FromMe, m.IsGroup,
		m.Type, m.Text, media, extra, m.ReplyTo, m.Status, m.Source, m.Timestamp, m.Raw).Scan(&inserted)
	return inserted, err
}

func (d *DB) GetMessage(ctx context.Context, numberID, waID string, withRaw bool) (*Message, error) {
	cols := messageCols
	if withRaw {
		cols += ", raw"
	}
	return scanMessage(d.Pool.QueryRow(ctx, `SELECT `+cols+` FROM wai_messages WHERE number_id=$1 AND wa_id=$2`, numberID, waID), withRaw)
}

type MessageFilter struct {
	NumberID string
	Chat     string
	Before   *time.Time
	After    *time.Time
	Limit    int
}

func (d *DB) ListMessages(ctx context.Context, f MessageFilter) ([]*Message, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	rows, err := d.Pool.Query(ctx, `SELECT `+messageCols+` FROM wai_messages
		WHERE number_id=$1 AND ($2='' OR chat_jid=$2) AND ($3::timestamptz IS NULL OR timestamp < $3) AND ($4::timestamptz IS NULL OR timestamp > $4)
		ORDER BY timestamp DESC, id DESC LIMIT $5`, f.NumberID, f.Chat, f.Before, f.After, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Message{}
	for rows.Next() {
		m, err := scanMessage(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

var statusRank = map[string]int{"pending": 0, "sent": 1, "delivered": 2, "read": 3, "played": 4}

// UpdateOutgoingStatus moves outgoing messages forward (sent → delivered → read → played). Returns the ids that changed.
func (d *DB) UpdateOutgoingStatus(ctx context.Context, numberID string, ids []string, status string) ([]string, error) {
	rank := statusRank[status]
	rows, err := d.Pool.Query(ctx, `UPDATE wai_messages SET status=$3 WHERE number_id=$1 AND wa_id = ANY($2) AND from_me
		AND (CASE status WHEN 'pending' THEN 0 WHEN 'sent' THEN 1 WHEN 'delivered' THEN 2 WHEN 'read' THEN 3 WHEN 'played' THEN 4 ELSE 0 END) < $4
		RETURNING wa_id`, numberID, ids, status, rank)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (d *DB) MarkMessageDeleted(ctx context.Context, numberID, waID string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_messages SET deleted=TRUE, text=NULL WHERE number_id=$1 AND wa_id=$2`, numberID, waID)
	return err
}

func (d *DB) MarkMessageEdited(ctx context.Context, numberID, waID, text string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_messages SET edited=TRUE, text=$3 WHERE number_id=$1 AND wa_id=$2`, numberID, waID, text)
	return err
}

// UnreadIncoming returns incoming messages of a chat not yet marked read by us.
func (d *DB) UnreadIncoming(ctx context.Context, numberID, chat string) ([]*Message, error) {
	rows, err := d.Pool.Query(ctx, `SELECT `+messageCols+` FROM wai_messages WHERE number_id=$1 AND chat_jid=$2 AND NOT from_me AND status='received' ORDER BY timestamp LIMIT 500`, numberID, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Message{}
	for rows.Next() {
		m, err := scanMessage(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (d *DB) MarkChatRead(ctx context.Context, numberID, chat string) error {
	if _, err := d.Pool.Exec(ctx, `UPDATE wai_messages SET status='read' WHERE number_id=$1 AND chat_jid=$2 AND NOT from_me AND status='received'`, numberID, chat); err != nil {
		return err
	}
	_, err := d.Pool.Exec(ctx, `UPDATE wai_chats SET unread_count=0 WHERE number_id=$1 AND jid=$2`, numberID, chat)
	return err
}

// ---- Chats ----

type Chat struct {
	JID           string     `json:"id"`
	Phone         *string    `json:"phone"`
	Name          *string    `json:"name"`
	IsGroup       bool       `json:"is_group"`
	LastMessageAt *time.Time `json:"last_message_at"`
	LastMessage   *string    `json:"last_message"`
	UnreadCount   int        `json:"unread_count"`
}

// TouchChat records activity on a chat after a message.
func (d *DB) TouchChat(ctx context.Context, numberID, jid string, phone, name *string, isGroup bool, at time.Time, preview string, incoming bool) error {
	inc := 0
	if incoming {
		inc = 1
	}
	_, err := d.Pool.Exec(ctx, `INSERT INTO wai_chats (number_id, jid, phone, name, is_group, last_message_at, last_message, unread_count)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (number_id, jid) DO UPDATE SET
			phone = COALESCE(EXCLUDED.phone, wai_chats.phone),
			name = COALESCE(wai_chats.name, EXCLUDED.name),
			last_message_at = GREATEST(EXCLUDED.last_message_at, wai_chats.last_message_at),
			last_message = CASE WHEN EXCLUDED.last_message_at >= COALESCE(wai_chats.last_message_at, EXCLUDED.last_message_at) THEN EXCLUDED.last_message ELSE wai_chats.last_message END,
			unread_count = CASE WHEN $8 = 0 THEN 0 ELSE wai_chats.unread_count + $8 END`,
		numberID, jid, phone, name, isGroup, at, preview, inc)
	return err
}

func (d *DB) SetChatName(ctx context.Context, numberID, jid, name string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE wai_chats SET name=$3 WHERE number_id=$1 AND jid=$2`, numberID, jid, name)
	return err
}

func (d *DB) ChatNeedsName(ctx context.Context, numberID, jid string) bool {
	var name *string
	err := d.Pool.QueryRow(ctx, `SELECT name FROM wai_chats WHERE number_id=$1 AND jid=$2`, numberID, jid).Scan(&name)
	return err == nil && (name == nil || *name == "")
}

func (d *DB) ListChats(ctx context.Context, numberID string, limit, offset int, unreadOnly bool) ([]*Chat, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.Pool.Query(ctx, `SELECT jid, phone, name, is_group, last_message_at, last_message, unread_count FROM wai_chats
		WHERE number_id=$1 AND (NOT $4 OR unread_count > 0) ORDER BY last_message_at DESC NULLS LAST LIMIT $2 OFFSET $3`, numberID, limit, offset, unreadOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Chat{}
	for rows.Next() {
		c := &Chat{}
		if err := rows.Scan(&c.JID, &c.Phone, &c.Name, &c.IsGroup, &c.LastMessageAt, &c.LastMessage, &c.UnreadCount); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
