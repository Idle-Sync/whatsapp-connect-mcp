// Package feedback files an agent's report about this MCP server as an
// issue on its GitHub repository, from the user's own GitHub login and
// only with the user's approval of the exact text.
//
// It mirrors the send gate's consent flow: Draft posts nothing and returns
// the full text plus a single-use draft token bound to the report; Commit
// posts only when called with that token and the identical report. There
// is no trusted shortcut, and consent never carries from one report to the
// next. A rolling daily limit, kept on disk, caps how much any agent can
// post.
//
// Everything an agent writes is redacted before it is shown or posted
// (see redact.go), and the evidence this package adds itself is limited
// to the version, OS, architecture, transport and doctor's findings, which
// doctor guarantees carry no JID, phone number, message text or path.
package feedback

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// The report kinds an agent may file.
const (
	KindBug             = "bug"
	KindAgentExperience = "agent-experience"
	KindIdea            = "idea"
)

// Field limits. A report is a few paragraphs; anything longer is a model
// pasting a transcript, which is the thing most likely to carry private
// text.
const (
	maxTitle     = 120
	maxText      = 4000
	maxErrorText = 2000
	maxTools     = 10
)

const (
	// draftTTL is how long the user has to read and approve a draft. A
	// whole issue takes longer to read than a WhatsApp message, hence
	// longer than the send gate's five minutes.
	draftTTL = 15 * time.Minute
	// draftCap bounds the pending drafts; the oldest is dropped past it.
	draftCap = 16
	// manualURLMax is the longest prefilled issues/new link handed out;
	// past it the body is left for the user to paste.
	manualURLMax = 8000
)

var toolNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// errDraftInvalid is deliberately generic, as in the send gate, so a
// caller cannot probe which tokens exist.
var errDraftInvalid = errors.New("draft expired, already used, or the report differs from the drafted one — call again without draft_token for a fresh draft")

// Report is what an agent submits. CommentOn, when non-zero, adds the
// report to that existing issue as a comment instead of opening a new one.
type Report struct {
	Kind         string   `json:"kind"`
	Title        string   `json:"title"`
	WhatHappened string   `json:"what_happened"`
	Expected     string   `json:"expected"`
	Tools        []string `json:"tools"`
	ErrorText    string   `json:"error_text"`
	CommentOn    int      `json:"comment_on"`
}

// Local is what the caller knows about this install that the report's
// redaction and evidence need.
type Local struct {
	// Names are chat names to redact wherever they appear in full;
	// People are contact names, redacted in full and by each part. See
	// NameCandidates for how a caller finds them.
	Names  []string
	People []string
	// Doctor is a short summary of doctor's findings.
	Doctor string
	// NamesUnchecked, when set, says why Names and People could not be
	// read. The draft then fails closed: its text never leaves this
	// machine (no duplicate search) and no token is minted, so the only
	// way it reaches GitHub is the user filing it by hand after reading it.
	NamesUnchecked string
}

// Draft is the result of a first call: the exact text that would be
// posted, and either a Token to post it with or, when posting is not
// possible, the reason and a link for the user to file it by hand.
type Draft struct {
	// Target says where the text would go: a new issue, or a comment on
	// Comment.
	Comment *Issue
	Title   string // empty for a comment
	Body    string
	// Token is set when the draft can be posted with Commit.
	Token string
	// Manual is set instead of Token: why this cannot be posted from
	// here, with ManualURL where the user can file it themselves.
	Manual    string
	ManualURL string
	// Redacted counts the private details removed from the agent's text.
	Redacted int
	// Duplicates are open or closed issues that may already cover this
	// report. DuplicateCheck explains a check that could not run.
	Duplicates     []Issue
	DuplicateCheck string
}

// Options configures a Filer.
type Options struct {
	// DataDir holds the daily-limit log.
	DataDir string
	// Version and Transport ("stdio" or "http") go into every report.
	Version   string
	Transport string
	// Token returns the GitHub token to post with, or an error wrapping
	// ErrNoCredentials. Called per draft and per commit.
	Token func(ctx context.Context) (string, error)
	// API is GitHub's REST root; empty means DefaultAPI.
	API string
	// HTTP is the client for GitHub requests; nil means http.DefaultClient.
	HTTP *http.Client
	// DailyLimit caps posts per rolling 24 hours; 0 means DefaultDailyLimit.
	DailyLimit int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type pending struct {
	report    Report
	title     string
	body      string
	commentOn int
	expires   time.Time
}

// Filer drafts and posts feedback reports. Construct with New.
type Filer struct {
	opts Options
	gh   github

	// postMu serializes commits, so two approvals racing cannot both pass
	// the daily limit check before either is recorded.
	postMu sync.Mutex

	mu     sync.Mutex
	drafts map[string]*pending
	order  []string
}

// New builds a Filer.
func New(o Options) *Filer {
	if o.API == "" {
		o.API = DefaultAPI
	}
	if o.HTTP == nil {
		o.HTTP = http.DefaultClient
	}
	if o.DailyLimit <= 0 {
		o.DailyLimit = DefaultDailyLimit
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Filer{opts: o, gh: github{api: strings.TrimRight(o.API, "/"), http: o.HTTP}, drafts: make(map[string]*pending)}
}

// Draft validates and redacts r, renders the text that would be posted,
// checks for duplicates, and returns it. It never posts anything.
func (f *Filer) Draft(ctx context.Context, r Report, local Local) (Draft, error) {
	if err := r.validate(); err != nil {
		return Draft{}, err
	}

	red := newRedactor(local.Names, local.People)
	title := red.text(strings.TrimSpace(r.Title))
	body := renderBody(red, r, f.opts.Version, f.opts.Transport, local.Doctor)
	d := Draft{Body: body}

	token, tokenErr := f.opts.Token(ctx)
	if tokenErr != nil && !errors.Is(tokenErr, ErrNoCredentials) {
		return Draft{}, tokenErr
	}

	if r.CommentOn > 0 {
		// Anonymous reads work on a public repository, so a target is
		// checked even with no login.
		is, err := f.gh.issue(ctx, token, r.CommentOn)
		if err != nil {
			return Draft{}, fmt.Errorf("cannot comment on #%d in %s: %w", r.CommentOn, Repo, err)
		}
		if is.PullRequest != nil {
			return Draft{}, fmt.Errorf("#%d in %s is a pull request, not an issue", r.CommentOn, Repo)
		}
		d.Comment = &is
		d.Body = "**Also seen:** " + title + "\n\n" + body
	} else {
		d.Title = r.Kind + ": " + title
		if local.NamesUnchecked == "" {
			d.Duplicates, d.DuplicateCheck = f.duplicates(ctx, token, title)
		} else {
			d.DuplicateCheck = "not searched: the text may still hold names"
		}
	}
	d.Redacted = red.count

	if local.NamesUnchecked != "" {
		d.Manual = local.NamesUnchecked
		d.ManualURL = manualURL(d)
		return d, nil
	}

	if tokenErr != nil {
		d.Manual = tokenErr.Error()
		d.ManualURL = manualURL(d)
		return d, nil
	}
	posted, err := recentPosts(f.opts.DataDir, f.opts.Now())
	if err != nil {
		return Draft{}, err
	}
	if len(posted) >= f.opts.DailyLimit {
		// Refused before a token is minted, so nobody approves a draft
		// that cannot post. Filing by hand stays open: the limit guards
		// against an agent posting in a loop, not against the user.
		d.Manual = limitError(posted, f.opts.DailyLimit).Error()
		d.ManualURL = manualURL(d)
		return d, nil
	}

	d.Token, err = newToken()
	if err != nil {
		return Draft{}, err
	}
	f.store(d.Token, &pending{report: r, title: d.Title, body: d.Body, commentOn: r.CommentOn})
	return d, nil
}

// Commit posts the draft behind token, provided r is the report it was
// drafted from and it has not expired or been used. It returns the URL of
// the new issue or comment.
//
// A token is good for one post at most, and the post is counted against
// the daily limit before it is sent, not after: a request that times out
// or gets an unreadable reply may still have posted, and must neither be
// retried on the same approval nor slip past the limit.
func (f *Filer) Commit(ctx context.Context, r Report, token string) (string, error) {
	f.postMu.Lock()
	defer f.postMu.Unlock()

	p, err := f.lookup(r, token)
	if err != nil {
		return "", err
	}
	ghToken, err := f.opts.Token(ctx)
	if err != nil {
		return "", err
	}
	if err := f.count(); err != nil {
		return "", err
	}
	f.discard(token) // claimed: one post per approval

	if p.commentOn > 0 {
		return f.gh.comment(ctx, ghToken, p.commentOn, p.body)
	}
	return f.gh.create(ctx, ghToken, p.title, p.body)
}

// count records one post in the log, or fails with limitError when the
// daily limit is used up. It holds the log's file lock from the read to
// the write, so sessions in other processes cannot both take the last
// slot.
func (f *Filer) count() error {
	unlock, err := lockLog(f.opts.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	now := f.opts.Now()
	posted, err := recentPosts(f.opts.DataDir, now)
	if err != nil {
		return err
	}
	if len(posted) >= f.opts.DailyLimit {
		return limitError(posted, f.opts.DailyLimit)
	}
	return writePosts(f.opts.DataDir, append(posted, now.Unix()))
}

// Cancel discards a pending draft. It reports whether one was discarded;
// false means there was nothing left to cancel, because the draft was
// already posted, had expired, or never existed. It waits for a commit in
// progress, so a "no" can never report success while a post goes out.
func (f *Filer) Cancel(token string) bool {
	f.postMu.Lock()
	defer f.postMu.Unlock()
	return f.discard(token)
}

func (f *Filer) discard(token string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.drafts[token]; !ok {
		return false
	}
	delete(f.drafts, token)
	for i, t := range f.order {
		if t == token {
			f.order = append(f.order[:i], f.order[i+1:]...)
			break
		}
	}
	return true
}

func (f *Filer) store(token string, p *pending) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p.expires = f.opts.Now().Add(draftTTL)
	if len(f.order) >= draftCap {
		delete(f.drafts, f.order[0])
		f.order = f.order[1:]
	}
	f.drafts[token] = p
	f.order = append(f.order, token)
}

func (f *Filer) lookup(r Report, token string) (*pending, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.drafts[token]
	if !ok || !p.expires.After(f.opts.Now()) || !sameReport(p.report, r) {
		return nil, errDraftInvalid
	}
	return p, nil
}

// sameReport compares two reports field by field, tools in order.
func sameReport(a, b Report) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

func (r Report) validate() error {
	switch r.Kind {
	case KindBug, KindAgentExperience, KindIdea:
	default:
		return fmt.Errorf("kind must be %q, %q or %q", KindBug, KindAgentExperience, KindIdea)
	}
	for _, field := range []struct {
		name, value string
		max         int
		required    bool
	}{
		{"title", r.Title, maxTitle, true},
		{"what_happened", r.WhatHappened, maxText, true},
		{"expected", r.Expected, maxText, true},
		{"error_text", r.ErrorText, maxErrorText, false},
	} {
		n := len([]rune(strings.TrimSpace(field.value)))
		if field.required && n == 0 {
			return fmt.Errorf("%s is required", field.name)
		}
		if n > field.max {
			return fmt.Errorf("%s is %d characters; the limit is %d", field.name, n, field.max)
		}
	}
	if len(r.Tools) > maxTools {
		return fmt.Errorf("tools lists %d names; the limit is %d", len(r.Tools), maxTools)
	}
	for _, t := range r.Tools {
		if !toolNamePattern.MatchString(t) {
			return errors.New("each entry in tools must be a tool name such as send_message")
		}
	}
	if r.CommentOn < 0 {
		return errors.New("comment_on must be an issue number")
	}
	return nil
}

// duplicates searches the repository's issues, open and closed, for the
// title's key words. A failed search is reported, not fatal: the user can
// still decide to file.
func (f *Filer) duplicates(ctx context.Context, token, title string) ([]Issue, string) {
	terms := searchTerms(title)
	if terms == "" {
		return nil, "the title has no words to search for duplicates with"
	}
	found, err := f.gh.search(ctx, token, terms)
	if err != nil {
		return nil, "duplicate check could not run: " + err.Error()
	}
	return found, ""
}

// stopWords are left out of the duplicate search: matching on them finds
// everything.
var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true, "not": true,
	"does": true, "doesn": true, "can": true, "cannot": true, "from": true, "that": true,
	"this": true, "into": true, "but": true, "are": true, "was": true, "has": true,
	"have": true, "should": true, "would": true, "tool": true, "tools": true,
	// The placeholders redact leaves behind.
	"jid": true, "email": true, "token": true, "path": true, "phone": true, "name": true,
}

// maxSearchTerms keeps the search loose enough to find something: GitHub
// requires every term to match.
const maxSearchTerms = 3

func searchTerms(title string) string {
	var terms []string
	seen := make(map[string]bool)
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_'
	})
	for _, w := range words {
		if len(w) < 3 || stopWords[w] || seen[w] {
			continue
		}
		seen[w] = true
		terms = append(terms, w)
		if len(terms) == maxSearchTerms {
			break
		}
	}
	return strings.Join(terms, " ")
}

// renderBody builds the issue body: the agent's redacted text, then the
// evidence this package adds itself.
func renderBody(red *redactor, r Report, version, transport, doctor string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kind:** %s", r.Kind)
	if len(r.Tools) > 0 {
		fmt.Fprintf(&b, " · **Tools:** `%s`", strings.Join(r.Tools, "`, `"))
	}
	b.WriteString("\n\n### What happened\n\n")
	b.WriteString(red.text(strings.TrimSpace(r.WhatHappened)))
	b.WriteString("\n\n### Expected\n\n")
	b.WriteString(red.text(strings.TrimSpace(r.Expected)))
	if e := strings.TrimSpace(r.ErrorText); e != "" {
		b.WriteString("\n\n### Error text\n\n")
		b.WriteString(fenced(red.text(e)))
	}
	b.WriteString("\n\n### Environment\n\n")
	fmt.Fprintf(&b, "- Version: %s\n", version)
	fmt.Fprintf(&b, "- OS/arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "- Transport: %s\n", transport)
	if d := strings.TrimSpace(doctor); d != "" {
		b.WriteString("- Doctor:\n\n")
		b.WriteString(fenced(red.text(d)))
		b.WriteString("\n")
	}
	b.WriteString("\n_Filed with the `agent_ex_feedback` tool; the user approved this exact text._\n")
	return b.String()
}

// fenced wraps s in a code fence longer than any backtick run inside it,
// so pasted text cannot close the fence early.
func fenced(s string) string {
	longest, run := 0, 0
	for _, c := range s {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "text\n" + s + "\n" + fence
}

// manualURL is where a user files d by hand: GitHub's new-issue form with
// the text prefilled, or the target issue for a comment.
func manualURL(d Draft) string {
	if d.Comment != nil {
		return d.Comment.URL
	}
	base := "https://github.com/" + Repo + "/issues/new"
	q := url.Values{}
	q.Set("title", d.Title)
	q.Set("body", d.Body)
	if u := base + "?" + q.Encode(); len(u) <= manualURLMax {
		return u
	}
	q.Del("body")
	return base + "?" + q.Encode()
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate draft token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
