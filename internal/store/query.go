package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// DefaultLimit and MaxLimit are the documented bounds every list query
// enforces on its limit parameter (ARCHITECTURE.md §6). They are exported
// so other packages that need to pre-clamp a limit before it reaches Store
// (mcpserv's tool boundary, so the default/max is verifiable against a
// fake Store) use this single source of truth instead of a second copy of
// the numbers.
const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// ClampLimit is the one place every list query normalizes its caller-
// supplied limit: 0 (or negative) becomes DefaultLimit, anything above
// MaxLimit is capped at MaxLimit.
func ClampLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultLimit
	case limit > MaxLimit:
		return MaxLimit
	default:
		return limit
	}
}

// ClampContext bounds a MessageContext before/after count to [0, MaxLimit].
// Unlike ClampLimit, 0 is a meaningful request (e.g. after=0 means "nothing
// following the target"), so it is left alone rather than promoted to a
// default.
func ClampContext(n int) int {
	switch {
	case n < 0:
		return 0
	case n > MaxLimit:
		return MaxLimit
	default:
		return n
	}
}

// ChatRow is one row returned by Chats and Chat.
type ChatRow struct {
	JID, Name     string
	IsGroup       bool
	Archived      bool
	LastMessageAt int64
}

// MessageRow is one row returned by the message-listing queries.
// SenderName resolves through contacts (first non-empty of full_name,
// push_name, business_name) and falls back to SenderJID when no contact
// record is known.
type MessageRow struct {
	ChatJID, ID, SenderJID, SenderName string
	FromMe                             bool
	TS                                 int64
	Kind, Text, QuotedID               string
	HasMedia                           bool
}

// ContactRow is one row returned by SearchContacts. Name is the first
// non-empty of full_name, push_name, business_name, falling back to JID
// when a contact has none of the three set.
type ContactRow struct {
	JID, Phone, Name string
}

// CallRow is one row returned by Calls. PeerName resolves the same way as
// MessageRow.SenderName.
type CallRow struct {
	ID, PeerJID, PeerName, Direction, Status string
	TS                                       int64
	IsVideo                                  bool
}

// scanner is satisfied by both *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// querier is satisfied by *sql.DB; it is the seam queryMessages runs
// against.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// Display-name resolution order for a JID that may be a LID: a contact on
// the JID itself (a push name ingested live), then the contact on the
// phone JID the lid_map pairs it with, then the bare phone JID (still far
// more useful than an opaque LID), and only then the fallback. The NULLs a
// missed LEFT JOIN produces fall through each CASE arm naturally (a NULL
// compared against the empty string is not true).
//
// contactNameCase renders that chain as a CASE expression over a contact
// alias, the phone-contact alias its lid_map row points at, the lid_map
// alias, and a fallback SQL expression — the ONE place the resolution
// order lives, shared by the message queries and the chat queries.
func contactNameCase(contact, phoneContact, lidMap, fallback string) string {
	return `CASE
         WHEN ` + contact + `.full_name <> '' THEN ` + contact + `.full_name
         WHEN ` + contact + `.push_name <> '' THEN ` + contact + `.push_name
         WHEN ` + contact + `.business_name <> '' THEN ` + contact + `.business_name
         WHEN ` + phoneContact + `.full_name <> '' THEN ` + phoneContact + `.full_name
         WHEN ` + phoneContact + `.push_name <> '' THEN ` + phoneContact + `.push_name
         WHEN ` + phoneContact + `.business_name <> '' THEN ` + phoneContact + `.business_name
         WHEN ` + lidMap + `.pn IS NOT NULL THEN ` + lidMap + `.pn
         ELSE ` + fallback + `
       END`
}

var messageColumns = `m.chat_jid, m.id, m.sender_jid, m.from_me, m.ts, m.kind, m.text, m.quoted_id, m.media_ref IS NOT NULL,
       ` + contactNameCase("c", "cp", "lm", "m.sender_jid")

// chatSelect resolves a chat's display name the same way: the stored chat
// name wins (groups, and DMs whose peer name arrived on a message), and an
// empty one falls back through the contact chain keyed on the chat's own
// JID — so a DM or lid-addressed chat reads back with a person's name
// whenever anything on record can supply one.
var chatSelect = `
SELECT ch.jid,
       CASE WHEN ch.name <> '' THEN ch.name ELSE ` + contactNameCase("c", "cp", "lm", "''") + ` END,
       ch.is_group, ch.archived, ch.last_message_at
FROM chats ch
LEFT JOIN contacts c ON c.jid = ch.jid
LEFT JOIN lid_map lm ON lm.lid = ch.jid
LEFT JOIN contacts cp ON cp.jid = lm.pn`

const messageFrom = `
FROM messages m
LEFT JOIN contacts c ON c.jid = m.sender_jid
LEFT JOIN lid_map lm ON lm.lid = m.sender_jid
LEFT JOIN contacts cp ON cp.jid = lm.pn`

var messageSelect = `
SELECT ` + messageColumns + messageFrom

func scanMessageRow(row scanner) (MessageRow, error) {
	var m MessageRow
	err := row.Scan(&m.ChatJID, &m.ID, &m.SenderJID, &m.FromMe, &m.TS, &m.Kind, &m.Text, &m.QuotedID, &m.HasMedia, &m.SenderName)
	return m, err
}

func scanChatRow(row scanner) (ChatRow, error) {
	var c ChatRow
	err := row.Scan(&c.JID, &c.Name, &c.IsGroup, &c.Archived, &c.LastMessageAt)
	return c, err
}

// queryMessages runs query against q and scans every row as a MessageRow.
func queryMessages(q querier, query string, args ...any) ([]MessageRow, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MessageRow
	for rows.Next() {
		m, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Chats lists chats newest-first (by last_message_at), optionally filtered
// by a case-insensitive substring match on name and by archived state.
func (s *Store) Chats(query string, includeArchived bool, limit int) ([]ChatRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(chatSelect)
	b.WriteString(` WHERE 1 = 1`)
	var args []any
	if query != "" {
		b.WriteString(` AND ch.name LIKE '%' || ? || '%'`)
		args = append(args, query)
	}
	if !includeArchived {
		b.WriteString(` AND ch.archived = 0`)
	}
	b.WriteString(` ORDER BY ch.last_message_at DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ChatRow
	for rows.Next() {
		c, err := scanChatRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list chats: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	return out, nil
}

// Chat looks up a single chat by jid. ok is false when no such chat exists.
func (s *Store) Chat(jid string) (ChatRow, bool, error) {
	db, err := s.readConn()
	if err != nil {
		return ChatRow{}, false, err
	}
	row := db.QueryRow(chatSelect+` WHERE ch.jid = ?`, jid)
	c, err := scanChatRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ChatRow{}, false, nil
	}
	if err != nil {
		return ChatRow{}, false, fmt.Errorf("get chat: %w", err)
	}
	return c, true, nil
}

// Messages lists messages in chatJID newest-first. beforeTS and afterTS,
// when positive, bound the window to ts < beforeTS and ts > afterTS
// respectively; either left at 0 leaves that side unbounded.
func (s *Store) Messages(chatJID string, beforeTS, afterTS int64, limit int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(messageSelect)
	b.WriteString(` WHERE m.chat_jid = ?`)
	args := []any{chatJID}
	if beforeTS > 0 {
		b.WriteString(` AND m.ts < ?`)
		args = append(args, beforeTS)
	}
	if afterTS > 0 {
		b.WriteString(` AND m.ts > ?`)
		args = append(args, afterTS)
	}
	b.WriteString(` ORDER BY m.ts DESC, m.id DESC LIMIT ?`)
	args = append(args, limit)

	out, err := queryMessages(db, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	resolveMentionRows(db, out)
	return out, nil
}

// RecentMessages returns the newest `limit` messages in chatJID, ordered
// oldest-first for direct display. Ordering is by (ts, id) — wall-clock
// time, not rowid insertion order: a chat can hold a history-sync backfill
// whose rows were inserted (high rowid) long after the moments they record
// (old ts), and the LID fold merges chats whose rows interleave in time,
// so rowid order is not time order. The read tools' poll cursor keeps its
// rowid ordering (an agent wants newly *ingested* messages); a human
// reading a chat wants them in the order they were sent.
func (s *Store) RecentMessages(chatJID string, limit int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)
	out, err := queryMessages(db,
		messageSelect+` WHERE m.chat_jid = ? ORDER BY m.ts DESC, m.id DESC LIMIT ?`,
		chatJID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("recent messages: %w", err)
	}
	reverseMessages(out)
	resolveMentionRows(db, out)
	return out, nil
}

// MessagesSince returns messages in chatJID strictly newer than the
// (ts, id) cursor, oldest-first, capped at limit. It backs the chat
// pane's in-place refresh: the caller passes the (ts, id) of the newest
// message it is showing and appends whatever comes back. A zero cursor
// (ts 0, id "") returns the oldest `limit`. Comparing on (ts, id) — the
// same total order RecentMessages and MessageContext use — means a message
// sent in the same second as the cursor is neither skipped nor repeated.
// A live message (ts at/after now) is always newer than a screen full of
// existing history, so it surfaces; a late history-sync backfill of old
// messages does not jump into the live view, which is what a reader wants.
func (s *Store) MessagesSince(chatJID string, ts int64, id string, limit int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)
	out, err := queryMessages(db,
		messageSelect+` WHERE m.chat_jid = ? AND (m.ts > ? OR (m.ts = ? AND m.id > ?)) ORDER BY m.ts ASC, m.id ASC LIMIT ?`,
		chatJID, ts, ts, id, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("messages since: %w", err)
	}
	resolveMentionRows(db, out)
	return out, nil
}

// MessagesBefore returns messages in chatJID strictly older than the
// (ts, id) cursor, oldest-first, capped at limit — the chat pane's
// scroll-up (load-older) direction, the mirror of MessagesSince. Oldest-
// first so the caller can prepend the block above what it already shows
// without reversing it. A message sharing the cursor's second is excluded
// by the (ts, id) total order, so paging up neither skips nor repeats.
func (s *Store) MessagesBefore(chatJID string, ts int64, id string, limit int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)
	out, err := queryMessages(db,
		messageSelect+` WHERE m.chat_jid = ? AND (m.ts < ? OR (m.ts = ? AND m.id < ?)) ORDER BY m.ts DESC, m.id DESC LIMIT ?`,
		chatJID, ts, ts, id, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("messages before: %w", err)
	}
	reverseMessages(out)
	resolveMentionRows(db, out)
	return out, nil
}

// ftsPhrase turns arbitrary user search text into a syntactically valid
// FTS5 MATCH argument. Each whitespace-separated token is individually
// escaped (embedded double quotes doubled) and wrapped in its own quoted
// phrase; the per-token phrases are then joined with spaces. Space-
// separated phrases are an implicit AND in FTS5 query syntax, so a
// multi-word query matches messages containing every token anywhere in
// the text — e.g. "project deadline" matches "the deadline for the
// project", not just a consecutive "project deadline" run. The safety
// property is unaffected by quoting per token instead of the whole
// string: every token becomes its own quoted-and-escaped phrase, so none
// of FTS5's operator syntax (AND, OR, NOT, -, :, *, parentheses, an
// unterminated quote) is ever parsed as an operator — each token can only
// ever match as literal text, so malformed operator input can never reach
// the FTS5 parser as a syntax error.
func ftsPhrase(query string) string {
	tokens := strings.Fields(query)
	phrases := make([]string, len(tokens))
	for i, t := range tokens {
		phrases[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	return strings.Join(phrases, " ")
}

// SearchMessages full-text searches message bodies via FTS5, optionally
// scoped to one chat. See ftsPhrase for how query is interpreted.
func (s *Store) SearchMessages(query, chatJID string, limit int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("search messages: query required")
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(messageSelect)
	// sqlite-specific: joins the FTS5 shadow table back to messages via
	// rowid, the only way a content-linked FTS5 table correlates to its
	// source row. Postgres equivalent: join on the primary key
	// (chat_jid, id) against a tsvector column, no rowid involved.
	b.WriteString(` JOIN messages_fts f ON f.rowid = m.rowid WHERE f.messages_fts MATCH ?`)
	args := []any{ftsPhrase(query)}
	if chatJID != "" {
		b.WriteString(` AND m.chat_jid = ?`)
		args = append(args, chatJID)
	}
	b.WriteString(` ORDER BY m.ts DESC, m.id DESC LIMIT ?`)
	args = append(args, limit)

	out, err := queryMessages(db, b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	resolveMentionRows(db, out)
	return out, nil
}

// messageByID fetches the single message identified by (chatJID, id).
func messageByID(db *sql.DB, chatJID, id string) (MessageRow, bool, error) {
	row := db.QueryRow(messageSelect+` WHERE m.chat_jid = ? AND m.id = ?`, chatJID, id)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageRow{}, false, nil
	}
	if err != nil {
		return MessageRow{}, false, err
	}
	return m, true, nil
}

// MessageContext returns up to `before` messages preceding id, id's own
// message, and up to `after` messages following it, all within chatJID,
// ordered oldest to newest. before and after are clamped to [0, 100]; see
// ClampContext for why 0 is not promoted to a default here.
func (s *Store) MessageContext(chatJID, id string, before, after int) ([]MessageRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	before = ClampContext(before)
	after = ClampContext(after)

	target, ok, err := messageByID(db, chatJID, id)
	if err != nil {
		return nil, fmt.Errorf("message context: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("message context: message not found")
	}

	var b strings.Builder
	b.WriteString(messageSelect)
	b.WriteString(` WHERE m.chat_jid = ? AND (m.ts < ? OR (m.ts = ? AND m.id < ?)) ORDER BY m.ts DESC, m.id DESC LIMIT ?`)
	beforeRows, err := queryMessages(db, b.String(), chatJID, target.TS, target.TS, target.ID, before)
	if err != nil {
		return nil, fmt.Errorf("message context: %w", err)
	}
	reverseMessages(beforeRows)

	b.Reset()
	b.WriteString(messageSelect)
	b.WriteString(` WHERE m.chat_jid = ? AND (m.ts > ? OR (m.ts = ? AND m.id > ?)) ORDER BY m.ts ASC, m.id ASC LIMIT ?`)
	afterRows, err := queryMessages(db, b.String(), chatJID, target.TS, target.TS, target.ID, after)
	if err != nil {
		return nil, fmt.Errorf("message context: %w", err)
	}

	out := make([]MessageRow, 0, len(beforeRows)+1+len(afterRows))
	out = append(out, beforeRows...)
	out = append(out, target)
	out = append(out, afterRows...)
	resolveMentionRows(db, out)
	return out, nil
}

func reverseMessages(rows []MessageRow) {
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
}

// SearchContacts matches query against contact name and phone (LIKE,
// case-insensitive for ASCII). An empty query matches every contact.
// Results are ordered by resolved display name — contacts carry no
// timestamp to order newest-first by.
func (s *Store) SearchContacts(query string, limit int) ([]ContactRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(`
SELECT jid, phone,
       CASE
         WHEN full_name <> '' THEN full_name
         WHEN push_name <> '' THEN push_name
         WHEN business_name <> '' THEN business_name
         ELSE jid
       END AS name
FROM contacts`)
	var args []any
	if query != "" {
		b.WriteString(` WHERE full_name LIKE '%' || ? || '%' OR push_name LIKE '%' || ? || '%' OR business_name LIKE '%' || ? || '%' OR phone LIKE '%' || ? || '%'`)
		args = append(args, query, query, query, query)
	}
	b.WriteString(` ORDER BY name LIMIT ?`)
	args = append(args, limit)

	rows, err := db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ContactRow
	for rows.Next() {
		var c ContactRow
		if err := rows.Scan(&c.JID, &c.Phone, &c.Name); err != nil {
			return nil, fmt.Errorf("search contacts: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search contacts: %w", err)
	}
	return out, nil
}

// LastInteraction returns the most recent message associated with jid,
// whether as the chat itself (a 1:1 conversation) or as a sender within a
// chat (e.g. a participant's last message in a group). ok is false when
// jid has no messages at all.
func (s *Store) LastInteraction(jid string) (MessageRow, bool, error) {
	db, err := s.readConn()
	if err != nil {
		return MessageRow{}, false, err
	}
	row := db.QueryRow(
		messageSelect+` WHERE m.chat_jid = ? OR m.sender_jid = ? ORDER BY m.ts DESC, m.id DESC LIMIT 1`,
		jid, jid,
	)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageRow{}, false, nil
	}
	if err != nil {
		return MessageRow{}, false, fmt.Errorf("last interaction: %w", err)
	}
	m.Text = resolveMentions(db, m.Text, map[string]string{})
	return m, true, nil
}

// OldestMessage returns the earliest stored message in chatJID. ok is false
// when the chat has no stored messages.
//
// This is the anchor an on-demand history request is built from: the phone
// answers with messages from immediately before it, so paging further back
// is a matter of calling this again once the previous batch has landed.
// Ordering mirrors the newest-first queries above (ts, then id as the
// tiebreak) so that a chat whose oldest messages share a timestamp resolves
// to the same row every time rather than an arbitrary one.
func (s *Store) OldestMessage(chatJID string) (MessageRow, bool, error) {
	db, err := s.readConn()
	if err != nil {
		return MessageRow{}, false, err
	}
	row := db.QueryRow(
		messageSelect+` WHERE m.chat_jid = ? ORDER BY m.ts ASC, m.id ASC LIMIT 1`,
		chatJID,
	)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageRow{}, false, nil
	}
	if err != nil {
		return MessageRow{}, false, fmt.Errorf("oldest message: %w", err)
	}
	return m, true, nil
}

// TailRowID returns the rowid cursor positioned so that exactly the newest
// n matching messages lie after it — poll_new_messages' tail mode. Fewer
// than n stored rows yields 0, i.e. everything. The chat and own-send
// filters must match the MessagesAfterRowID call the cursor will feed.
func (s *Store) TailRowID(chatJID string, includeOwn bool, n int) (int64, error) {
	db, err := s.readConn()
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, nil
	}

	var b strings.Builder
	b.WriteString(`SELECT rowid FROM messages WHERE 1 = 1`)
	var args []any
	if chatJID != "" {
		b.WriteString(` AND chat_jid = ?`)
		args = append(args, chatJID)
	}
	if !includeOwn {
		b.WriteString(` AND from_me = 0`)
	}
	b.WriteString(` ORDER BY rowid DESC LIMIT 1 OFFSET ?`)
	args = append(args, n-1)

	var nth int64
	err = db.QueryRow(b.String(), args...).Scan(&nth)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("tail cursor: %w", err)
	}
	return nth - 1, nil
}

// CountMessagesOlderThan reports how many stored messages in chatJID
// predate ts. It backs fetch_older_messages' status report: comparing the
// count against a previous request's anchor says whether the phone
// actually answered.
func (s *Store) CountMessagesOlderThan(chatJID string, ts int64) (int, error) {
	db, err := s.readConn()
	if err != nil {
		return 0, err
	}
	var n int
	err = db.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE chat_jid = ? AND ts < ?`, chatJID, ts,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count older messages: %w", err)
	}
	return n, nil
}

// Calls lists calls newest-first, optionally filtered to one peer JID.
// beforeTS and afterTS bound the window with the same semantics as
// Messages: strict comparisons, either left at 0 unbounded.
func (s *Store) Calls(peerJID string, beforeTS, afterTS int64, limit int) ([]CallRow, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(`
SELECT ca.id, ca.peer_jid,
       CASE
         WHEN c.full_name <> '' THEN c.full_name
         WHEN c.push_name <> '' THEN c.push_name
         WHEN c.business_name <> '' THEN c.business_name
         ELSE ca.peer_jid
       END,
       ca.direction, ca.status, ca.ts, ca.is_video
FROM calls ca
LEFT JOIN contacts c ON c.jid = ca.peer_jid WHERE 1 = 1`)
	var args []any
	if peerJID != "" {
		b.WriteString(` AND ca.peer_jid = ?`)
		args = append(args, peerJID)
	}
	if beforeTS > 0 {
		b.WriteString(` AND ca.ts < ?`)
		args = append(args, beforeTS)
	}
	if afterTS > 0 {
		b.WriteString(` AND ca.ts > ?`)
		args = append(args, afterTS)
	}
	b.WriteString(` ORDER BY ca.ts DESC, ca.id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list calls: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []CallRow
	for rows.Next() {
		var c CallRow
		if err := rows.Scan(&c.ID, &c.PeerJID, &c.PeerName, &c.Direction, &c.Status, &c.TS, &c.IsVideo); err != nil {
			return nil, fmt.Errorf("list calls: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list calls: %w", err)
	}
	return out, nil
}

// LatestRowID reports the newest message row's rowid, 0 for an empty
// store: the bootstrap watermark a poll_new_messages call with no cursor
// starts from ("from now").
func (s *Store) LatestRowID() (int64, error) {
	db, err := s.readConn()
	if err != nil {
		return 0, err
	}
	var id int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(rowid), 0) FROM messages`).Scan(&id); err != nil {
		return 0, fmt.Errorf("latest row id: %w", err)
	}
	return id, nil
}

// MessagesAfterRowID lists messages inserted after afterRowID, oldest
// first, optionally scoped to one chat and (with includeOwn false)
// excluding this account's own sends — an autonomous agent must not be
// woken by its own messages. nextRowID is the cursor covering everything
// returned (afterRowID unchanged when nothing matched): rowids are
// insertion-ordered with no ties, so replaying a cursor can neither skip
// nor duplicate a message.
func (s *Store) MessagesAfterRowID(chatJID string, afterRowID int64, includeOwn bool, limit int) (rows []MessageRow, nextRowID int64, err error) {
	db, err := s.readConn()
	if err != nil {
		return nil, 0, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(`SELECT m.rowid, ` + messageColumns + messageFrom)
	b.WriteString(` WHERE m.rowid > ?`)
	args := []any{afterRowID}
	if chatJID != "" {
		b.WriteString(` AND m.chat_jid = ?`)
		args = append(args, chatJID)
	}
	if !includeOwn {
		b.WriteString(` AND m.from_me = 0`)
	}
	b.WriteString(` ORDER BY m.rowid ASC LIMIT ?`)
	args = append(args, limit)

	dbRows, err := db.Query(b.String(), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("poll messages: %w", err)
	}
	defer func() { _ = dbRows.Close() }()

	nextRowID = afterRowID
	for dbRows.Next() {
		var rid int64
		var m MessageRow
		if err := dbRows.Scan(&rid, &m.ChatJID, &m.ID, &m.SenderJID, &m.FromMe, &m.TS, &m.Kind, &m.Text, &m.QuotedID, &m.HasMedia, &m.SenderName); err != nil {
			return nil, 0, fmt.Errorf("poll messages: %w", err)
		}
		nextRowID = rid
		rows = append(rows, m)
	}
	if err := dbRows.Err(); err != nil {
		return nil, 0, fmt.Errorf("poll messages: %w", err)
	}
	resolveMentionRows(db, rows)
	return rows, nextRowID, nil
}

// MediaMessageIDs lists the ids of messages in chatJID that carry media,
// newest first, optionally filtered to one kind (image, video, voice,
// audio, document, sticker) and bounded by beforeTS/afterTS with the same
// semantics as Messages. It backs the batch form of download_media: the
// returned ids are fed one by one through MessageMediaRef.
func (s *Store) MediaMessageIDs(chatJID string, beforeTS, afterTS int64, kind string, limit int) ([]string, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	limit = ClampLimit(limit)

	var b strings.Builder
	b.WriteString(`SELECT id FROM messages WHERE chat_jid = ? AND media_ref IS NOT NULL`)
	args := []any{chatJID}
	if kind != "" {
		b.WriteString(` AND kind = ?`)
		args = append(args, kind)
	}
	if beforeTS > 0 {
		b.WriteString(` AND ts < ?`)
		args = append(args, beforeTS)
	}
	if afterTS > 0 {
		b.WriteString(` AND ts > ?`)
		args = append(args, afterTS)
	}
	b.WriteString(` ORDER BY ts DESC, id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := db.Query(b.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list media messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list media messages: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list media messages: %w", err)
	}
	return out, nil
}

// Counts holds the row count of each table, for the `status` CLI command.
type Counts struct {
	Chats, Messages, Contacts, Calls int
}

// Counts returns the row count of every table in one query. It exists so
// `status` can report how much data is stored without a generic
// table-name-parameterized count method (which would either need
// reflection or string-built SQL); a single query naming all four tables
// explicitly has neither problem.
func (s *Store) Counts() (Counts, error) {
	db, err := s.readConn()
	if err != nil {
		return Counts{}, err
	}
	var c Counts
	row := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM chats),
		(SELECT COUNT(*) FROM messages),
		(SELECT COUNT(*) FROM contacts),
		(SELECT COUNT(*) FROM calls)`)
	if err := row.Scan(&c.Chats, &c.Messages, &c.Contacts, &c.Calls); err != nil {
		return Counts{}, fmt.Errorf("count rows: %w", err)
	}
	return c, nil
}

// MessageMediaRef returns the stored media download reference for a
// message. err is non-nil (and ref/filename/kind zero) when the message
// does not exist or carries no media.
func (s *Store) MessageMediaRef(chatJID, id string) (ref []byte, filename, kind string, err error) {
	db, err := s.readConn()
	if err != nil {
		return nil, "", "", err
	}
	row := db.QueryRow(`SELECT media_ref, media_filename, kind FROM messages WHERE chat_jid = ? AND id = ?`, chatJID, id)
	if scanErr := row.Scan(&ref, &filename, &kind); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, "", "", fmt.Errorf("message media: message not found")
		}
		return nil, "", "", fmt.Errorf("message media: %w", scanErr)
	}
	if ref == nil {
		return nil, "", "", fmt.Errorf("message media: message has no media")
	}
	return ref, filename, kind, nil
}

// KnownName is one chat or contact name and the JID it belongs to.
// Contact is true for a contact's name, false for a chat's.
type KnownName struct {
	JID, Name string
	Contact   bool
}

// KnownNames returns, uncapped, every non-empty stored chat name, and
// every non-empty full, push and business name of every contact. A
// contact's names are listed twice over where they name a chat: under the
// contact's own JID, and under the JID of the chat they name, a DM keyed
// on the same JID or a lid-addressed chat that lid_map pairs with it. So a
// caller that keeps only some JIDs (the readable-chat scope) still has
// the names behind every chat it keeps, as Chat's display name would show
// them. It is for redacting names from text: one query however long the
// text is, rather than a LIKE scan per word.
func (s *Store) KnownNames() ([]KnownName, error) {
	db, err := s.readConn()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`
WITH people(owner, full_name, push_name, business_name) AS (
  SELECT jid, full_name, push_name, business_name FROM contacts
  UNION ALL
  SELECT ch.jid, c.full_name, c.push_name, c.business_name
    FROM chats ch JOIN lid_map lm ON lm.lid = ch.jid JOIN contacts c ON c.jid = lm.pn
)
SELECT jid, name, 0 FROM chats WHERE name <> ''
UNION ALL
SELECT owner, full_name, 1 FROM people WHERE full_name <> ''
UNION ALL
SELECT owner, push_name, 1 FROM people WHERE push_name <> ''
UNION ALL
SELECT owner, business_name, 1 FROM people WHERE business_name <> ''`)
	if err != nil {
		return nil, fmt.Errorf("known names: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []KnownName
	for rows.Next() {
		var n KnownName
		if err := rows.Scan(&n.JID, &n.Name, &n.Contact); err != nil {
			return nil, fmt.Errorf("known names: %w", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("known names: %w", err)
	}
	return out, nil
}
