package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
)

// keepAliveMissesToLock is how many consecutive unanswered keepalives make
// the link unconfirmed. whatsmeow pings every 20-30 seconds.
const keepAliveMissesToLock = 2

// Bounds for confirmLink: each request's timeout, and the waits between
// requests, which start at confirmRetryFirst and double up to
// confirmRetryCap. Variables so tests need not wait.
var (
	confirmLinkTimeout = 30 * time.Second
	confirmRetryFirst  = 5 * time.Second
	confirmRetryCap    = time.Minute
)

// errNoSocket is probeLink's answer while the client has no socket.
var errNoSocket = errors.New("no socket")

// probeLink sends an authenticated request on cl: the block list fetch,
// the cheapest public request that needs a logged-in socket. Its answer
// is discarded; that there is one is the point.
func probeLink(ctx context.Context, cl *whatsmeow.Client) error {
	if !cl.IsConnected() {
		return errNoSocket
	}
	_, err := cl.GetBlocklist(ctx)
	return err
}

// lockLink locks reads for a reason the connection gave (category, one of
// the fixed strings Status documents) and returns the lock's sequence
// number for confirmLink. keepAlive marks a lock the keepalives raised,
// the one a KeepAliveRestored may lift.
func (b *Bridge) lockLink(category string, keepAlive bool) uint64 {
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	seq := b.lockSeq.Add(1)
	b.noteDisconnect(category)
	b.keepAliveLocked.Store(keepAlive) // before the state, so no gap wears the flag wrongly
	b.setState(stConnecting)
	return seq
}

// liftLock moves the state from connecting to connected if still holds,
// as one step against lockLink: both run under lockMu, and the state
// changes only by compare-and-swap, so a lock raised (or a logout's
// unpaired state set) by anything else in the meantime is never undone.
func (b *Bridge) liftLock(still func() bool) {
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	if !still() {
		return
	}
	if b.state.CompareAndSwap(int32(stConnecting), int32(stConnected)) {
		b.stateSince.Store(time.Now().Unix())
		b.keepAliveLocked.Store(false)
	}
}

// confirmLink lifts lock seq once WhatsApp answers a request on cl, the
// client current when the lock was raised: an answer is WhatsApp
// confirming the socket, the same evidence a Connected or a
// KeepAliveRestored is. It asks again, with growing waits, until it gets
// an answer, or until the lock has been superseded (a later lock, another
// client, a state other than connecting, which a Connected or a logout
// sets), or the bridge closes.
//
// This is what lets a lock be raised whenever there is doubt. whatsmeow
// dispatches Disconnected and KeepAliveTimeout from goroutines, so either
// can land after the socket it was about has been replaced by a healthy
// one whose Connected has already come and gone; nothing would ever lift
// such a lock, and no timestamp tells the two sockets apart reliably.
// Asking the current socket does.
func (b *Bridge) confirmLink(cl *whatsmeow.Client, seq uint64) {
	probe := b.probe
	if probe == nil {
		probe = probeLink
	}
	wait := confirmRetryFirst
	if b.confirmFirst > 0 {
		wait = b.confirmFirst
	}
	for {
		if b.wa() != cl || b.lockSeq.Load() != seq || connState(b.state.Load()) != stConnecting {
			return
		}
		ctx, cancel := context.WithTimeout(b.openCtx, confirmLinkTimeout)
		err := probe(ctx, cl)
		cancel()
		if err == nil {
			b.liftLock(func() bool { return b.wa() == cl && b.lockSeq.Load() == seq })
			return
		}
		select {
		case <-b.openCtx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, confirmRetryCap)
	}
}

// handleEvent is the whatsmeow event handler registered by Open: a thin
// dispatcher that decodes each event it recognizes and hands the result to
// the ingest store. Event types it doesn't recognize are ignored. Ingest
// errors are dropped rather than surfaced: there is no caller to report
// them to here, and a redelivery of the same WhatsApp event (which
// whatsmeow does on reconnect for history) repairs a transient write
// failure via the idempotent upserts. It performs no network I/O itself:
// every case below only decodes evt and writes to the store, except that
// a lock (a Disconnected, missed keepalives) starts confirmLink's requests
// on a goroutine of its own.
func (b *Bridge) handleEvent(raw any) {
	// Every event, recognized below or not, proves the pipeline is alive.
	b.lastEventAt.Store(time.Now().Unix())

	switch evt := raw.(type) {
	case *events.Message:
		b.ingestMessage(evt)
	case *events.Receipt:
		b.ingestReceipt(evt)
	case *events.CallOffer:
		b.ingestCall(decodeCallOffer(evt))
	case *events.CallAccept:
		b.ingestCall(decodeCallAccept(evt))
	case *events.CallTerminate:
		b.ingestCall(decodeCallTerminate(evt))
	case *events.HistorySync:
		b.ingestHistorySync(evt)
	case *events.Contact:
		b.ingestContact(evt)
	case *events.PushName:
		b.ingestPushName(evt)
	case *events.GroupInfo:
		b.ingestGroupInfoName(evt)
	case *events.Connected:
		// A fresh (re)connect opens a catch-up window: WhatsApp is about
		// to redeliver whatever queued while the device was offline.
		b.connectedAtMs.Store(time.Now().UnixMilli())
		b.connectedSeq.Store(b.catchUpSeq.Add(1))
		if !b.everConnected.CompareAndSwap(false, true) {
			b.reconnects.Add(1)
		}
		b.rememberPaired()
		b.setState(stConnected)
	case *events.OfflineSyncCompleted:
		b.offlineSyncSeq.Store(b.catchUpSeq.Add(1))
	case *events.LoggedOut:
		// whatsmeow deletes the device store when this arrives: the session
		// is unpaired from this moment. Say so loudly — a silently vanished
		// pairing is undebuggable from the outside (issue #12).
		_, _ = fmt.Fprintf(b.diag,
			"whatsapp: logged out by the server (reason %v, on_connect=%v) — the device store has been cleared and this install is no longer paired; run `whatsapp-connect-mcp setup` to pair again\n",
			evt.Reason, evt.OnConnect)
		// whatsmeow has already deleted the device; loggedOut wipes the
		// account and rebuilds on a fresh unpaired one so this same Bridge
		// (the pointer mcpserv and gate hold) can pair and reconnect without
		// a process restart. Its error is already on the diagnostic stream.
		// Not waited for: reads are locked when it returns, and the wipe
		// must not hold whatsmeow's event dispatch.
		_ = b.loggedOut()
	case *events.StreamReplaced:
		_, _ = fmt.Fprintln(b.diag,
			"whatsapp: stream replaced — another process connected with this same session, and this connection is now dead; if this repeats, find and stop the other process")
		b.noteDisconnect("stream_replaced")
		b.setState(stOffline)
	case *events.Disconnected:
		// After a logout the bridge is unpaired, and a Disconnected from the
		// socket Logout closed must not turn that back into "connecting":
		// nothing would ever set the state again.
		if connState(b.state.Load()) == stUnpaired {
			break
		}
		// Reads lock on every Disconnected, and only a confirmed link
		// opens them again. whatsmeow keeps IsLoggedIn true across a drop,
		// so it cannot tell an authenticated new socket from one still
		// logging in, and this event can land after the new socket's
		// Connected: confirmLink asks the current socket instead.
		seq := b.lockLink("disconnected", false)
		_, _ = fmt.Fprintln(b.diag, "whatsapp: connection lost — reconnecting automatically")
		go b.confirmLink(b.wa(), seq)
	case *events.KeepAliveTimeout:
		// One unanswered ping is a blip: whatsmeow keeps the socket and
		// keeps delivering on it. Two in a row (some 50 seconds of silence)
		// is a link nothing has confirmed, so reads lock. This is the only
		// signal for a socket that died quietly — a laptop back from sleep,
		// a NAT that dropped the flow: whatsmeow forces its own reconnect
		// after three minutes of misses and dispatches no Disconnected for
		// it, so waiting for that would leave the store open the whole way.
		// A timeout can also come from a socket since replaced (whatsmeow
		// dispatches these from a goroutine, and its forced reconnect can
		// land first), and LastSuccess cannot reliably tell: a socket that
		// dies right after logging in reports one older than its own
		// Connected. So two misses always lock, and confirmLink lifts the
		// lock if the current socket answers.
		if evt.ErrorCount >= keepAliveMissesToLock && connState(b.state.Load()) == stConnected {
			seq := b.lockLink("keepalive_timeout", true)
			_, _ = fmt.Fprintf(b.diag, "whatsapp: server has not answered %d keepalives — reads locked until it does or the connection is remade\n", evt.ErrorCount)
			go b.confirmLink(b.wa(), seq)
		}
	case *events.KeepAliveRestored:
		// A ping answered again on the same authenticated socket — no
		// Connected will follow, so this is the way back. Only the lock the
		// keepalives raised is lifted: one raised since by any other route
		// (a real disconnect, a new Connect, a logout) cleared the flag.
		// Under lockMu, and as a compare-and-swap on the state, so a
		// Disconnected (dispatched concurrently with this) cannot raise
		// its lock between the check and the change and have it undone.
		b.liftLock(func() bool { return b.keepAliveLocked.Load() })
	case *events.PairSuccess:
		// The account is known from this instant — whatsmeow has stored the
		// identity and will now reconnect, and the link-time history sync
		// follows on that connection. Remembering it here, not at the
		// Connected event (which whatsmeow dispatches from a goroutine
		// after further round-trips, by which time sync nodes are already
		// being handled), is what has the paired hook — the store attach —
		// and the end of the post-logout ingest pause in place for the
		// first of those writes.
		b.rememberPaired()
	case *events.ConnectFailure:
		b.noteDisconnect("connect_failure")
		b.setState(stOffline)
		_, _ = fmt.Fprintf(b.diag, "whatsapp: connection refused (reason %v) — not retried automatically; restart serve once the cause is resolved\n", evt.Reason)
	case *events.TemporaryBan:
		b.noteDisconnect("temporary_ban")
		b.setState(stOffline)
		_, _ = fmt.Fprintf(b.diag, "whatsapp: account temporarily banned (code %v, expires in %v) — see the README's ban-risk section\n", evt.Code, evt.Expire)
	case *events.ClientOutdated:
		b.noteDisconnect("client_outdated")
		b.setState(stOffline)
		_, _ = fmt.Fprintln(b.diag, "whatsapp: WhatsApp rejected this client version — update the binary (see the README's Updating section)")
	}
}

// ingestMessage decodes evt and writes it to the store. The chat row is
// always upserted, even when chatName comes back empty (an unknown group
// name, or a from-me DM where the peer's name isn't in this event):
// UpsertChat's name column only ever overwrites with a non-empty value, so
// this can't blank a name learned elsewhere, and the row (plus its
// last_message_at bump) has to exist regardless for the chat to show up in
// listings. Group names are never looked up live here — doing a GetGroupInfo
// IQ per message would serialize behind whatsmeow's single event-handling
// goroutine and stall all ingestion; they arrive instead via
// ingestGroupInfoName and ingestHistorySync below.
func (b *Bridge) ingestMessage(evt *events.Message) {
	m, chatName, isGroup := decodeMessage(evt)
	src := evt.Info.MessageSource

	// A message that carries both of someone's addresses (privacy LID and
	// phone JID, in either order — the sender's, or for a direct chat the
	// recipient's) teaches the store the pairing, which is what lets a
	// LID-only row read back with a real name. The sender mapping is
	// recorded under the exact sender string too when it differs (a
	// device-qualified JID), since sender_jid joins against it verbatim.
	lidExact, lidCanon, pn := lidPairing(src)
	if pn != "" {
		b.rememberLID(src.Sender, src.SenderAlt)
		b.rememberLID(src.SenderAlt, src.Sender)
		b.noteIngest(b.store.UpsertLIDMapping(lidExact, pn))
		if lidCanon != lidExact {
			b.noteIngest(b.store.UpsertLIDMapping(lidCanon, pn))
		}
	}
	if lid, phone, ok := chatPairing(src); ok {
		b.rememberLID(lid, phone)
		b.noteIngest(b.store.UpsertLIDMapping(lid.String(), phone.String()))
	}

	// Then key the row on phone numbers wherever one is known, so a person
	// is one chat and one sender however WhatsApp addressed this message.
	m.ChatJID = b.phoneJID(src.Chat).String()
	m.SenderJID = b.phoneJID(src.Sender).String()

	b.noteIngest(b.store.UpsertChat(m.ChatJID, chatName, isGroup, m.TS))
	b.noteIngest(b.store.UpsertMessage(m))

	if !m.FromMe && evt.Info.PushName != "" {
		b.noteIngest(b.store.UpsertContact(m.SenderJID, phoneFromJID(m.SenderJID), evt.Info.PushName, "", ""))
		// Name the phone-number identity as well: that is the one the
		// app-state contact sync and search_contacts know, and the LID row
		// alone would leave it nameless.
		if pn != "" && pn != m.SenderJID {
			b.noteIngest(b.store.UpsertContact(pn, phoneFromJID(pn), evt.Info.PushName, "", ""))
		}
	}
}

// lidPairing extracts the LID↔phone-number pairing a message source
// carries, if any: either the sender is a LID with the phone JID as the
// alternative address, or the reverse. lidExact preserves the LID exactly
// as the sender string would be stored (device suffix included), lidCanon
// is its device-stripped form, and pn is the device-stripped phone JID.
// All three are empty when the source carries no such pairing.
func lidPairing(src types.MessageSource) (lidExact, lidCanon, pn string) {
	switch {
	case src.Sender.Server == types.HiddenUserServer && src.SenderAlt.Server == types.DefaultUserServer:
		return src.Sender.String(), src.Sender.ToNonAD().String(), src.SenderAlt.ToNonAD().String()
	case src.SenderAlt.Server == types.HiddenUserServer && src.Sender.Server == types.DefaultUserServer:
		lid := src.SenderAlt.ToNonAD().String()
		return lid, lid, src.Sender.ToNonAD().String()
	default:
		return "", "", ""
	}
}

func (b *Bridge) ingestReceipt(evt *events.Receipt) {
	chatJID, ids, readAt, ok := decodeReceipt(evt)
	if !ok {
		return
	}
	b.noteIngest(b.store.MarkRead(b.phoneJIDString(chatJID), ids, readAt))
}

func (b *Bridge) ingestCall(id, peerJID string, ts int64, direction, status string, isVideo bool) {
	b.noteIngest(b.store.InsertCall(id, b.phoneJIDString(peerJID), ts, direction, status, isVideo))
}

// ingestHistorySync writes the conversations and messages carried in a
// history-sync payload (delivered after pairing, and periodically after).
// Per-message decoding reuses ingestMessage/decodeMessage via
// Client.ParseWebMessage, which turns a waWeb.WebMessageInfo into the same
// *events.Message shape a live message arrives as; ParseWebMessage does
// only local parsing (JID parsing and a local device-store read for our
// own JID), never network I/O.
//
// Entries without a message payload are stubs — the status lines WhatsApp
// keeps in a chat (a security-code change, a missed call marker) — and are
// skipped: parsed, they would come out as empty "other" rows, and a LID
// conversation made only of them would surface as a nameless phantom chat.
// Once the sync is ingested, any LID identity whose pairing it delivered
// is folded into its phone number.
func (b *Bridge) ingestHistorySync(evt *events.HistorySync) {
	for _, conv := range evt.Data.GetConversations() {
		jid, name, isGroup, ok := decodeHistorySyncConversation(conv)
		if !ok {
			continue
		}
		chatJID, err := types.ParseJID(jid)
		if err != nil {
			continue
		}
		chatJID = b.phoneJID(chatJID)
		b.noteIngest(b.store.UpsertChat(chatJID.String(), name, isGroup, int64(conv.GetConversationTimestamp()))) // #nosec G115 -- WhatsApp timestamps fit int64 for the foreseeable future

		for _, hsMsg := range conv.GetMessages() {
			webMsg := hsMsg.GetMessage()
			if webMsg.GetMessage() == nil {
				continue
			}
			msgEvt, err := b.wa().ParseWebMessage(chatJID, webMsg)
			if err != nil {
				continue
			}
			b.ingestMessage(msgEvt)
		}
	}
	if _, err := b.FoldLIDs(); err != nil {
		b.noteIngest(err)
	}
}

func (b *Bridge) ingestContact(evt *events.Contact) {
	jid, fullName, ok := decodeContact(evt)
	if !ok {
		return
	}
	jid = b.phoneJIDString(jid)
	b.noteIngest(b.store.UpsertContact(jid, phoneFromJID(jid), "", fullName, ""))
}

func (b *Bridge) ingestPushName(evt *events.PushName) {
	jid, pushName := decodePushName(evt)
	if pushName == "" {
		return
	}
	jid = b.phoneJIDString(jid)
	b.noteIngest(b.store.UpsertContact(jid, phoneFromJID(jid), pushName, "", ""))
}

func (b *Bridge) ingestGroupInfoName(evt *events.GroupInfo) {
	jid, name, ok := decodeGroupInfoName(evt)
	if !ok {
		return
	}
	b.noteIngest(b.store.UpsertChat(jid, name, true, evt.Timestamp.Unix()))
}

// decodeMessage is pure: it turns a whatsmeow message event into the
// store.Message row to upsert, plus the chat's display name (empty if
// unknown from this event alone) and whether the chat is a group. An empty
// chatName is a normal result, not a failure: see ingestMessage for how the
// store treats it.
//
// chatName is only ever derived for a direct chat from the sender's push
// name (never from our own, since IsFromMe messages don't tell us the
// peer's name); group names aren't carried on individual messages at all —
// see ingestGroupInfoName and ingestHistorySync for where those come from.
func decodeMessage(evt *events.Message) (m store.Message, chatName string, isGroup bool) {
	info := evt.Info
	m.ChatJID = info.Chat.String()
	m.SenderJID = info.Sender.String()
	m.ID = info.ID
	m.FromMe = info.IsFromMe
	m.TS = info.Timestamp.Unix()

	isGroup = info.IsGroup
	if !isGroup && !info.IsFromMe {
		chatName = info.PushName
	}

	msg := unwrapMessage(evt.Message)
	switch {
	case msg.GetConversation() != "":
		m.Kind = "text"
		m.Text = msg.GetConversation()
	case msg.GetExtendedTextMessage() != nil:
		et := msg.GetExtendedTextMessage()
		m.Kind = "text"
		m.Text = et.GetText()
		m.QuotedID = et.GetContextInfo().GetStanzaID()
	case msg.GetImageMessage() != nil:
		im := msg.GetImageMessage()
		m.Kind = "image"
		m.Text = im.GetCaption()
		m.QuotedID = im.GetContextInfo().GetStanzaID()
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetVideoMessage() != nil:
		vm := msg.GetVideoMessage()
		m.Kind = "video"
		m.Text = vm.GetCaption()
		m.QuotedID = vm.GetContextInfo().GetStanzaID()
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetAudioMessage() != nil:
		am := msg.GetAudioMessage()
		if am.GetPTT() {
			m.Kind = "voice"
		} else {
			m.Kind = "audio"
		}
		if am.GetSeconds() > 0 {
			m.Text = fmt.Sprintf("duration=%ds", am.GetSeconds())
		}
		m.QuotedID = am.GetContextInfo().GetStanzaID()
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetDocumentMessage() != nil:
		dm := msg.GetDocumentMessage()
		m.Kind = "document"
		m.Text = dm.GetCaption()
		m.QuotedID = dm.GetContextInfo().GetStanzaID()
		m.MediaFilename = dm.GetFileName()
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetStickerMessage() != nil:
		sm := msg.GetStickerMessage()
		m.Kind = "sticker"
		m.QuotedID = sm.GetContextInfo().GetStanzaID()
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetReactionMessage() != nil:
		rm := msg.GetReactionMessage()
		m.Kind = "reaction"
		m.Text = rm.GetText()
		m.QuotedID = rm.GetKey().GetID()
	case msg.GetContactMessage() != nil:
		m.Kind = "contact"
		m.Text = msg.GetContactMessage().GetDisplayName()
	case msg.GetContactsArrayMessage() != nil:
		m.Kind = "contact"
		m.Text = msg.GetContactsArrayMessage().GetDisplayName()
	case msg.GetLocationMessage() != nil:
		lo := msg.GetLocationMessage()
		m.Kind = "location"
		m.Text = strings.TrimSpace(lo.GetName() + " " + lo.GetAddress())
	case msg.GetLiveLocationMessage() != nil:
		m.Kind = "location"
		m.Text = msg.GetLiveLocationMessage().GetCaption()
	case pollCreation(msg) != nil:
		m.Kind = "poll"
		m.Text = pollCreation(msg).GetName()
	case msg.GetPollUpdateMessage() != nil:
		// A vote on a poll; the choice itself is end-to-end encrypted
		// separately and is not decrypted here.
		m.Kind = "poll_update"
	case msg.GetGroupInviteMessage() != nil:
		m.Kind = "group_invite"
		m.Text = msg.GetGroupInviteMessage().GetGroupName()
	case msg.GetPtvMessage() != nil:
		m.Kind = "video_note"
		if s := msg.GetPtvMessage().GetSeconds(); s > 0 {
			m.Text = fmt.Sprintf("duration=%ds", s)
		}
		m.MediaRef = marshalMediaRef(msg)
	case msg.GetEventMessage() != nil:
		m.Kind = "event"
		m.Text = msg.GetEventMessage().GetName()
	case msg.GetProtocolMessage() != nil:
		// Revokes, edits, app-state key shares, and other bookkeeping the
		// protocol sends as messages.
		m.Kind = "system"
	case msg.GetAlbumMessage() != nil:
		// The album marker that precedes its individual image/video rows.
		m.Kind = "album"
	case msg.GetSecretEncryptedMessage() != nil:
		m.Kind = "view_once"
		m.Text = "(view-once media — viewable only on the paired phone)"
	case msg.GetTemplateMessage() != nil:
		tm := msg.GetTemplateMessage()
		m.Kind = "template"
		var header *waE2E.Message
		m.Text, header = templateText(tm)
		m.QuotedID = tm.GetContextInfo().GetStanzaID()
		setHeaderMedia(&m, header)
	case msg.GetInteractiveMessage() != nil:
		im := msg.GetInteractiveMessage()
		m.Kind = "interactive"
		var header *waE2E.Message
		m.Text, header = interactiveText(im)
		m.QuotedID = im.GetContextInfo().GetStanzaID()
		setHeaderMedia(&m, header)
	case msg.GetButtonsMessage() != nil:
		bm := msg.GetButtonsMessage()
		m.Kind = "buttons"
		var header *waE2E.Message
		m.Text, header = buttonsText(bm)
		m.QuotedID = bm.GetContextInfo().GetStanzaID()
		setHeaderMedia(&m, header)
	case msg.GetListMessage() != nil:
		lm := msg.GetListMessage()
		m.Kind = "list"
		m.Text = listText(lm)
		m.QuotedID = lm.GetContextInfo().GetStanzaID()
	case msg.GetInteractiveResponseMessage() != nil:
		r := msg.GetInteractiveResponseMessage()
		m.Kind = "interactive_response"
		m.Text = interactiveResponseText(r)
		m.QuotedID = r.GetContextInfo().GetStanzaID()
	case msg.GetButtonsResponseMessage() != nil:
		r := msg.GetButtonsResponseMessage()
		m.Kind = "button_reply"
		var l lines
		l.add(r.GetSelectedDisplayText(), idLine(r.GetSelectedButtonID()))
		m.Text = l.String()
		m.QuotedID = r.GetContextInfo().GetStanzaID()
	case msg.GetTemplateButtonReplyMessage() != nil:
		r := msg.GetTemplateButtonReplyMessage()
		m.Kind = "button_reply"
		var l lines
		l.add(r.GetSelectedDisplayText(), idLine(r.GetSelectedID()))
		m.Text = l.String()
		m.QuotedID = r.GetContextInfo().GetStanzaID()
	case msg.GetListResponseMessage() != nil:
		r := msg.GetListResponseMessage()
		m.Kind = "list_reply"
		var l lines
		l.add(r.GetTitle(), r.GetDescription(), idLine(r.GetSingleSelectReply().GetSelectedRowID()))
		m.Text = l.String()
		m.QuotedID = r.GetContextInfo().GetStanzaID()
	default:
		// No decoder for this type: keep whatever readable text it carries
		// rather than storing it empty, and say what type it was.
		m.Kind = otherKind(msg)
		m.Text = readableText(msg.ProtoReflect())
	}

	return m, chatName, isGroup
}

// setHeaderMedia attaches a structured message's header image, video or
// document as the row's media, so download_media can fetch it.
func setHeaderMedia(m *store.Message, header *waE2E.Message) {
	if header == nil {
		return
	}
	m.MediaRef = marshalMediaRef(header)
	m.MediaFilename = header.GetDocumentMessage().GetFileName()
}

// idLine renders the id of the option a reply picked, which is what a
// business's own records key on.
func idLine(id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	return "id: " + id
}

// unwrapMessage peels the FutureProofMessage envelopes WhatsApp nests real
// content in — disappearing-chat (ephemeral), view-once, and
// document-with-caption messages all arrive wrapped — returning the
// innermost message so it decodes as what it is and its media reference
// points at content the download dispatch can find. The loop is bounded
// rather than unconditional so a malformed self-nested payload cannot spin
// it; real messages wrap at most a couple of layers.
func unwrapMessage(msg *waE2E.Message) *waE2E.Message {
	for range 4 {
		var inner *waE2E.Message
		switch {
		case msg.GetEphemeralMessage().GetMessage() != nil:
			inner = msg.GetEphemeralMessage().GetMessage()
		case msg.GetViewOnceMessage().GetMessage() != nil:
			inner = msg.GetViewOnceMessage().GetMessage()
		case msg.GetViewOnceMessageV2().GetMessage() != nil:
			inner = msg.GetViewOnceMessageV2().GetMessage()
		case msg.GetViewOnceMessageV2Extension().GetMessage() != nil:
			inner = msg.GetViewOnceMessageV2Extension().GetMessage()
		case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			inner = msg.GetDocumentWithCaptionMessage().GetMessage()
		default:
			return msg
		}
		msg = inner
	}
	return msg
}

// pollCreation returns the poll-creation payload regardless of which
// versioned field carries it (all but V4, a FutureProofMessage variant,
// share the same payload type), or nil when msg is not a poll creation.
func pollCreation(msg *waE2E.Message) *waE2E.PollCreationMessage {
	for _, p := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(),
		msg.GetPollCreationMessageV2(),
		msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(),
		msg.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return p
		}
	}
	return nil
}

// otherKind names a message type nothing above recognized: the populated
// protobuf field's name, trimmed of its "Message" suffix, becomes an
// "other:<subtype>" hint (e.g. "other:buttons"), so a reader at least
// knows what kind of item the row is. The sender-key distribution blob
// rides along with real content in group messages and is transport, not
// content, so it is only ever the hint of last resort.
func otherKind(msg *waE2E.Message) string {
	var first, fallback string
	rangeInOrder(msg.ProtoReflect(), func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		name := string(fd.Name())
		trimmed := strings.TrimSuffix(name, "Message")
		if trimmed == name || trimmed == "" {
			return true
		}
		if trimmed == "senderKeyDistribution" || trimmed == "fastRatchetKeySenderKeyDistribution" {
			fallback = trimmed
			return true
		}
		if first == "" {
			first = trimmed
		}
		return true
	})
	switch {
	case first != "":
		return "other:" + first
	case fallback != "":
		return "other:" + fallback
	default:
		return "other"
	}
}

// marshalMediaRef serializes msg for later use with Bridge.DownloadMedia.
// It returns nil (rather than an error) on a marshal failure, since the
// message row is still valid without a working media reference and
// decodeMessage has no error return.
func marshalMediaRef(msg *waE2E.Message) []byte {
	data, err := proto.Marshal(msg)
	if err != nil {
		return nil
	}
	return data
}

// decodeReceipt extracts a read-receipt update from evt. ok is false for
// receipt types that don't represent the user having read a message
// (delivered, retry, and so on), which callers should ignore.
func decodeReceipt(evt *events.Receipt) (chatJID string, ids []string, readAt int64, ok bool) {
	if evt.Type != types.ReceiptTypeRead && evt.Type != types.ReceiptTypeReadSelf {
		return "", nil, 0, false
	}
	return evt.Chat.String(), evt.MessageIDs, evt.Timestamp.Unix(), true
}

// decodeCallOffer, decodeCallAccept, and decodeCallTerminate extract an
// InsertCall record from the corresponding whatsmeow call event. whatsmeow
// only reports calls placed to this account, so direction is always
// "incoming". isVideo is always false: neither event exposes a typed field
// for it, and the raw offer node's video indicator is undocumented — a
// fixed false is a known-wrong guess in the audio case, but a better one
// isn't available without depending on undocumented protocol internals.

func decodeCallOffer(evt *events.CallOffer) (id, peerJID string, ts int64, direction, status string, isVideo bool) {
	return evt.CallID, evt.From.String(), evt.Timestamp.Unix(), "incoming", "ringing", false
}

func decodeCallAccept(evt *events.CallAccept) (id, peerJID string, ts int64, direction, status string, isVideo bool) {
	return evt.CallID, evt.From.String(), evt.Timestamp.Unix(), "incoming", "answered", false
}

func decodeCallTerminate(evt *events.CallTerminate) (id, peerJID string, ts int64, direction, status string, isVideo bool) {
	return evt.CallID, evt.From.String(), evt.Timestamp.Unix(), "incoming", callStatus(evt.Reason), false
}

// callStatus maps a CallTerminate reason to the store's status enum. An
// answered call that ends normally also arrives here (whatsmeow doesn't
// distinguish "ended" from "never answered" in this event), and its reason
// string isn't one of the recognized ones below, so it falls through to
// "unknown" and overwrites whatever InsertCall recorded from CallAccept.
// The status column holds only the most recent report, not a history, so a
// normally-ended call reads as "unknown" rather than "answered" — a call
// row is a last-known-state snapshot, not a call log entry.
func callStatus(reason string) string {
	switch strings.ToLower(reason) {
	case "timeout":
		return "missed"
	case "reject", "decline", "busy":
		return "rejected"
	default:
		return "unknown"
	}
}

// decodeHistorySyncConversation is pure: it extracts the chat identity from
// one HistorySync conversation record. ok is false when the conversation's
// ID isn't a parseable, non-empty JID.
func decodeHistorySyncConversation(conv *waHistorySync.Conversation) (jid, name string, isGroup, ok bool) {
	parsed, err := types.ParseJID(conv.GetID())
	if err != nil || parsed.User == "" {
		return "", "", false, false
	}
	return parsed.String(), conv.GetName(), parsed.Server == types.GroupServer, true
}

// decodeContact is pure: it extracts a full-name contact update from an
// app-state Contact sync event. ok is false when the event carries no full
// name (whatsmeow's ContactAction has no field for phone or business name;
// those come from the message-driven push-name path and from Business
// vCards respectively, neither of which is this event).
func decodeContact(evt *events.Contact) (jid, fullName string, ok bool) {
	fullName = evt.Action.GetFullName()
	if fullName == "" {
		return "", "", false
	}
	return evt.JID.String(), fullName, true
}

// decodePushName is pure: it extracts the updated push name from a
// PushName event. Callers should ignore a returned empty pushName.
func decodePushName(evt *events.PushName) (jid, pushName string) {
	return evt.JID.String(), evt.NewPushName
}

// phoneFromJID derives a phone number from jid's local part when it looks
// like one — e.g. "15551234567@s.whatsapp.net" -> "15551234567". It returns
// "" for anything else a contact upsert's jid argument can be: a JID that
// fails to parse, one on a server other than the personal-account server
// (a group JID's local part is a group id, numeric but not a phone number),
// or a local part containing anything but digits. UpsertContact's
// empty-never-overwrites rule means returning "" here only ever leaves
// whatever phone (if any) is already on file, never blanks a better one.
func phoneFromJID(jid string) string {
	parsed, err := types.ParseJID(jid)
	if err != nil || parsed.User == "" || parsed.Server != types.DefaultUserServer {
		return ""
	}
	for _, r := range parsed.User {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return parsed.User
}

// decodeGroupInfoName is pure: it extracts a group rename from a GroupInfo
// event. ok is false when this particular metadata change wasn't a rename
// (GroupInfo also carries topic, membership, and other changes this bridge
// doesn't track).
func decodeGroupInfoName(evt *events.GroupInfo) (jid, name string, ok bool) {
	if evt.Name == nil || evt.Name.Name == "" {
		return "", "", false
	}
	return evt.JID.String(), evt.Name.Name, true
}
