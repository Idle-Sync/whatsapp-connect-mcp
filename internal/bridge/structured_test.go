package bridge

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestDecodeTemplateMessage(t *testing.T) {
	m := decodeKind(t, &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
		HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{
			Title:               &waE2E.TemplateMessage_HydratedFourRowTemplate_HydratedTitleText{HydratedTitleText: "Your order"},
			HydratedContentText: proto.String("Order 42 has shipped."),
			HydratedFooterText:  proto.String("Reply STOP to opt out"),
			HydratedButtons: []*waE2E.HydratedTemplateButton{
				{HydratedButton: &waE2E.HydratedTemplateButton_UrlButton{UrlButton: &waE2E.HydratedTemplateButton_HydratedURLButton{
					DisplayText: proto.String("Track"), URL: proto.String("https://example.com/t/42")}}},
				{HydratedButton: &waE2E.HydratedTemplateButton_CallButton{CallButton: &waE2E.HydratedTemplateButton_HydratedCallButton{
					DisplayText: proto.String("Call us"), PhoneNumber: proto.String("+15550001111")}}},
				{HydratedButton: &waE2E.HydratedTemplateButton_QuickReplyButton{QuickReplyButton: &waE2E.HydratedTemplateButton_HydratedQuickReplyButton{
					DisplayText: proto.String("Thanks"), ID: proto.String("qr-1")}}},
			},
		},
	}})
	want := "Your order\nOrder 42 has shipped.\nReply STOP to opt out\n[Track] → https://example.com/t/42\n[Call us] → +15550001111\n[Thanks]"
	if m.Kind != "template" || m.Text != want {
		t.Fatalf("kind=%q text=%q\nwant template %q", m.Kind, m.Text, want)
	}
	if m.MediaRef != nil {
		t.Fatal("a template with no header media got a media_ref")
	}
}

func TestDecodeTemplateHeaderImageIsDownloadable(t *testing.T) {
	img := &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), DirectPath: proto.String("/v/x")}
	m := decodeKind(t, &waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
		HydratedTemplate: &waE2E.TemplateMessage_HydratedFourRowTemplate{
			Title:               &waE2E.TemplateMessage_HydratedFourRowTemplate_ImageMessage{ImageMessage: img},
			HydratedContentText: proto.String("Sale today"),
		},
	}})
	var ref waE2E.Message
	if err := proto.Unmarshal(m.MediaRef, &ref); err != nil {
		t.Fatalf("media_ref: %v", err)
	}
	if ref.GetImageMessage().GetDirectPath() != "/v/x" {
		t.Fatalf("media_ref does not carry the header image as an image message: %v", &ref)
	}
}

func TestDecodeInteractiveMessage(t *testing.T) {
	m := decodeKind(t, &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Header: &waE2E.InteractiveMessage_Header{Title: proto.String("Menu")},
		Body:   &waE2E.InteractiveMessage_Body{Text: proto.String("Pick one")},
		Footer: &waE2E.InteractiveMessage_Footer{Text: proto.String("Easy shop")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
				{Name: proto.String("cta_url"), ButtonParamsJSON: proto.String(`{"display_text":"Open","url":"https://example.com"}`)},
				{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Yes","id":"y"}`)},
				{Name: proto.String("cta_copy"), ButtonParamsJSON: proto.String(`{"display_text":"Copy code","copy_code":"SAVE10"}`)},
				{Name: proto.String("mystery"), ButtonParamsJSON: proto.String(`not json`)},
			},
		}},
	}})
	want := "Menu\nPick one\nEasy shop\n[Open] → https://example.com\n[Yes]\n[Copy code] → SAVE10\n[mystery]"
	if m.Kind != "interactive" || m.Text != want {
		t.Fatalf("kind=%q text=%q\nwant interactive %q", m.Kind, m.Text, want)
	}
}

func TestDecodeInteractiveCarousel(t *testing.T) {
	card := func(s string) *waE2E.InteractiveMessage {
		return &waE2E.InteractiveMessage{Body: &waE2E.InteractiveMessage_Body{Text: proto.String(s)}}
	}
	m := decodeKind(t, &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Our picks")},
		InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
			Cards: []*waE2E.InteractiveMessage{card("Red shoes"), card("Blue hat")},
		}},
	}})
	if m.Text != "Our picks\nRed shoes\nBlue hat" {
		t.Fatalf("text=%q", m.Text)
	}
}

func TestDecodeReplies(t *testing.T) {
	tests := []struct {
		name     string
		msg      *waE2E.Message
		kind     string
		wantText string
	}{
		{"interactive response", &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
			Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Book a table")},
			InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{
				Name: proto.String("flow"), ParamsJSON: proto.String(`{ "date": "2026-12-02", "people": 2 }`),
			}},
		}}, "interactive_response", "Book a table\n{\"date\":\"2026-12-02\",\"people\":2}"},
		{"buttons response", &waE2E.Message{ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{
			SelectedButtonID: proto.String("b2"),
			Response:         &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "No thanks"},
		}}, "button_reply", "No thanks\nid: b2"},
		{"template button reply", &waE2E.Message{TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{
			SelectedID: proto.String("qr-1"), SelectedDisplayText: proto.String("Thanks"),
		}}, "button_reply", "Thanks\nid: qr-1"},
		{"list response", &waE2E.Message{ListResponseMessage: &waE2E.ListResponseMessage{
			Title: proto.String("Large"), Description: proto.String("12 inch"),
			SingleSelectReply: &waE2E.ListResponseMessage_SingleSelectReply{SelectedRowID: proto.String("size-l")},
		}}, "list_reply", "Large\n12 inch\nid: size-l"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := decodeKind(t, tt.msg)
			if m.Kind != tt.kind || m.Text != tt.wantText {
				t.Fatalf("kind=%q text=%q, want %s %q", m.Kind, m.Text, tt.kind, tt.wantText)
			}
		})
	}
}

func TestDecodeButtonsAndListMessages(t *testing.T) {
	m := decodeKind(t, &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{
		Header:      &waE2E.ButtonsMessage_Text{Text: "Survey"},
		ContentText: proto.String("Did it arrive?"),
		Buttons: []*waE2E.ButtonsMessage_Button{
			{ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("Yes")}},
			{ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: proto.String("No")}},
		},
	}})
	if m.Kind != "buttons" || m.Text != "Survey\nDid it arrive?\n[Yes]\n[No]" {
		t.Fatalf("buttons: kind=%q text=%q", m.Kind, m.Text)
	}

	m = decodeKind(t, &waE2E.Message{ListMessage: &waE2E.ListMessage{
		Title: proto.String("Sizes"), Description: proto.String("Choose a size"), ButtonText: proto.String("View"),
		Sections: []*waE2E.ListMessage_Section{{Title: proto.String("Pizza"), Rows: []*waE2E.ListMessage_Row{
			{Title: proto.String("Small"), Description: proto.String("8 inch")},
			{Title: proto.String("Large")},
		}}},
	}})
	if m.Kind != "list" || m.Text != "Sizes\nChoose a size\n[View]\nPizza\n• Small — 8 inch\n• Large" {
		t.Fatalf("list: kind=%q text=%q", m.Kind, m.Text)
	}
}

// TestDecodeUnknownTypeKeepsReadableText: a type with no decoder still
// keeps the words it carries, so it can be read and searched.
func TestDecodeUnknownTypeKeepsReadableText(t *testing.T) {
	m := decodeKind(t, &waE2E.Message{ProductMessage: &waE2E.ProductMessage{
		Product: &waE2E.ProductMessage_ProductSnapshot{
			Title: proto.String("Blue hat"), Description: proto.String("Wool, one size"),
			ProductID: proto.String("p-77"),
		},
		ContextInfo: &waE2E.ContextInfo{QuotedMessage: &waE2E.Message{Conversation: proto.String("quoted, not this message")}},
	}})
	if m.Kind != "other:product" || m.Text != "Blue hat\nWool, one size" {
		t.Fatalf("kind=%q text=%q", m.Kind, m.Text)
	}
}

func TestStructuredTextIsBounded(t *testing.T) {
	var rows []*waE2E.ListMessage_Row
	for range 500 {
		rows = append(rows, &waE2E.ListMessage_Row{Title: proto.String(strings.Repeat("é", 20) + string(rune('a'+len(rows)%26)) + strings.Repeat("x", len(rows)))})
	}
	m := decodeKind(t, &waE2E.Message{ListMessage: &waE2E.ListMessage{Sections: []*waE2E.ListMessage_Section{{Rows: rows}}}})
	if len(m.Text) > maxStructuredText+len("…") || !strings.HasSuffix(m.Text, "…") || !utf8.ValidString(m.Text) {
		t.Fatalf("text not bounded cleanly: len %d", len(m.Text))
	}
}

// TestHugeListDecodesQuickly: decoding runs on the goroutine every other
// event waits behind, so a list with tens of thousands of rows must stop
// at the text cap instead of costing time per row squared.
func TestHugeListDecodesQuickly(t *testing.T) {
	rows := make([]*waE2E.ListMessage_Row, 60000)
	for i := range rows {
		rows[i] = &waE2E.ListMessage_Row{Title: proto.String(fmt.Sprintf("row %d", i))}
	}
	start := time.Now()
	m := decodeKind(t, &waE2E.Message{ListMessage: &waE2E.ListMessage{Sections: []*waE2E.ListMessage_Section{{Rows: rows}}}})
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("decoding took %v", d)
	}
	if len(m.Text) > maxStructuredText+len("…") {
		t.Fatalf("text is %d bytes", len(m.Text))
	}
}

func TestCompactJSONKeepsWhatWasSent(t *testing.T) {
	in := `{ "z": 1, "desc": "A & B <x>", "id": 12345678901234567890 }`
	if got := compactJSON(in); got != `{"z":1,"desc":"A & B <x>","id":12345678901234567890}` {
		t.Fatalf("got %s", got)
	}
	if compactJSON(" {} ") != "" || compactJSON("not json") != "not json" {
		t.Fatal("empty or non-JSON params handled wrongly")
	}
}

func TestMediaKind(t *testing.T) {
	ref := func(m *waE2E.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for want, msg := range map[string]*waE2E.Message{
		"image":    {ImageMessage: &waE2E.ImageMessage{}},
		"video":    {VideoMessage: &waE2E.VideoMessage{}},
		"document": {DocumentMessage: &waE2E.DocumentMessage{}},
		"voice":    {AudioMessage: &waE2E.AudioMessage{PTT: proto.Bool(true)}},
		"audio":    {AudioMessage: &waE2E.AudioMessage{}},
		"":         {Conversation: proto.String("hi")},
	} {
		if got := MediaKind(ref(msg)); got != want {
			t.Errorf("MediaKind = %q, want %q", got, want)
		}
	}
	if MediaKind([]byte{0xff, 0xff}) != "" || MediaKind(nil) != "" {
		t.Error("garbage or empty ref named an attachment")
	}
}
