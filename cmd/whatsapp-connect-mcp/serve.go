package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/idle-sync/whatsapp-connect-mcp/internal/accounts"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/bridge"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/config"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/dashboard"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/doctor"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/feedback"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/gate"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/httpauth"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/instancelock"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/mcpserv"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/mediapath"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/schedule"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/sessiontrust"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/store"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/version"
	"github.com/idle-sync/whatsapp-connect-mcp/internal/watchdog"
)

// httpShutdownTimeout bounds how long runServe waits for in-flight HTTP
// requests to finish once a shutdown signal arrives.
const httpShutdownTimeout = 5 * time.Second

// runServe implements the "serve" subcommand: it opens the config, message
// store, and WhatsApp bridge, wires the send gate and MCP server, then runs
// the server over stdio (default) or streamable HTTP (--http addr) until
// SIGINT/SIGTERM arrives or an unrecoverable error occurs.
func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	httpAddr := fs.String("http", "", "serve streamable HTTP on this address instead of stdio "+
		"(bearer-token authenticated, loopback Host only — still bind 127.0.0.1)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dataDir, err := config.Dir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}

	// One serve per data directory, enforced before anything opens the
	// SQLite files: an MCP client reconnect can spawn a fresh process while
	// an orphaned one is still alive, and two servers double-attached to
	// the same session/message databases is a real observed failure mode.
	// The OS releases the lock on process exit, however the process dies,
	// so there is no stale-lock case.
	lock, err := instancelock.Acquire(dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	defer func() { _ = lock.Release() }()

	// Which account is paired decides where this run's messages, trust
	// list, readable chats, and pending schedules live. It is read from
	// session.db before anything opens, because the message store has to be
	// the right account's from the first write — see internal/accounts.
	ownJID, err := accounts.Current(dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	acct, err := prepareAccount(dataDir, ownJID, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	// Everything bound to the account reads its directory through this,
	// at the moment of use, so a pairing that names the account — the
	// first one, or another number after a logout — takes effect in the
	// running process: see the paired hook below.
	account := accounts.NewBinding(acct)

	cfg, err := config.LoadFor(dataDir, acct.Dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}

	st, err := store.Open(acct.Messages())
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	// The default outbox has to exist before the roots resolve, since
	// resolution canonicalises through the filesystem. Creating it here
	// rather than in mediapath keeps that package free of side effects, and
	// only ever creates this program's own directory — a root the user
	// configured themselves is theirs to create.
	if err := os.MkdirAll(config.DefaultMediaDir(dataDir), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "serve: create outbox directory: %v\n", err)
		return 1
	}
	mediaRoots, err := mediapath.New(cfg.MediaRoots)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}

	br, err := bridge.Open(ctx, dataDir, st, mediaRoots)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	defer func() { _ = br.Close() }()

	// No confirmed WhatsApp connection, no data. Every read — MCP tools,
	// dashboard, contact lookups behind a send — goes through st, and from
	// here on each one asks the bridge whether WhatsApp has confirmed this
	// device is still linked. Installed before any transport or listener
	// exists, so there is no window in which a stored message can be read
	// on the strength of a pairing WhatsApp may have revoked while this
	// machine was off. A logout, from the phone or from here, then deletes
	// the account's stored data outright.
	st.Guard(br.Ready)
	tidyStore(st, br, os.Stderr)

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: resolve home directory: %v\n", err)
		return 1
	}
	binaryPath, err := resolveBinaryPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}

	// Trust is answered live on every check, for both forms: the
	// persistent list is re-read from config.json (so `trust --add` and
	// `--remove` apply to a running serve without a restart — issue #11),
	// and session grants (trust --session) are read from their own file,
	// wiped here before the gate exists so nothing granted for a previous
	// process carries into this one. Both stay CLI-only: no MCP tool
	// writes either file.
	sess := sessiontrust.OpenAt(account.Dir)
	if err := sess.ClearAtStartup(); err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	trustReader := config.NewTrustReaderAt(dataDir, account.Dir)
	trusted := func(jid string) bool { return trustReader.Trusted(jid) || sess.Trusted(jid) }

	g := gate.New(br, trusted, cfg.RateBurst, cfg.RatePerSeconds, time.Now)

	// Scheduled sends. The schedule-time gate shares the trust predicate
	// with the live gate but delivers into the schedule store (that is
	// where the human's confirmation lands); the runner then fires due
	// entries through the LIVE gate's DeliverScheduled, which consumes the
	// same shared rate limiter as every other send. Schedules that came
	// due more than 15 minutes ago while serve was down are dropped, and
	// said so.
	schedStore, droppedSchedules, err := schedule.Load(acct.Dir, time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	for _, e := range droppedSchedules {
		fmt.Fprintf(os.Stderr, "serve: dropped schedule %s — its fire time passed while serve was not running\n", e.ID)
	}
	schedGate := gate.New(
		schedule.NewStoreDeliverer(schedStore, br.Validate, time.Now),
		trusted, cfg.RateBurst, cfg.RatePerSeconds, time.Now,
	)

	// A pairing names the account — the first one for a run that started
	// unpaired, the same number again after a logout, or another number —
	// and everything account-bound follows it here, in the running
	// process: the binding every reader consults, the schedule store's
	// file, and the message store's file. No restart: the link-time
	// history WhatsApp sends once, right after pairing, lands in the right
	// place. An error keeps ingest paused and reads locked (bridge.Ready)
	// until the hook succeeds at a later connect.
	br.OnPaired(func(own string) error {
		p, err := adoptAccount(dataDir, own, st, os.Stderr)
		if err != nil {
			return err
		}
		account.Set(p)
		dropped, err := schedStore.Rebind(p.Dir, time.Now())
		for _, e := range dropped {
			fmt.Fprintf(os.Stderr, "serve: dropped schedule %s — its fire time passed while this account was not being served\n", e.ID)
		}
		return err
	})

	// A logout, from the phone or from here, deletes the account's stored
	// data outright — and with it every pending draft and scheduled send,
	// whose previews name its contacts and quote its text, and whatever
	// the dashboard cached about the account. The dashboard is built
	// later, in the http branch, hence the pointer.
	var dash atomic.Pointer[dashboard.Handler]
	br.OnLoggedOut(func(own string) {
		g.ClearDrafts()
		schedGate.ClearDrafts()
		if err := schedStore.Clear(); err != nil {
			fmt.Fprintf(os.Stderr, "serve: clear scheduled sends after the logout: %v\n", err)
		}
		if d := dash.Load(); d != nil {
			d.ForgetAccount()
		}
		if err := wipeAccount(dataDir, own, st, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		}
		// Everything else account-bound parks on the pending directory
		// with the store, so nothing written from here on — a download, a
		// backup, a schedule — re-seeds the directory just wiped, and the
		// wiped account's trust list stops answering for whoever pairs
		// next.
		if p, err := accounts.For(dataDir, ""); err != nil {
			fmt.Fprintf(os.Stderr, "serve: park on the pending account after the logout: %v\n", err)
		} else {
			if err := sessiontrust.Open(p.Dir).ClearAtStartup(); err != nil {
				fmt.Fprintf(os.Stderr, "serve: %v\n", err)
			}
			account.Set(p)
			if _, err := schedStore.Rebind(p.Dir, time.Now()); err != nil {
				fmt.Fprintf(os.Stderr, "serve: %v\n", err)
			}
		}
	})
	runner := schedule.NewRunner(schedStore, func(ctx context.Context, d gate.Delivery) error {
		// A due send while nothing confirms the link — a reconnect in
		// progress, a logout under way — waits rather than failing and
		// being dropped; the runner retries shortly.
		if !br.Ready() {
			return schedule.ErrNotReady
		}
		_, err := g.DeliverScheduled(ctx, d)
		return err
	}, os.Stderr)
	go runner.Run(ctx)

	doc := mcpserv.DoctorEnv{
		DataDir: dataDir, Home: home, BinaryPath: binaryPath,
		NeedsPairing: br.NeedsPairing, LoggedIn: br.LoggedIn,
		LastEventAt: br.LastEventAt, OpenedAt: br.OpenedAt,
		IngestErrors: br.IngestErrors, LastDisconnect: br.LastDisconnect,
	}
	server := mcpserv.New(st, config.NewScopeReaderAt(dataDir, account.Dir), br, g, &mcpserv.Scheduler{Gate: schedGate, Store: schedStore}, account.Dir, doc,
		newFeedbackFiler(cfg, dataDir, *httpAddr))

	if *httpAddr != "" {
		token, created, err := httpauth.LoadOrCreateToken(dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "serve: %v\n", err)
			return 1
		}
		if created {
			// Printed once, only when freshly minted, so the operator can
			// copy it into their client. On later starts it lives in the
			// token file and is never logged.
			fmt.Fprintf(os.Stderr, "serve: generated HTTP bearer token: %s\n", token)
		}
		// The listener comes up BEFORE pairing so the dashboard's QR page
		// is reachable exactly when the user needs it. Reads stay locked
		// (store.ErrLocked) and live/send tools fail with the "no longer
		// paired" category error until the connect lands. The
		// connect is retried until it does land: a service started at
		// login routinely wins the race against the network, and a single
		// attempt would leave the process paired-but-offline for good.
		go func() {
			_ = retryConnect(ctx, func(ctx context.Context) error {
				return connectWhenPaired(ctx, br, os.Stderr)
			}, os.Stderr, connectRetryFirst, connectRetryCap)
		}()

		dashH := dashboard.New(dashboard.Deps{
			Ctx: ctx, Store: st, Bridge: br, Gate: g, Sched: schedStore,
			DataDir: dataDir, AccountDir: account.Dir, Token: token, Version: version.String(),
			Home: home, BinaryPath: binaryPath, HTTPURL: clientURL(*httpAddr),
			Doctor: func(dctx context.Context) []doctor.Finding {
				return doctor.Run(dctx, doctor.Env{
					DataDir: dataDir, AccountDir: account.Dir(), BinaryPath: binaryPath, Home: home, Store: st,
					NeedsPairing: br.NeedsPairing, LoggedIn: br.LoggedIn,
					LastEventAt: br.LastEventAt, OpenedAt: br.OpenedAt,
					IngestErrors: br.IngestErrors, LastDisconnect: br.LastDisconnect,
				})
			},
		})
		dash.Store(dashH)
		return runHTTP(ctx, server, dashH, *httpAddr, token, os.Stderr)
	}

	// stdio answers MCP straight away, paired or not. An unpaired server
	// that waited before answering left a client set up ahead of pairing
	// hanging at startup, and gave a directory scanner (which can never
	// scan a QR code) no tool list at all. If it starts unpaired, every
	// tool but doctor returns the pairing error until pairing lands; the
	// connect runs in the background and is retried, as in http mode.
	if br.NeedsPairing() {
		_, _ = fmt.Fprintln(os.Stderr, "serve: answering MCP now; tool calls return a pairing error until `whatsapp-connect-mcp setup` completes")
		mcpserv.RequirePairing(server, untilPaired(br.NeedsPairing))
	}
	go func() {
		_ = retryConnect(ctx, func(ctx context.Context) error {
			return connectWhenPaired(ctx, br, os.Stderr)
		}, os.Stderr, connectRetryFirst, connectRetryCap)
	}()
	return runStdio(ctx, server, os.Stderr)
}

// newFeedbackFiler builds what agent_ex_feedback files reports with, or
// returns nil when config.json turns the tool off. The daily-limit log
// sits in the machine's data directory, next to the setting, because the
// reports go out under one person's GitHub login, not a WhatsApp
// account's. The token is read from config.json on each use, as trust is,
// so setting or changing it needs no restart.
func newFeedbackFiler(cfg config.Config, dataDir, httpAddr string) *feedback.Filer {
	if cfg.FeedbackDisabled {
		return nil
	}
	transport := "stdio"
	if httpAddr != "" {
		transport = "http"
	}
	return feedback.New(feedback.Options{
		DataDir:   dataDir,
		Version:   version.String(),
		Transport: transport,
		Token: func(ctx context.Context) (string, error) {
			c, err := config.Load(dataDir)
			if err != nil {
				return "", err
			}
			return feedback.ResolveToken(ctx, c.FeedbackGitHubToken)
		},
	})
}

// untilPaired wraps needsPairing so it reports true only until the first
// time it reports false, then false for the rest of the process. The
// pairing guard is for a server that started before any pairing existed,
// when the store is empty and every answer would mislead. A later
// WhatsApp-side logout must not re-engage it: local history is still
// there and still readable, as it is over http.
func untilPaired(needsPairing func() bool) func() bool {
	var paired atomic.Bool
	return func() bool {
		if paired.Load() {
			return false
		}
		if needsPairing() {
			return true
		}
		paired.Store(true)
		return false
	}
}

// connectWhenPaired waits for a pairing if none exists (announcing the
// wait, so an operator watching the log knows why nothing is happening),
// refreshes the announced WhatsApp Web version best-effort, then connects.
// Both transports run it in the background, so MCP (and, over http, the
// dashboard's QR page) answers while unpaired.
func connectWhenPaired(ctx context.Context, br *bridge.Bridge, errOut io.Writer) error {
	if br.NeedsPairing() {
		_, _ = fmt.Fprintln(errOut, "not paired — run: whatsapp-connect-mcp setup")
		_, _ = fmt.Fprintln(errOut, "serve: waiting for pairing (re-checking every 15s) instead of exiting, so a service manager does not restart-loop")
		if err := br.WaitForPairing(ctx); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(errOut, "serve: pairing detected — starting")
	}
	if err := bridge.RefreshWAVersion(ctx); err != nil {
		_, _ = fmt.Fprintf(errOut, "serve: %v (continuing with the built-in version)\n", err)
	}
	return br.Connect(ctx)
}

// tidyStore folds what earlier versions stored under privacy LIDs into
// phone-number identities and drops the content-less stub rows they
// ingested — both keyed off the local session store, so this runs before
// any connect. Failures are reported and otherwise ignored: a store that
// cannot be tidied still serves.
func tidyStore(st *store.Store, br *bridge.Bridge, errOut io.Writer) {
	if msgs, chats, err := st.PruneStubMessages(); err != nil {
		_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
	} else if msgs > 0 || chats > 0 {
		_, _ = fmt.Fprintf(errOut, "serve: dropped %d empty stub message rows and %d LID chats left with nothing in them\n", msgs, chats)
	}
	if stats, err := br.FoldLIDs(); err != nil {
		_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
	} else if stats.Total() > 0 {
		_, _ = fmt.Fprintf(errOut, "serve: folded LID identities into phone numbers — %d chats, %d messages, %d contacts, %d calls\n",
			stats.Chats, stats.Messages, stats.Contacts, stats.Calls)
	}
}

// Backoff for the http transport's startup connect: first retry after
// connectRetryFirst, doubling per failure up to connectRetryCap, forever. A
// service manager starts serve at login, often before DNS answers, and
// whatsmeow only auto-reconnects a connection that once existed — so an
// initial connect that fails is never retried by anything else, and before
// this loop the only remedy was a manual restart.
const (
	connectRetryFirst = 5 * time.Second
	connectRetryCap   = time.Minute
)

// retryConnect calls connect until it succeeds or ctx is done, sleeping a
// doubling delay between attempts and reporting each failure on errOut
// along with the delay before the next try. Returns nil on success and
// ctx.Err() on cancellation — never a connect error, since every one of
// those is retried. connect's own errors are category-only (bridge.waErr)
// and don't wrap ctx.Err(), so cancellation is detected on ctx directly.
func retryConnect(ctx context.Context, connect func(context.Context) error, errOut io.Writer, minDelay, maxDelay time.Duration) error {
	delay := minDelay
	for {
		err := connect(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, _ = fmt.Fprintf(errOut, "serve: %v — retrying in %s (the server stays up and keeps answering MCP meanwhile; stored messages stay locked until the connection lands)\n", err, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, maxDelay)
	}
}

// runStdio runs server over stdio until ctx is cancelled, the client
// disconnects (stdin closes), or the parent process goes away. The last of
// these is the watchdog: a client that crashes without closing the pipe
// would otherwise leave this process orphaned, still holding the WhatsApp
// connection. Readiness is acknowledged on errOut (never stdout, which
// carries the MCP framing) so a hand-started serve is visibly alive.
func runStdio(ctx context.Context, server *mcp.Server, errOut io.Writer) int {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		if watchdog.WatchParent(runCtx, os.Getppid(), watchdog.DefaultInterval, os.Getppid) {
			// Parent gone: cancel runCtx so server.Run unblocks and we exit
			// like any other clean shutdown.
			cancel()
		}
	}()

	_, _ = fmt.Fprintln(errOut, "serve: ready on stdio")
	if err := server.Run(runCtx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
		return 1
	}
	return 0
}

// runHTTP serves server over streamable HTTP on addr until ctx is
// cancelled, then shuts the HTTP server down gracefully. dash mounts at
// /ui/ and /api/ (cookie- or bearer-authed, see internal/dashboard); every
// other path stays the MCP transport, requiring both the loopback Host and
// the bearer token as before, so injected client configs are unaffected.
// Startup is acknowledged on errOut once the port is held — a silent start
// is indistinguishable from a hang (issue #14). errOut is never stdout in
// production, keeping stdio-transport framing clean.
// browserToDashboard redirects an unauthenticated browser page request on
// the bare root to /ui/. The match is deliberately narrow — GET /, no
// Authorization header, Accept mentioning text/html — so no MCP client
// request shape can ever hit it.
func browserToDashboard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.Method == http.MethodGet &&
			r.Header.Get("Authorization") == "" &&
			strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/ui/", http.StatusFound)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientURL turns the --http listen address into the base URL an MCP
// client should dial. A wildcard or empty host ("" or ":2178", "0.0.0.0",
// "[::]") becomes loopback: the client runs on this same machine, and the
// address the server binds is not necessarily one it can connect to.
func clientURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func runHTTP(ctx context.Context, server *mcp.Server, dash http.Handler, addr, token string, errOut io.Writer) int {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)

	mux := http.NewServeMux()
	mux.Handle("/ui/", dash)
	mux.Handle("/api/", dash)
	// Every other path is the MCP transport, bearer-authed exactly as
	// before — injected client configs keep pointing at the root URL. The
	// one carve-out is a person's browser landing on the bare root: an
	// unauthenticated GET asking for HTML is not an MCP client, so it is
	// pointed at the dashboard instead of the transport's raw 401.
	mux.Handle("/", browserToDashboard(httpauth.Middleware(token, mcpHandler)))

	httpServer := &http.Server{
		Handler:           httpauth.HostGuard(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Bind before announcing anything: a bind failure (port already in
	// use) surfaces here, synchronously, instead of racing shutdown on
	// errCh — and "listening" is only ever printed while the port is
	// actually held. The bound address is announced rather than addr so
	// an ":0" request reports the real port.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(errOut, "serve: listening on http://%s (streamable HTTP, bearer-token auth) — Ctrl-C to stop\n", ln.Addr())
	_, _ = fmt.Fprintf(errOut, "serve: dashboard at http://%s/ui/ — run `whatsapp-connect-mcp dashboard` for a login link\n", ln.Addr())

	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.Serve(ln) }()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
			return 1
		}
		return 0
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_, _ = fmt.Fprintf(errOut, "serve: %v\n", err)
			return 1
		}
		return 0
	}
}
