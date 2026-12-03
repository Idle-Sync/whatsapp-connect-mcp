package mcpserv

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/feedback"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/gate"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/version"
)

// DoctorEnv holds the values the doctor tool needs beyond what the other
// read tools already share (the store and the data directory): the local
// values only a diagnostic check has any use for.
type DoctorEnv struct {
	// DataDir is the machine's data directory, which doctor inspects for
	// permissions and machine-wide settings. It is deliberately not the
	// account directory media is written under — see New's mediaDir.
	DataDir      string
	Home         string
	BinaryPath   string
	NeedsPairing func() bool
	LoggedIn     func() bool
	// LastEventAt and OpenedAt feed doctor's event-flow (ingestion
	// liveness) check; nil skips it.
	LastEventAt func() time.Time
	OpenedAt    func() time.Time
	// IngestErrors reports how many inbound WhatsApp events failed to
	// write to the message store since the server started; nil skips the
	// ingest check. LastDisconnect is the category of the most recent
	// involuntary disconnect ("" if none); checkSession uses it to name a
	// mid-run logout. Both are *bridge.Bridge methods of those names.
	IngestErrors   func() uint64
	LastDisconnect func() string
	// FeedbackToken overrides how doctor's feedback check finds a GitHub
	// login; nil asks the GitHub CLI. Only tests set it.
	FeedbackToken func(ctx context.Context, configured string) (string, error)
}

// Store is the read query API this package needs. It mirrors *store.Store's
// method set exactly, so *store.Store satisfies it without adapters.
// QuickCheck is here (rather than a separate doctor-only interface at this
// package's boundary) because it is the same store value every other tool
// already receives — the doctor tool's database check just needs one more
// method exposed from it.
type Store interface {
	Chats(query string, includeArchived bool, limit int) ([]store.ChatRow, error)
	Chat(jid string) (store.ChatRow, bool, error)
	Messages(chatJID string, beforeTS, afterTS int64, limit int) ([]store.MessageRow, error)
	SearchMessages(query, chatJID string, limit int) ([]store.MessageRow, error)
	MessageContext(chatJID, id string, before, after int) ([]store.MessageRow, error)
	SearchContacts(query string, limit int) ([]store.ContactRow, error)
	KnownNames() ([]store.KnownName, error)
	LastInteraction(jid string) (store.MessageRow, bool, error)
	OldestMessage(chatJID string) (store.MessageRow, bool, error)
	CountMessagesOlderThan(chatJID string, ts int64) (int, error)
	LatestRowID() (int64, error)
	// Generation identifies the database file behind the store; it changes
	// only when the file is replaced (a logout wipe, then a re-pairing).
	Generation() (string, error)
	// Readable is the store's lock, as the reads see it: ErrLocked while
	// no confirmed WhatsApp connection backs the store.
	Readable() error
	MessagesAfterRowID(chatJID string, afterRowID int64, includeOwn bool, limit int) ([]store.MessageRow, int64, error)
	TailRowID(chatJID string, includeOwn bool, n int) (int64, error)
	Calls(peerJID string, beforeTS, afterTS int64, limit int) ([]store.CallRow, error)
	MessageMediaRef(chatJID, id string) ([]byte, string, string, error)
	MediaMessageIDs(chatJID string, beforeTS, afterTS int64, kind string, limit int) ([]string, error)
	QuickCheck() error
}

// Live is the on-demand WhatsApp network access this package needs.
// Satisfied by *bridge.Bridge.
type Live interface {
	// WaitForCatchUp blocks until the offline queue WhatsApp redelivers
	// after a (re)connect has drained (bounded by a grace deadline), so a
	// store read that follows reflects messages that arrived while the
	// server was down. A no-op in the steady state.
	WaitForCatchUp(ctx context.Context)
	GroupParticipants(ctx context.Context, groupJID string) ([]string, error)
	GroupInfo(ctx context.Context, groupJID string) (subject, description, ownerJID string, admins []string, err error)
	Blocklist(ctx context.Context) ([]string, error)
	// LogoutCount is how many logouts there have been; DownloadMedia
	// takes the value read before the caller's lock check, and writes
	// nothing if a logout has happened since.
	LogoutCount() uint64
	DownloadMedia(ctx context.Context, since uint64, ref []byte, destDir, filename string) (string, error)
	// MediaKind names the attachment ref holds ("image", "document", …),
	// or "" for none; the saved file's extension follows it.
	MediaKind(ref []byte) string
	RequestOlderMessages(ctx context.Context, chatJID, msgID string, fromMe bool, ts int64, count int) error
}

// serverName and serverTitle identify this server to MCP clients.
const serverName = "whatsapp-connect-mcp"

// New builds an MCP server with the full tool surface registered: the
// read-only tools against st and live (media downloaded into dataDir), the
// doctor tool against st and doc, and the gated send tools against st and
// g, the sole path any of them has to an outbound WhatsApp send.
//
// mediaDir is where downloaded media is written: the paired account's own
// directory, so one account's attachments never land among another's. It
// is answered at each download, since the account a running server is
// bound to changes when a pairing names it.
//
// scope confines every read to the chats the local human has allowed; nil,
// or a scope with an empty list, reads everything. It wraps st here rather
// than at each call site so a tool added later cannot forget it. Nothing
// in this package can widen its own scope: the allowlist lives in
// config.json, which no MCP tool writes.
//
// fb files agent feedback on GitHub (agent_ex_feedback); nil leaves that
// tool out, which is how the feedback_disabled setting takes effect.
func New(st Store, scope Scope, live Live, g *gate.Gate, sched *Scheduler, mediaDir func() string, doc DoctorEnv, fb *feedback.Filer) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    serverName,
		Version: version.Version,
	}, nil)

	st = newScopedStore(st, scope)
	live = lockedLive{Live: live, st: st}
	registerReadTools(server, st, live, mediaDir, doc)
	registerSendTools(server, st, g)
	if sched != nil {
		registerScheduleTools(server, st, sched)
	}
	if fb != nil {
		registerFeedbackTool(server, st, fb, doc)
	}

	return server
}
