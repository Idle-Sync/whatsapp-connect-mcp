package doctor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/clients"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/config"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/feedback"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/version"
)

func openTestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatalf("store.Open() error: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// --- crash guard ---

func TestRunGuardedRecoversFromPanickingCheck(t *testing.T) {
	c := Check{
		Name: "boom",
		Run: func(context.Context, Env) Finding {
			panic("check bug")
		},
	}

	got := runGuarded(context.Background(), c, Env{})

	if got.Status != StatusFail {
		t.Fatalf("Status = %q, want %q", got.Status, StatusFail)
	}
	if got.Check != "boom" {
		t.Fatalf("Check = %q, want %q", got.Check, "boom")
	}
	if got.Detail == "" || got.Fix == "" {
		t.Fatalf("expected non-empty Detail and Fix, got %+v", got)
	}
}

func TestRunGuardedPassesThroughNormalResult(t *testing.T) {
	want := Finding{Check: "ok-check", Status: StatusOK, Detail: "fine"}
	c := Check{Name: "ok-check", Run: func(context.Context, Env) Finding { return want }}

	got := runGuarded(context.Background(), c, Env{})

	if got != want {
		t.Fatalf("runGuarded() = %+v, want %+v", got, want)
	}
}

// --- registry / Run ---

// offlineRegistry mirrors the production registry but swaps the live
// version check (real GitHub URL) for one pointed at a closed test server,
// and the feedback check's GitHub CLI lookup for one that finds no login,
// so tests that exercise the full check list never depend on network
// access or on the machine's own gh.
func offlineRegistry(t *testing.T) []Check {
	t.Helper()
	srv := httptest.NewServer(nil)
	client := srv.Client()
	url := srv.URL
	srv.Close() // closed before any request: fails fast, no network needed

	checks := registry()
	checks[len(checks)-1] = Check{Name: "version", Run: checkVersion(client, url)}
	for i, c := range checks {
		if c.Name == "feedback" {
			checks[i].Run = checkFeedback(func(context.Context, string) (string, error) {
				return "", feedback.ErrNoCredentials
			})
		}
	}
	return checks
}

func TestRunReturnsOneFindingPerRegisteredCheck(t *testing.T) {
	dir := t.TempDir()
	env := Env{DataDir: dir, BinaryPath: filepath.Join(dir, "bin"), Home: dir, Store: openTestStore(t, dir)}

	checks := offlineRegistry(t)
	findings := runWith(context.Background(), checks, env)

	if len(findings) != len(checks) {
		t.Fatalf("Run() returned %d findings, want %d (one per registered check)", len(findings), len(checks))
	}
	for i, f := range findings {
		if f.Check != checks[i].Name {
			t.Fatalf("finding[%d].Check = %q, want %q", i, f.Check, checks[i].Name)
		}
		if f.Status != StatusOK && f.Status != StatusWarn && f.Status != StatusFail {
			t.Fatalf("finding[%d].Status = %q, want one of ok/warn/fail", i, f.Status)
		}
	}
}

// --- session check ---

func TestCheckSession(t *testing.T) {
	trueFn := func() bool { return true }
	falseFn := func() bool { return false }

	tests := []struct {
		name         string
		needsPairing func() bool
		loggedIn     func() bool
		wantStatus   string
	}{
		// bridge.Open creates session.db on disk unconditionally (its
		// Upgrade path runs a PRAGMA immediately), whether or not pairing
		// ever completed, so NeedsPairing — not file presence — is the
		// signal that must drive this: a never-paired user still has a
		// session.db on disk.
		{name: "never paired", needsPairing: trueFn, loggedIn: falseFn, wantStatus: StatusFail},
		{name: "never paired, NeedsPairing nil defaults to unpaired", needsPairing: nil, loggedIn: trueFn, wantStatus: StatusFail},
		{name: "paired but not logged in", needsPairing: falseFn, loggedIn: falseFn, wantStatus: StatusWarn},
		{name: "paired but LoggedIn nil defaults to not connected", needsPairing: falseFn, loggedIn: nil, wantStatus: StatusWarn},
		{name: "paired and logged in", needsPairing: falseFn, loggedIn: trueFn, wantStatus: StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkSession(context.Background(), Env{NeedsPairing: tt.needsPairing, LoggedIn: tt.loggedIn})
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %q, want %q (finding: %+v)", got.Status, tt.wantStatus, got)
			}
		})
	}
}

// --- database check ---

func TestCheckDatabaseNilStoreFails(t *testing.T) {
	got := checkDatabase(context.Background(), Env{})
	if got.Status != StatusFail {
		t.Fatalf("Status = %q, want %q", got.Status, StatusFail)
	}
}

func TestCheckDatabasePassesOnFreshStore(t *testing.T) {
	dir := t.TempDir()
	got := checkDatabase(context.Background(), Env{Store: openTestStore(t, dir)})
	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q (finding: %+v)", got.Status, StatusOK, got)
	}
}

// --- clients check ---

func TestCheckClients(t *testing.T) {
	t.Run("nothing injected is ok", func(t *testing.T) {
		home := t.TempDir()
		got := checkClients(context.Background(), Env{Home: home, BinaryPath: filepath.Join(home, "bin")})
		if got.Status != StatusOK {
			t.Fatalf("Status = %q, want %q (finding: %+v)", got.Status, StatusOK, got)
		}
	})

	t.Run("injected client pointing at the running binary is ok", func(t *testing.T) {
		home := t.TempDir()
		binPath := filepath.Join(home, "whatsapp-connect-mcp")
		if err := os.WriteFile(binPath, []byte("x"), 0o600); err != nil {
			t.Fatalf("seed binary: %v", err)
		}
		cursor := findClient(t, clients.Detect(home), "Cursor")
		if err := os.MkdirAll(filepath.Dir(cursor.ConfigPath), 0o700); err != nil {
			t.Fatalf("seed client dir: %v", err)
		}
		if err := clients.Inject(cursor.ConfigPath, binPath); err != nil {
			t.Fatalf("Inject() error: %v", err)
		}

		got := checkClients(context.Background(), Env{Home: home, BinaryPath: binPath})
		if got.Status != StatusOK {
			t.Fatalf("Status = %q, want %q (finding: %+v)", got.Status, StatusOK, got)
		}
	})

	t.Run("injected client pointing at a missing binary fails and names the client, not the path", func(t *testing.T) {
		home := t.TempDir()
		missingBin := filepath.Join(home, "gone")
		cursor := findClient(t, clients.Detect(home), "Cursor")
		if err := os.MkdirAll(filepath.Dir(cursor.ConfigPath), 0o700); err != nil {
			t.Fatalf("seed client dir: %v", err)
		}
		if err := clients.Inject(cursor.ConfigPath, missingBin); err != nil {
			t.Fatalf("Inject() error: %v", err)
		}

		got := checkClients(context.Background(), Env{Home: home, BinaryPath: filepath.Join(home, "current-bin")})
		if got.Status != StatusFail {
			t.Fatalf("Status = %q, want %q (finding: %+v)", got.Status, StatusFail, got)
		}
		if !strings.Contains(got.Detail, "Cursor") {
			t.Fatalf("Detail = %q, want it to name Cursor", got.Detail)
		}
		if strings.Contains(got.Detail, home) || strings.Contains(got.Fix, home) {
			t.Fatalf("finding leaks the home directory path: %+v", got)
		}
	})
}

func findClient(t *testing.T, cs []clients.Client, name string) clients.Client {
	t.Helper()
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("client %q not found", name)
	return clients.Client{}
}

// --- permissions check ---

func TestCheckPermissionsSkipsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only behavior")
	}
	got := checkPermissions(context.Background(), Env{DataDir: t.TempDir()})
	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q on windows", got.Status, StatusOK)
	}
}

func TestCheckPermissionsFlagsWorldReadableDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-only check")
	}
	dir := t.TempDir()
	// World-readable is exactly the condition under test; 0705 must stay
	// world-readable for this test to mean anything.
	if err := os.Chmod(dir, 0o705); err != nil { // #nosec G302 -- deliberately permissive: this is the fixture for the "too open" case
		t.Fatalf("chmod: %v", err)
	}
	got := checkPermissions(context.Background(), Env{DataDir: dir})
	if got.Status != StatusFail {
		t.Fatalf("Status = %q, want %q for a world-readable directory", got.Status, StatusFail)
	}
}

func TestCheckPermissionsPassesForPrivateDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-only check")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- 0700 (owner rwx, no group/other) is the private mode this check verifies, not an overly permissive one
		t.Fatalf("chmod: %v", err)
	}
	got := checkPermissions(context.Background(), Env{DataDir: dir})
	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q for a private directory", got.Status, StatusOK)
	}
}

// --- version check ---

func TestCheckVersionUnreachableServerIsOK(t *testing.T) {
	srv := httptest.NewServer(nil)
	client := srv.Client()
	url := srv.URL
	srv.Close() // closed before the request: connection refused, not a timeout

	run := checkVersion(client, url)
	got := run(context.Background(), Env{})

	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q for an unreachable server", got.Status, StatusOK)
	}
	if got.Detail == "" {
		t.Fatal("expected a non-empty Detail explaining the check could not run")
	}
}

func TestCheckVersionNon200IsOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	run := checkVersion(srv.Client(), srv.URL)
	got := run(context.Background(), Env{})

	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q for a non-200 response", got.Status, StatusOK)
	}
}

func TestCheckVersionMismatchWarnsNamingBothVersions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
	}))
	defer srv.Close()

	old := version.Version
	version.Version = "1.2.3"
	t.Cleanup(func() { version.Version = old })

	run := checkVersion(srv.Client(), srv.URL)
	got := run(context.Background(), Env{})

	if got.Status != StatusWarn {
		t.Fatalf("Status = %q, want %q for an outdated build (finding: %+v)", got.Status, StatusWarn, got)
	}
	// The whole point of the warning is the mismatch itself: an agent or
	// user reading the finding must see which version is running and which
	// is available, not just "a newer version exists".
	if !strings.Contains(got.Detail, "1.2.3") || !strings.Contains(got.Detail, "9.9.9") {
		t.Fatalf("Detail = %q, want it to name both the running and latest versions", got.Detail)
	}
	if !strings.Contains(got.Fix, "Updating") {
		t.Fatalf("Fix = %q, want it to point at the README's Updating section", got.Fix)
	}
}

func TestCheckVersionMatchIsOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.3"}`))
	}))
	defer srv.Close()

	old := version.Version
	version.Version = "1.2.3"
	t.Cleanup(func() { version.Version = old })

	run := checkVersion(srv.Client(), srv.URL)
	got := run(context.Background(), Env{})

	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q when running the latest release (finding: %+v)", got.Status, StatusOK, got)
	}
}

// --- sanitization ---

var (
	jidPattern     = regexp.MustCompile(`\d{5,}@(s\.whatsapp\.net|g\.us)`)
	phonePattern   = regexp.MustCompile(`\+?\d{7,}`)
	dsnPattern     = regexp.MustCompile(`(?i)file:.*\.db|_pragma=|sqlite://`)
	messageContent = "the secret plan is at midnight"
)

func TestFindingsAreSanitized(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(home, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("seed data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "session.db"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed session.db: %v", err)
	}

	st := openTestStore(t, dataDir)
	seedSensitiveData(t, st)

	binPath := filepath.Join(home, "whatsapp-connect-mcp")
	env := Env{
		DataDir:      dataDir,
		BinaryPath:   binPath,
		Home:         home,
		Store:        st,
		NeedsPairing: func() bool { return false },
		LoggedIn:     func() bool { return false },
	}

	for _, f := range runWith(context.Background(), offlineRegistry(t), env) {
		for _, field := range []string{f.Detail, f.Fix} {
			if field == "" {
				continue
			}
			if jidPattern.MatchString(field) {
				t.Errorf("check %q leaked a JID: %q", f.Check, field)
			}
			if phonePattern.MatchString(field) {
				t.Errorf("check %q leaked a phone number: %q", f.Check, field)
			}
			if dsnPattern.MatchString(field) {
				t.Errorf("check %q leaked a DSN-like string: %q", f.Check, field)
			}
			if strings.Contains(field, home) {
				t.Errorf("check %q leaked the home directory prefix: %q", f.Check, field)
			}
			if strings.Contains(field, messageContent) {
				t.Errorf("check %q leaked message content: %q", f.Check, field)
			}
		}
	}
}

func seedSensitiveData(t *testing.T, st *store.Store) {
	t.Helper()
	const chatJID = "15551234567@s.whatsapp.net"
	if err := st.UpsertChat(chatJID, "Alice", false, 1700000000); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	if err := st.UpsertContact(chatJID, "+15551234567", "Alice", "Alice Example", ""); err != nil {
		t.Fatalf("seed contact: %v", err)
	}
	msg := store.Message{
		ChatJID: chatJID, ID: "msg1", SenderJID: chatJID,
		TS: 1700000000, Kind: "text", Text: messageContent,
	}
	if err := st.UpsertMessage(msg); err != nil {
		t.Fatalf("seed message: %v", err)
	}
}

// --- Render ---

func TestRenderProducesOneLinePerFinding(t *testing.T) {
	findings := []Finding{
		{Check: "session", Status: StatusOK, Detail: "connected"},
		{Check: "clients", Status: StatusFail, Detail: "broken client config: Cursor", Fix: "run setup"},
	}
	out := Render(findings)
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		t.Fatalf("Render() produced %d lines, want 2: %q", len(lines), out)
	}
	for _, want := range []string{"session", "connected", "clients", "Cursor", "run setup"} {
		if !strings.Contains(out, want) {
			t.Fatalf("Render() output missing %q: %q", want, out)
		}
	}
}

// checkEventFlow is the ingestion-liveness check: a connected socket with
// no events flowing is exactly the silent-stall state doctor previously
// blessed as healthy.
func TestCheckEventFlow(t *testing.T) {
	now := time.Now()
	at := func(t time.Time) func() time.Time { return func() time.Time { return t } }
	trueFn := func() bool { return true }
	falseFn := func() bool { return false }

	tests := []struct {
		name        string
		loggedIn    func() bool
		lastEventAt func() time.Time
		openedAt    func() time.Time
		wantStatus  string
	}{
		{name: "not connected", loggedIn: falseFn, lastEventAt: at(time.Time{}), openedAt: at(now), wantStatus: StatusOK},
		{name: "signals unavailable", loggedIn: trueFn, lastEventAt: nil, openedAt: nil, wantStatus: StatusOK},
		{name: "recent event", loggedIn: trueFn, lastEventAt: at(now.Add(-time.Minute)), openedAt: at(now.Add(-2 * time.Hour)), wantStatus: StatusOK},
		{name: "stalled: no events for 45m", loggedIn: trueFn, lastEventAt: at(now.Add(-45 * time.Minute)), openedAt: at(now.Add(-2 * time.Hour)), wantStatus: StatusWarn},
		{name: "fresh start, no events yet", loggedIn: trueFn, lastEventAt: at(time.Time{}), openedAt: at(now.Add(-5 * time.Minute)), wantStatus: StatusOK},
		{name: "no events ever despite hours connected", loggedIn: trueFn, lastEventAt: at(time.Time{}), openedAt: at(now.Add(-2 * time.Hour)), wantStatus: StatusWarn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := Env{
				NeedsPairing: falseFn,
				LoggedIn:     tt.loggedIn,
				LastEventAt:  tt.lastEventAt,
				OpenedAt:     tt.openedAt,
			}
			f := checkEventFlow(context.Background(), env)
			if f.Status != tt.wantStatus {
				t.Fatalf("checkEventFlow(%s) status = %q (detail %q), want %q", tt.name, f.Status, f.Detail, tt.wantStatus)
			}
			if tt.wantStatus == StatusWarn && f.Fix == "" {
				t.Fatalf("a stall warning must carry a fix suggestion, got none (detail %q)", f.Detail)
			}
		})
	}
}

// --- ingest check ---

func TestCheckIngest(t *testing.T) {
	cases := []struct {
		name       string
		errs       func() uint64
		wantStatus string
	}{
		{"not observable", nil, StatusOK},
		{"clean", func() uint64 { return 0 }, StatusOK},
		{"failing", func() uint64 { return 7 }, StatusFail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := checkIngest(context.Background(), Env{IngestErrors: tc.errs})
			if f.Status != tc.wantStatus {
				t.Fatalf("status = %s, want %s (finding: %+v)", f.Status, tc.wantStatus, f)
			}
			if tc.wantStatus == StatusFail && !strings.Contains(f.Detail, "7") {
				t.Fatalf("fail detail should carry the count, got %q", f.Detail)
			}
		})
	}
}

func TestCheckSessionNamesMidRunLogout(t *testing.T) {
	env := Env{
		NeedsPairing:   func() bool { return true },
		LastDisconnect: func() string { return "logged_out" },
	}
	f := checkSession(context.Background(), env)
	if f.Status != StatusFail || !strings.Contains(f.Detail, "logged this install out") {
		t.Fatalf("finding = %+v, want fail naming the mid-run logout", f)
	}
}

// An http-transport entry names no binary at all — it points at a shared
// server URL — so the binary-path validation must not flag it as broken.
func TestCheckClientsAcceptsHTTPEntry(t *testing.T) {
	home := t.TempDir()
	cursor := findClient(t, clients.Detect(home), "Cursor")
	if err := os.MkdirAll(filepath.Dir(cursor.ConfigPath), 0o700); err != nil {
		t.Fatalf("seed client dir: %v", err)
	}
	if err := clients.InjectHTTP(cursor.ConfigPath, "http://127.0.0.1:2178", "tok"); err != nil {
		t.Fatalf("InjectHTTP() error: %v", err)
	}

	got := checkClients(context.Background(), Env{Home: home, BinaryPath: filepath.Join(home, "bin")})
	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q for an http entry (finding: %+v)", got.Status, StatusOK, got)
	}
}

// A hand-written bridge, token inline, is the http transport too.
func TestCheckClientsAcceptsMCPRemoteBridge(t *testing.T) {
	home := t.TempDir()
	desktop := findClient(t, clients.Detect(home), "Claude Desktop")
	if err := os.MkdirAll(filepath.Dir(desktop.ConfigPath), 0o700); err != nil {
		t.Fatalf("seed client dir: %v", err)
	}
	seed := `{"mcpServers":{"whatsapp":{"command":"/opt/homebrew/bin/npx","args":["-y","mcp-remote@latest","http://127.0.0.1:2178","--transport","http-only","--header","Authorization: Bearer tok"]}}}`
	if err := os.WriteFile(desktop.ConfigPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	got := checkClients(context.Background(), Env{Home: home, BinaryPath: filepath.Join(home, "bin")})
	if got.Status != StatusOK {
		t.Fatalf("Status = %q, want %q for an mcp-remote bridge (finding: %+v)", got.Status, StatusOK, got)
	}
}

// Claude Desktop skips the url-only entry setup wrote before it learned
// the bridge, so doctor must send the user back to setup.
func TestCheckClientsFailsURLOnlyClaudeDesktopEntry(t *testing.T) {
	home := t.TempDir()
	desktop := findClient(t, clients.Detect(home), "Claude Desktop")
	if err := os.MkdirAll(filepath.Dir(desktop.ConfigPath), 0o700); err != nil {
		t.Fatalf("seed client dir: %v", err)
	}
	seed := `{"mcpServers":{"whatsapp":{"type":"http","url":"http://127.0.0.1:2178","headers":{"Authorization":"Bearer tok"}}}}`
	if err := os.WriteFile(desktop.ConfigPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	got := checkClients(context.Background(), Env{Home: home, BinaryPath: filepath.Join(home, "bin")})
	if got.Status != StatusFail || !strings.Contains(got.Detail, "Claude Desktop") {
		t.Fatalf("finding = %+v, want fail naming Claude Desktop", got)
	}
}

// --- feedback check ---

func TestCheckFeedback(t *testing.T) {
	noLogin := func(context.Context, string) (string, error) {
		return "", feedback.ErrNoCredentials
	}
	login := func(_ context.Context, configured string) (string, error) {
		if configured != "" {
			return configured, nil
		}
		return "gh-secret", nil
	}
	tests := []struct {
		name    string
		cfg     config.Config
		resolve func(context.Context, string) (string, error)
		want    string
	}{
		{"off", config.Config{FeedbackDisabled: true}, login, "turned off"},
		{"no login", config.Config{}, noLogin, "drafts only"},
		{"gh login", config.Config{}, login, "your gh login"},
		{"configured token", config.Config{FeedbackGitHubToken: "cfg-secret"}, login, "feedback_github_token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := config.Save(dir, tt.cfg); err != nil {
				t.Fatal(err)
			}
			f := checkFeedback(tt.resolve)(context.Background(), Env{DataDir: dir})
			if f.Check != "feedback" || f.Status != StatusOK || !strings.Contains(f.Detail, tt.want) {
				t.Fatalf("finding = %+v, want ok mentioning %q", f, tt.want)
			}
			if strings.Contains(f.Detail+f.Fix, "secret") {
				t.Fatalf("finding leaks the token: %+v", f)
			}
		})
	}
}
