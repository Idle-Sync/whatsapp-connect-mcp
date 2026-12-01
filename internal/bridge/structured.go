package bridge

import (
	"bytes"
	"encoding/json"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Business accounts send templates, interactive menus, button and list
// messages, and a tap on one of them comes back as a response message.
// All of them carry their words in nested fields rather than in a top-level
// text, so each gets a decoder here that flattens what a person would read
// on the phone (title, body, footer, button labels and link targets, the
// option picked) into one text, one item per line. That text is what
// list_messages shows and what search matches.
//
// maxStructuredText bounds the flattened text. A list message can carry
// dozens of rows; past this the rest is cut rather than letting one
// message dwarf a page of results.
const maxStructuredText = 4000

// lines collects non-empty, de-duplicated lines in order. It stops taking
// lines once it holds more than maxStructuredText bytes: decoding runs on
// the event goroutine every other message waits behind, so a message with
// tens of thousands of rows must cost no more than one that fills the cap.
type lines struct {
	items []string
	seen  map[string]bool
	size  int
}

func (l *lines) full() bool { return l.size > maxStructuredText }

func (l *lines) add(parts ...string) {
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || l.seen[p] || l.full() {
			continue
		}
		if l.seen == nil {
			l.seen = make(map[string]bool)
		}
		l.seen[p] = true
		l.items = append(l.items, p)
		l.size += len(p) + 1
	}
}

func (l *lines) String() string {
	s := strings.Join(l.items, "\n")
	if len(s) > maxStructuredText {
		cut := maxStructuredText
		for cut > 0 && !utf8RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// button renders a button as its label, with its target after an arrow
// when there is one (a link or a phone number), so the reader sees where
// the button leads.
func button(label, target string) string {
	label, target = strings.TrimSpace(label), strings.TrimSpace(target)
	switch {
	case label == "":
		return target
	case target == "":
		return "[" + label + "]"
	default:
		return "[" + label + "] → " + target
	}
}

// templateText flattens a template message: its title, body, footer and
// buttons, from whichever of the hydrated forms carries them.
func templateText(tm *waE2E.TemplateMessage) (text string, header *waE2E.Message) {
	var l lines
	ht := tm.GetHydratedTemplate()
	if ht == nil {
		ht = tm.GetHydratedFourRowTemplate()
	}
	if ht != nil {
		l.add(ht.GetHydratedTitleText(), ht.GetHydratedContentText(), ht.GetHydratedFooterText())
		for _, b := range ht.GetHydratedButtons() {
			switch {
			case b.GetUrlButton() != nil:
				l.add(button(b.GetUrlButton().GetDisplayText(), b.GetUrlButton().GetURL()))
			case b.GetCallButton() != nil:
				l.add(button(b.GetCallButton().GetDisplayText(), b.GetCallButton().GetPhoneNumber()))
			case b.GetQuickReplyButton() != nil:
				l.add(button(b.GetQuickReplyButton().GetDisplayText(), ""))
			}
		}
		header = headerMedia(ht.GetImageMessage(), ht.GetVideoMessage(), ht.GetDocumentMessage())
	}
	if im := tm.GetInteractiveMessageTemplate(); im != nil {
		t, h := interactiveText(im)
		l.add(t)
		if header == nil {
			header = h
		}
	}
	return l.String(), header
}

// interactiveText flattens an interactive message: header, body, footer,
// native-flow buttons (whose labels and links travel as JSON), and each
// card of a carousel.
func interactiveText(im *waE2E.InteractiveMessage) (text string, header *waE2E.Message) {
	var l lines
	h := im.GetHeader()
	l.add(h.GetTitle(), h.GetSubtitle(), im.GetBody().GetText(), im.GetFooter().GetText())
	header = headerMedia(h.GetImageMessage(), h.GetVideoMessage(), h.GetDocumentMessage())
	for _, b := range im.GetNativeFlowMessage().GetButtons() {
		if l.full() {
			break
		}
		l.add(nativeFlowButton(b.GetName(), b.GetButtonParamsJSON()))
	}
	for _, card := range im.GetCarouselMessage().GetCards() {
		if l.full() {
			break
		}
		t, ch := interactiveText(card)
		l.add(t)
		if header == nil {
			header = ch
		}
	}
	return l.String(), header
}

// nativeFlowButton reads a native-flow button's label and target out of
// its params JSON. Unparseable params fall back to the button's type name,
// which at least says what kind of button it was.
func nativeFlowButton(name, paramsJSON string) string {
	var p struct {
		DisplayText string `json:"display_text"`
		URL         string `json:"url"`
		PhoneNumber string `json:"phone_number"`
		CopyCode    string `json:"copy_code"`
		Title       string `json:"title"`
	}
	if err := json.Unmarshal([]byte(paramsJSON), &p); err != nil {
		return button(name, "")
	}
	label := p.DisplayText
	if label == "" {
		label = p.Title
	}
	if label == "" {
		label = name
	}
	target := p.URL
	if target == "" {
		target = p.PhoneNumber
	}
	if target == "" {
		target = p.CopyCode
	}
	return button(label, target)
}

// interactiveResponseText is the reply to an interactive message: the text
// the phone shows for it, and what was submitted with it.
func interactiveResponseText(r *waE2E.InteractiveResponseMessage) string {
	var l lines
	l.add(r.GetBody().GetText())
	if nf := r.GetNativeFlowResponseMessage(); nf != nil {
		l.add(compactJSON(nf.GetParamsJSON()))
	}
	return l.String()
}

// compactJSON strips the whitespace from a JSON payload and nothing else:
// key order, escapes and numbers stay exactly as sent, since an order or
// booking id in there is what a business keys on and what search should
// find. Text that is not JSON is returned as given.
func compactJSON(s string) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		return s
	}
	if out := buf.String(); out != "{}" && out != "null" {
		return out
	}
	return ""
}

// buttonsText flattens a buttons message: header text, body, footer and
// the button labels.
func buttonsText(bm *waE2E.ButtonsMessage) (text string, header *waE2E.Message) {
	var l lines
	l.add(bm.GetText(), bm.GetContentText(), bm.GetFooterText())
	for _, b := range bm.GetButtons() {
		l.add(button(b.GetButtonText().GetDisplayText(), ""))
	}
	return l.String(), headerMedia(bm.GetImageMessage(), bm.GetVideoMessage(), bm.GetDocumentMessage())
}

// listText flattens a list message: its title, description, footer, the
// button that opens it, and every section and row.
func listText(lm *waE2E.ListMessage) string {
	var l lines
	l.add(lm.GetTitle(), lm.GetDescription(), lm.GetFooterText(), button(lm.GetButtonText(), ""))
	for _, s := range lm.GetSections() {
		l.add(s.GetTitle())
		for _, r := range s.GetRows() {
			if l.full() {
				return l.String()
			}
			row := r.GetTitle()
			if d := strings.TrimSpace(r.GetDescription()); d != "" {
				row += " — " + d
			}
			l.add("• " + strings.TrimSpace(row))
		}
	}
	return l.String()
}

// MediaKind names the attachment a media reference holds, in the kinds
// message rows use (image, video, video_note, voice, audio, document,
// sticker), or "" when it holds none. A row's own kind says what the
// message is, which for a template or interactive message is not what its
// header attachment is; the saved file's extension follows the
// attachment.
func MediaKind(ref []byte) string {
	var msg waE2E.Message
	if len(ref) == 0 || proto.Unmarshal(ref, &msg) != nil {
		return ""
	}
	switch {
	case msg.GetImageMessage() != nil:
		return "image"
	case msg.GetVideoMessage() != nil:
		return "video"
	case msg.GetPtvMessage() != nil:
		return "video_note"
	case msg.GetAudioMessage() != nil:
		if msg.GetAudioMessage().GetPTT() {
			return "voice"
		}
		return "audio"
	case msg.GetDocumentMessage() != nil:
		return "document"
	case msg.GetStickerMessage() != nil:
		return "sticker"
	}
	return ""
}

// MediaKind is the package function of that name, as a method so the MCP
// tools reach it through their Live interface.
func (b *Bridge) MediaKind(ref []byte) string { return MediaKind(ref) }

// headerMedia wraps a structured message's header attachment in a message
// of its own, the shape downloadMessage dispatches on, so download_media
// fetches it like any image, video or document.
func headerMedia(im *waE2E.ImageMessage, vm *waE2E.VideoMessage, dm *waE2E.DocumentMessage) *waE2E.Message {
	switch {
	case im != nil:
		return &waE2E.Message{ImageMessage: im}
	case vm != nil:
		return &waE2E.Message{VideoMessage: vm}
	case dm != nil:
		return &waE2E.Message{DocumentMessage: dm}
	}
	return nil
}

// readableFieldNames are the protobuf string fields that hold words a
// person reads, across WhatsApp's message types. readableText collects
// them from a message type no decoder knows yet.
var readableFieldNames = map[string]bool{
	"text": true, "caption": true, "title": true, "subtitle": true, "description": true,
	"body": true, "contentText": true, "footerText": true, "displayText": true,
	"selectedDisplayText": true, "hydratedContentText": true, "hydratedFooterText": true,
	"hydratedTitleText": true, "name": true, "conversation": true,
}

// rangeInOrder calls f for each populated field of m in declaration order,
// until f returns false. protoreflect's own Range visits fields in an
// order that changes from one build to the next on purpose, so anything
// whose result depends on field order must walk them this way.
func rangeInOrder(m protoreflect.Message, f func(protoreflect.FieldDescriptor, protoreflect.Value) bool) {
	fds := m.Descriptor().Fields()
	for i := 0; i < fds.Len(); i++ {
		fd := fds.Get(i)
		if !m.Has(fd) {
			continue
		}
		if !f(fd, m.Get(fd)) {
			return
		}
	}
}

// readableText is the last resort for a message type with no decoder: it
// walks the message and keeps every string field named like readable text,
// so a type WhatsApp adds later still shows its words and is searchable
// instead of being stored empty. contextInfo is skipped (it holds the
// quoted message, not this one), and the walk is depth-bounded.
func readableText(msg protoreflect.Message) string {
	var l lines
	var walk func(m protoreflect.Message, depth int)
	walk = func(m protoreflect.Message, depth int) {
		if depth > 6 || l.full() {
			return
		}
		rangeInOrder(m, func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			if l.full() {
				return false
			}
			name := string(fd.Name())
			if name == "contextInfo" {
				return true
			}
			switch {
			case fd.Kind() == protoreflect.StringKind && !fd.IsList() && !fd.IsMap():
				if readableFieldNames[name] {
					l.add(v.String())
				}
			case fd.Kind() == protoreflect.MessageKind && fd.IsList():
				list := v.List()
				for i := 0; i < list.Len() && !l.full(); i++ {
					walk(list.Get(i).Message(), depth+1)
				}
			case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
				walk(v.Message(), depth+1)
			}
			return true
		})
	}
	walk(msg, 0)
	return l.String()
}
