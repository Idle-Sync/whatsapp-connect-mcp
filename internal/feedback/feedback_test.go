package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub stands in for GitHub's REST API, recording what was posted.
type fakeGitHub struct {
	t *testing.T

	mu       sync.Mutex
	created  []map[string]string
	comments map[string][]string
	auth     []string
	search   []Issue
	issues   map[string]Issue
	fail     int // status to answer every POST with, when non-zero
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, *httptest.Server) {
	g := &fakeGitHub{t: t, comments: map[string][]string{}, issues: map[string]Issue{}}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, srv
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.auth = append(g.auth, r.Header.Get("Authorization"))
	prefix := "/repos/" + Repo + "/issues"
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/search/issues":
		q := r.URL.Query().Get("q")
		if !strings.HasPrefix(q, "repo:"+Repo+" is:issue ") {
			g.t.Errorf("search query %q is not scoped to the repository's issues", q)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": g.search})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, prefix+"/"):
		is, ok := g.issues[strings.TrimPrefix(r.URL.Path, prefix+"/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(is)
	case r.Method == http.MethodPost && g.fail != 0:
		w.WriteHeader(g.fail)
	case r.Method == http.MethodPost && r.URL.Path == prefix:
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.created = append(g.created, in)
		n := 100 + len(g.created)
		_ = json.NewEncoder(w).Encode(Issue{Number: n, URL: fmt.Sprintf("https://github.com/%s/issues/%d", Repo, n)})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
		n := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"/"), "/comments")
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.comments[n] = append(g.comments[n], in["body"])
		_ = json.NewEncoder(w).Encode(map[string]string{"html_url": "https://github.com/" + Repo + "/issues/" + n + "#issuecomment-1"})
	default:
		g.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newTestFiler(t *testing.T, srv *httptest.Server, token func(context.Context) (string, error)) (*Filer, *clock, string) {
	t.Helper()
	dir := t.TempDir()
	c := &clock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	if token == nil {
		token = func(context.Context) (string, error) { return "test-token", nil }
	}
	f := New(Options{
		DataDir: dir, Version: "1.2.3", Transport: "stdio",
		Token: token, API: srv.URL, HTTP: srv.Client(), Now: c.Now,
	})
	return f, c, dir
}

func sampleReport() Report {
	return Report{
		Kind:         KindBug,
		Title:        "send_media rejects files in the outbox",
		WhatHappened: "Sending /home/someone/outbox/a.png to 15550001111@s.whatsapp.net for Ann Lee failed.",
		Expected:     "The file is sent.",
		Tools:        []string{"send_media"},
		ErrorText:    "media file not found or not readable",
	}
}

func TestDraftPostsNothingAndRedacts(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	f, _, _ := newTestFiler(t, srv, nil)

	d, err := f.Draft(context.Background(), sampleReport(), Local{Names: []string{"Ann Lee"}, Doctor: "7 ok, 1 warn, 0 fail"})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if len(gh.created) != 0 || len(gh.comments) != 0 {
		t.Fatal("Draft posted something")
	}
	if d.Token == "" || d.Manual != "" {
		t.Fatalf("Draft with a login should give a token, got token=%q manual=%q", d.Token, d.Manual)
	}
	if d.Title != "bug: send_media rejects files in the outbox" {
		t.Fatalf("title = %q", d.Title)
	}
	for _, leak := range []string{"/home/someone", "15550001111", "Ann Lee", "a.png"} {
		if strings.Contains(d.Body, leak) {
			t.Errorf("body leaks %q:\n%s", leak, d.Body)
		}
	}
	for _, want := range []string{"[path]", "[jid]", "[name]", "Version: 1.2.3", "Transport: stdio", "7 ok, 1 warn, 0 fail", "`send_media`", "media file not found"} {
		if !strings.Contains(d.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, d.Body)
		}
	}
	if d.Redacted != 3 {
		t.Errorf("Redacted = %d, want 3", d.Redacted)
	}
}

func TestCommitPostsExactlyTheDraftOnce(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	f, _, _ := newTestFiler(t, srv, nil)
	r := sampleReport()
	d, err := f.Draft(context.Background(), r, Local{})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}

	link, err := f.Commit(context.Background(), r, d.Token)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !strings.HasSuffix(link, "/issues/101") {
		t.Fatalf("link = %q", link)
	}
	if len(gh.created) != 1 || gh.created[0]["title"] != d.Title || gh.created[0]["body"] != d.Body {
		t.Fatalf("posted %+v, want exactly the draft", gh.created)
	}
	if _, ok := gh.created[0]["labels"]; ok {
		t.Fatal("feedback must not add labels")
	}
	if got := gh.auth[len(gh.auth)-1]; got != "Bearer test-token" {
		t.Fatalf("posted with Authorization %q", got)
	}

	if _, err := f.Commit(context.Background(), r, d.Token); err == nil {
		t.Fatal("a draft token was used twice")
	}
	if len(gh.created) != 1 {
		t.Fatal("second commit posted again")
	}
}

func TestCommitRefusesChangedReportExpiredOrCancelled(t *testing.T) {
	_, srv := newFakeGitHub(t)
	f, c, _ := newTestFiler(t, srv, nil)
	r := sampleReport()

	d, _ := f.Draft(context.Background(), r, Local{})
	changed := r
	changed.Expected = "Something else."
	if _, err := f.Commit(context.Background(), changed, d.Token); !errors.Is(err, errDraftInvalid) {
		t.Fatalf("changed report: err = %v, want errDraftInvalid", err)
	}
	reordered := r
	reordered.Tools = []string{"send_media", "doctor"}
	if _, err := f.Commit(context.Background(), reordered, d.Token); !errors.Is(err, errDraftInvalid) {
		t.Fatalf("changed tools: err = %v, want errDraftInvalid", err)
	}

	c.now = c.now.Add(draftTTL)
	if _, err := f.Commit(context.Background(), r, d.Token); !errors.Is(err, errDraftInvalid) {
		t.Fatalf("expired: err = %v, want errDraftInvalid", err)
	}

	d, _ = f.Draft(context.Background(), r, Local{})
	if !f.Cancel(d.Token) {
		t.Fatal("Cancel found no draft")
	}
	if _, err := f.Commit(context.Background(), r, d.Token); !errors.Is(err, errDraftInvalid) {
		t.Fatalf("cancelled: err = %v, want errDraftInvalid", err)
	}
	if f.Cancel(d.Token) {
		t.Fatal("Cancel twice reported a draft")
	}
}

func TestDailyLimitPersistsAndRollsOver(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	f, c, dir := newTestFiler(t, srv, nil)
	r := sampleReport()

	for i := range DefaultDailyLimit {
		d, err := f.Draft(context.Background(), r, Local{})
		if err != nil || d.Token == "" {
			t.Fatalf("draft %d: token=%q err=%v", i, d.Token, err)
		}
		if _, err := f.Commit(context.Background(), r, d.Token); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		c.now = c.now.Add(time.Hour)
	}

	// A fresh Filer over the same directory is a restarted serve.
	f2 := New(Options{DataDir: dir, Token: f.opts.Token, API: srv.URL, HTTP: srv.Client(), Now: c.Now})
	d, err := f2.Draft(context.Background(), r, Local{})
	if err != nil {
		t.Fatalf("Draft over the limit: %v", err)
	}
	if d.Token != "" || !strings.Contains(d.Manual, "limit reached") || d.ManualURL == "" {
		t.Fatalf("over the limit: token=%q manual=%q url=%q", d.Token, d.Manual, d.ManualURL)
	}

	// 24 hours after the first post, one slot frees up.
	c.now = time.Date(2026, 12, 2, 12, 0, 1, 0, time.UTC)
	d, err = f2.Draft(context.Background(), r, Local{})
	if err != nil || d.Token == "" {
		t.Fatalf("after the window: token=%q manual=%q err=%v", d.Token, d.Manual, err)
	}
	if _, err := f2.Commit(context.Background(), r, d.Token); err != nil {
		t.Fatalf("commit after the window: %v", err)
	}
	if len(gh.created) != DefaultDailyLimit+1 {
		t.Fatalf("created %d issues", len(gh.created))
	}

	info, err := os.Stat(filepath.Join(dir, logFileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("log mode %v, want 0600", info.Mode().Perm())
	}
}

// TestCommitChecksTheLimitAgain: drafts minted while under the limit must
// not all post once approved.
func TestCommitChecksTheLimitAgain(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	f, _, _ := newTestFiler(t, srv, nil)
	r := sampleReport()
	var tokens []string
	for range DefaultDailyLimit + 1 {
		d, _ := f.Draft(context.Background(), r, Local{})
		tokens = append(tokens, d.Token)
	}
	var refused int
	for _, tok := range tokens {
		if _, err := f.Commit(context.Background(), r, tok); err != nil {
			if !strings.Contains(err.Error(), "limit reached") {
				t.Fatalf("unexpected error %v", err)
			}
			refused++
		}
	}
	if refused != 1 || len(gh.created) != DefaultDailyLimit {
		t.Fatalf("refused %d, created %d", refused, len(gh.created))
	}
}

func TestCorruptLogKeepsTheLimit(t *testing.T) {
	_, srv := newFakeGitHub(t)
	f, _, dir := newTestFiler(t, srv, nil)
	if err := os.WriteFile(filepath.Join(dir, logFileName), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Draft(context.Background(), sampleReport(), Local{}); err == nil {
		t.Fatal("a corrupt log was read as no posts")
	}
}

func TestNoLoginGivesManualLink(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	gh.search = []Issue{{Number: 12, Title: "send_media fails", State: "closed", URL: "https://github.com/" + Repo + "/issues/12"}}
	f, _, _ := newTestFiler(t, srv, func(context.Context) (string, error) {
		return "", fmt.Errorf("%w: gh is not logged in", ErrNoCredentials)
	})

	d, err := f.Draft(context.Background(), sampleReport(), Local{})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if d.Token != "" || !strings.Contains(d.Manual, "not logged in") {
		t.Fatalf("token=%q manual=%q", d.Token, d.Manual)
	}
	if !strings.HasPrefix(d.ManualURL, "https://github.com/"+Repo+"/issues/new?") || !strings.Contains(d.ManualURL, "body=") {
		t.Fatalf("ManualURL = %q", d.ManualURL)
	}
	// The duplicate check still ran, anonymously.
	if len(d.Duplicates) != 1 || gh.auth[0] != "" {
		t.Fatalf("duplicates %v, auth %q", d.Duplicates, gh.auth)
	}
}

func TestOtherTokenErrorsFail(t *testing.T) {
	_, srv := newFakeGitHub(t)
	f, _, _ := newTestFiler(t, srv, func(context.Context) (string, error) { return "", errors.New("boom") })
	if _, err := f.Draft(context.Background(), sampleReport(), Local{}); err == nil {
		t.Fatal("want the token error")
	}
}

func TestManualURLDropsALongBody(t *testing.T) {
	d := Draft{Title: "bug: x", Body: strings.Repeat("a", manualURLMax)}
	u := manualURL(d)
	if strings.Contains(u, "body=") || !strings.Contains(u, "title=") {
		t.Fatalf("url = %q", u)
	}
}

func TestDuplicateSearchTerms(t *testing.T) {
	if got := searchTerms("The send_media tool fails with [path] for big files"); got != "send_media fails big" {
		t.Fatalf("terms = %q", got)
	}
	if got := searchTerms("it is on"); got != "" {
		t.Fatalf("terms = %q", got)
	}
}

func TestCommentOnExistingIssue(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	gh.issues["12"] = Issue{Number: 12, Title: "send_media fails", State: "open", URL: "https://github.com/" + Repo + "/issues/12"}
	f, _, _ := newTestFiler(t, srv, nil)
	r := sampleReport()
	r.CommentOn = 12

	d, err := f.Draft(context.Background(), r, Local{})
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if d.Comment == nil || d.Comment.Number != 12 || d.Title != "" || d.Duplicates != nil {
		t.Fatalf("draft = %+v", d)
	}
	if !strings.HasPrefix(d.Body, "**Also seen:** send_media rejects files") {
		t.Fatalf("body = %q", d.Body)
	}
	link, err := f.Commit(context.Background(), r, d.Token)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if len(gh.comments["12"]) != 1 || gh.comments["12"][0] != d.Body || len(gh.created) != 0 {
		t.Fatalf("comments %v created %v", gh.comments, gh.created)
	}
	if !strings.Contains(link, "#issuecomment-") {
		t.Fatalf("link = %q", link)
	}
}

func TestCommentOnRefusesMissingIssueAndPullRequest(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	gh.issues["7"] = Issue{Number: 7, PullRequest: &struct{}{}}
	f, _, _ := newTestFiler(t, srv, nil)
	for _, n := range []int{7, 99} {
		r := sampleReport()
		r.CommentOn = n
		if _, err := f.Draft(context.Background(), r, Local{}); err == nil {
			t.Errorf("comment_on %d: drafted, want an error", n)
		}
	}
}

// TestFailedPostConsumesTheDraftAndIsCounted: a failed request may still
// have posted, so the approval is used up and the attempt counts against
// the daily limit.
func TestFailedPostConsumesTheDraftAndIsCounted(t *testing.T) {
	gh, srv := newFakeGitHub(t)
	gh.fail = http.StatusUnauthorized
	f, c, dir := newTestFiler(t, srv, nil)
	r := sampleReport()
	d, _ := f.Draft(context.Background(), r, Local{})
	_, err := f.Commit(context.Background(), r, d.Token)
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.Commit(context.Background(), r, d.Token); !errors.Is(err, errDraftInvalid) {
		t.Fatalf("retry: err = %v, want errDraftInvalid", err)
	}
	posted, err := recentPosts(dir, c.now)
	if err != nil || len(posted) != 1 {
		t.Fatalf("recorded %v, %v; want the failed attempt counted", posted, err)
	}
}

func TestValidate(t *testing.T) {
	ok := sampleReport()
	for name, mutate := range map[string]func(*Report){
		"bad kind":      func(r *Report) { r.Kind = "feature" },
		"no title":      func(r *Report) { r.Title = "  " },
		"long title":    func(r *Report) { r.Title = strings.Repeat("x", maxTitle+1) },
		"no expected":   func(r *Report) { r.Expected = "" },
		"long text":     func(r *Report) { r.WhatHappened = strings.Repeat("x", maxText+1) },
		"long error":    func(r *Report) { r.ErrorText = strings.Repeat("x", maxErrorText+1) },
		"bad tool name": func(r *Report) { r.Tools = []string{"send_message; rm"} },
		"many tools":    func(r *Report) { r.Tools = make([]string, maxTools+1) },
		"negative":      func(r *Report) { r.CommentOn = -1 },
	} {
		r := ok
		mutate(&r)
		if err := r.validate(); err == nil {
			t.Errorf("%s: validated", name)
		}
	}
	if err := ok.validate(); err != nil {
		t.Fatalf("sample report: %v", err)
	}
}

func TestFencedSurvivesBackticks(t *testing.T) {
	got := fenced("a ``` b")
	if !strings.HasPrefix(got, "````text\n") || !strings.HasSuffix(got, "\n````") {
		t.Fatalf("got %q", got)
	}
}

func TestResolveTokenPrefersConfigured(t *testing.T) {
	tok, err := ResolveToken(context.Background(), "  configured  ")
	if err != nil || tok != "configured" {
		t.Fatalf("got %q, %v", tok, err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := ResolveToken(context.Background(), ""); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("no gh on PATH: err = %v, want ErrNoCredentials", err)
	}
}

// TestCountHoldsLimitAcrossFilers: two filers on one data directory, as
// two serve processes would be, never post more than the limit between
// them.
func TestCountHoldsLimitAcrossFilers(t *testing.T) {
	dir := t.TempDir()
	newFiler := func() *Filer {
		return New(Options{DataDir: dir, DailyLimit: 3, Now: time.Now})
	}
	filers := []*Filer{newFiler(), newFiler()}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if filers[i%2].count() == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 3 {
		t.Fatalf("%d posts counted, want 3", ok)
	}
}
