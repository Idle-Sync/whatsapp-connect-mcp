package feedback

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRedactRemovesPrivateDetails(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"user jid", "sending to 15550001111@s.whatsapp.net failed", "sending to [jid] failed"},
		{"group jid", "group 120363000000000000@g.us", "group [jid]"},
		{"lid", "peer 99887766554433@lid", "peer [jid]"},
		{"email", "mail me at someone@example.com", "mail me at [email]"},
		{"phone with plus", "call +1 555 000 1111 now", "call [phone] now"},
		{"phone with dashes", "number 555-000-1111.", "number [phone]."},
		{"unix path", "opened /home/someone/.config/whatsapp-connect-mcp/messages.db", "opened [path]"},
		{"home path", "file ~/Desktop/report.pdf missing", "file [path] missing"},
		{"quoted path", `path="/tmp/x/y.ogg"`, `path="[path]"`},
		{"backticked path", "opened `/home/someone/x.db` and failed", "opened `[path]` and failed"},
		{"path after colon", "path:/home/someone/x.db", "path:[path]"},
		{"path after comma", "tried a,/srv/data/x.db", "tried a,[path]"},
		{"file url path", "file:/home/someone/x.jpg", "[path]"},
		{"file url, empty host", "open file:///home/someone/x.jpg", "open [path]"},
		{"file url with host", "open file://localhost/home/someone/x.jpg", "open [path]"},
		{"comma inside a path", "opened /home/a,b/c;d/x.db, then failed", "opened [path], then failed"},
		{"windows forward slashes", "at C:/Users/someone/x.jpg", "at [path]"},
		{"phone after a date", "sent 2026-12-01 (415) 555-1234 failed", "sent 2026-12-01 ([phone] failed"},
		{"phone after a date, no brackets", "on 2026-12-01 07911 123456", "on 2026-12-01 [phone]"},
		{"windows path", `at C:\Users\someone\AppData\x.db`, "at [path]"},
		{"github token", "token ghp_abcdefghijklmnopqrstuvwxyz0123456789", "token [token]"},
		{"hex secret", "draft_token 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08 expired",
			"draft_token [token] expired"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRedactor(nil, nil)
			if got := r.text(tt.in); got != tt.want {
				t.Fatalf("redact(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if r.count == 0 {
				t.Fatal("count stayed 0 after a redaction")
			}
		})
	}
}

// TestRedactKeepsOrdinaryText: a report is useless if redaction eats the
// parts a maintainer needs — tool names, versions, dates, URLs, small
// numbers.
func TestRedactKeepsOrdinaryText(t *testing.T) {
	for _, in := range []string{
		"send_message returned rate limit reached — retry after 5s",
		"running 0.3.9 on 2026-12-01 at 21:36",
		"see https://github.com/Idle-Sync/whatsapp-connect-mcp/issues/12",
		"list_messages with limit 100 returned 42 rows",
		"and/or the doctor tool",
		"get_message_context_with_a_really_long_name_here works",
	} {
		r := newRedactor(nil, nil)
		if got := r.text(in); got != in {
			t.Errorf("redact(%q) = %q, want it unchanged", in, got)
		}
	}
}

func TestRedactNames(t *testing.T) {
	r := newRedactor([]string{"Ann", "Ann Lee", "Family Group", "Al", "  "}, nil)
	got := r.text("Ann Lee wrote in Family group; ann replied. Annual report and Al unchanged.")
	want := "[name] wrote in [name]; [name] replied. Annual report and Al unchanged."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if r.count != 3 {
		t.Fatalf("count = %d, want 3", r.count)
	}
}

func TestNameCandidates(t *testing.T) {
	got := NameCandidates("Ann and ann went", "to Bob's 12 place")
	if strings.Join(got, ",") != "Ann,and,went,Bob,place" {
		t.Fatalf("got %v", got)
	}
	got = NameCandidates("Ann and ann", "Bob's")
	if strings.Join(got, ",") != "Ann,and,Bob" {
		t.Fatalf("got %v", got)
	}
}

// TestRedactPeopleByPart: a contact's first name alone still names them.
// Chat names are not split, since their parts are ordinary words.
func TestRedactPeopleByPart(t *testing.T) {
	r := newRedactor([]string{"Family Group"}, []string{"Priya Shah"})
	got := r.text("Asked for Priya's messages; Shah replied in the family chat.")
	if got != "Asked for [name]'s messages; [name] replied in the family chat." {
		t.Fatalf("got %q", got)
	}
}

// TestRedactPartsSkipNotNameParts: "the" and "and" in a contact's name do
// not blank those words; every other part, and the whole name, still
// match in any case.
func TestRedactPartsSkipNotNameParts(t *testing.T) {
	r := newRedactor(nil, []string{"The Corner Shop", "Bread And Butter", "Priya Shah", "Nor Aishah", "Than Htut", "Kelvin Lee"})
	got := r.text("The shop and the bread: asked for priya's messages; Nor called, Than visited, \u212aELVIN wrote, the corner shop too.")
	want := "The [name] and the [name]: asked for [name]'s messages; [name] called, [name] visited, [name] wrote, [name] too."
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	// A whole name is never skipped, even one that is a skipped part.
	if got := newRedactor(nil, []string{"The"}).text("The end"); got != "[name] end" {
		t.Fatalf("whole name %q", got)
	}
}

// TestRedactNamesAroundCaseChangingLetters: letters whose lowercase form
// has a different byte length must neither crash redaction nor shift
// where it cuts.
func TestRedactNamesAroundCaseChangingLetters(t *testing.T) {
	for _, in := range []string{"Ⱥ Ann Lee", "İİİİ Ann Lee", "\u212a\u212a Ann Lee"} {
		r := newRedactor(nil, []string{"Ann Lee"})
		got := r.text(in)
		if strings.Contains(got, "Ann") || strings.Contains(got, "Lee") || !utf8.ValidString(got) {
			t.Errorf("redact(%q) = %q", in, got)
		}
	}
	r := newRedactor(nil, []string{"Kelvin"})
	if got := r.text("\u212aELVIN wrote"); got != "[name] wrote" {
		t.Errorf("case-folded name kept: %q", got)
	}
}
