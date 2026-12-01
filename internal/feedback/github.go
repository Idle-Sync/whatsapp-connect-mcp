package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Repo is the one repository this tool files on. It is a constant, not a
// setting: feedback about anything else is out of scope, and an agent
// that could choose the repository could file anywhere the user's login
// reaches.
const Repo = "Idle-Sync/whatsapp-connect-mcp"

// DefaultAPI is GitHub's REST API root.
const DefaultAPI = "https://api.github.com"

// githubTimeout bounds each GitHub request. Feedback is not on any path
// another tool waits on, so this can be generous next to doctor's 2s.
const githubTimeout = 10 * time.Second

// Issue is one GitHub issue as this package uses it. Title is written by
// whoever opened the issue: untrusted text.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	URL    string `json:"html_url"`
	// PullRequest is non-nil when the "issue" is a pull request, which
	// GitHub's issues API also returns.
	PullRequest *struct{} `json:"pull_request,omitempty"`
}

// ErrNoCredentials means there is no GitHub login to post with. The tool
// then hands the user the draft and a link to file it by hand.
var ErrNoCredentials = errors.New("no GitHub login")

// ResolveToken returns the GitHub token feedback posts with: configured
// (the feedback_github_token setting) when set, otherwise the one the
// GitHub CLI holds for the user's own login. It is resolved per call
// rather than once at startup, so `gh auth login` in another terminal
// takes effect without restarting serve.
//
// The error says why there is no token in words a user can act on, and
// wraps ErrNoCredentials; it never contains the token.
func ResolveToken(ctx context.Context, configured string) (string, error) {
	if t := strings.TrimSpace(configured); t != "" {
		return t, nil
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return "", fmt.Errorf("%w: the GitHub CLI (gh) is not installed and feedback_github_token is not set", ErrNoCredentials)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com").Output()
	token := strings.TrimSpace(string(out))
	if err != nil || token == "" {
		return "", fmt.Errorf("%w: gh is not logged in (run `gh auth login`) and feedback_github_token is not set", ErrNoCredentials)
	}
	return token, nil
}

// github is a minimal client for the four REST calls feedback makes. An
// empty token sends no Authorization header: searching and reading a
// public issue work anonymously, which is how the duplicate check still
// runs for a user with no login.
type github struct {
	api  string
	http *http.Client
}

func (g github) search(ctx context.Context, token, terms string) ([]Issue, error) {
	q := url.Values{}
	q.Set("q", "repo:"+Repo+" is:issue "+terms)
	q.Set("per_page", "5")
	var res struct {
		Items []Issue `json:"items"`
	}
	if err := g.do(ctx, token, http.MethodGet, "/search/issues?"+q.Encode(), nil, &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (g github) issue(ctx context.Context, token string, number int) (Issue, error) {
	var is Issue
	err := g.do(ctx, token, http.MethodGet, "/repos/"+Repo+"/issues/"+strconv.Itoa(number), nil, &is)
	return is, err
}

func (g github) create(ctx context.Context, token, title, body string) (string, error) {
	var is Issue
	err := g.do(ctx, token, http.MethodPost, "/repos/"+Repo+"/issues",
		map[string]string{"title": title, "body": body}, &is)
	return is.URL, err
}

func (g github) comment(ctx context.Context, token string, number int, body string) (string, error) {
	var c struct {
		URL string `json:"html_url"`
	}
	err := g.do(ctx, token, http.MethodPost, "/repos/"+Repo+"/issues/"+strconv.Itoa(number)+"/comments",
		map[string]string{"body": body}, &c)
	return c.URL, err
}

// statusError is a GitHub response outside 2xx. It carries the status
// only: GitHub's error bodies can echo request details back.
type statusError struct{ status int }

func (e statusError) Error() string {
	switch e.status {
	case http.StatusUnauthorized:
		return "GitHub rejected the login (401): the token is invalid or expired"
	case http.StatusForbidden:
		return "GitHub refused the request (403): the login lacks permission, or GitHub's rate limit was hit"
	case http.StatusNotFound:
		return "GitHub returned not found (404)"
	case http.StatusGone:
		return "GitHub returned gone (410): issues are disabled or the issue was deleted"
	}
	return fmt.Sprintf("GitHub returned HTTP %d", e.status)
}

func (g github) do(ctx context.Context, token, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()

	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode GitHub request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.api+path, body)
	if err != nil {
		return fmt.Errorf("build GitHub request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := g.http.Do(req)
	if err != nil {
		return errors.New("could not reach GitHub")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusError{status: resp.StatusCode}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return errors.New("GitHub sent a response this client could not read")
	}
	return nil
}
