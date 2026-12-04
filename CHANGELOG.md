# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.5.0] - 2026-12-04

### Breaking / Behaviour changes

- **No confirmed WhatsApp connection, no data.** Stored messages, chats,
  contacts, call history, media and backups are now locked — every MCP
  read tool (the live group and block-list tools included), the dashboard
  (its trust and readable-chat settings included), and the contact
  lookups behind a send answer "not connected to WhatsApp" — until
  WhatsApp confirms on a live
  connection that this device is still linked, and they lock again the
  moment that connection drops. Before, a server that started while the
  machine was offline, or that had been logged out from the phone while it
  was off, served everything it had stored on the strength of a pairing
  WhatsApp had already revoked. Locked reads say so plainly rather than
  returning an empty list, so an agent does not conclude there are no
  messages. Integrity checks (`doctor`) still run while locked.
  `agent_ex_feedback` still drafts while locked, but since it cannot read
  the names to redact then, the draft comes back only to be filed by hand,
  with no GitHub search and no way to post it from here.

- **Logging out deletes the account's stored data.** Whether the logout
  comes from the phone (Linked devices > Log out — noticed at once if the
  server is connected, or on its next connect if it was not), from the
  dashboard's Unlink button, or from the `logout` command, the account's
  message database, downloaded media and backup snapshots are deleted from
  this machine, and the rows whatsmeow's own logout leaves in the session
  store (privacy tokens naming each contact, the LID map) are emptied.
  Pending drafts and scheduled sends, session trust grants and the
  dashboard's cached contact photos are discarded with it; settings — the
  trust list and readable-chat allowlist — are kept for the next pairing.
  Re-pairing the same number therefore starts with an empty history; the
  phone sends the recent part
  back at link time and `fetch_older_messages` asks it for the rest.
  `poll_new_messages` cursors now carry the store's identity, so a cursor
  issued before the wipe is refused as stale afterwards (omit it to start
  from now) rather than answering "no new messages" against a store that
  numbers rows from one again; a cursor from before this version is
  refused once for the same reason, since it carries no identity to check.
  Reads lock the moment the logout is seen; the deletion itself runs in
  the background, and the `logout` command and Unlink wait up to a minute
  for it to finish. A backup or an attachment download still under way
  when the logout lands is discarded rather than kept, and the dashboard
  revalidates contact photos on every view, so the browser does not keep
  showing the old account's. If a pairing cannot be taken up (its files
  cannot be opened, say), the dashboard says so instead of blaming the
  connection.
  A pairing into a running server — the first one, or another number
  after a logout — now switches everything account-bound (media, backups,
  trust list, readable chats, scheduled sends, not only the message
  store) to that account's directory in the running process; before, a
  server that started unpaired kept some of those in the pending
  directory until a restart, where no logout would ever wipe them.

- **Keepalives: one miss is a blip, two are a lock.** whatsmeow keeps
  delivering on a socket that missed one ping, but a socket that died
  quietly (sleep, a dropped NAT flow) is only ever reported this way, so
  reads lock after two unanswered keepalives and unlock when one answers
  again or the connection is remade.

- **Scheduled sends that cannot go out for want of a connection are
  dropped 15 minutes after their time**, so a message scheduled for nine
  does not go out at three. One held back only by the rate limit is still
  sent, however late.

## [0.4.3] - 2026-12-04

### Fixed

- **Claude Desktop works with the http transport, and `doctor` stops
  calling its bridge broken.** Claude Desktop skips a config entry that
  has a url and no command, so `setup` and the dashboard now write an
  `npx mcp-remote` bridge to the shared server for it, with the bearer
  token in the entry's `env` rather than its arguments. `doctor` and the
  dashboard read such a bridge, hand-written ones included, as the http
  transport instead of a broken stdio entry, and report the url-only
  entry earlier versions wrote for Claude Desktop as broken: run `setup`
  again (or remove and add Claude Desktop in the dashboard) to replace it.
  The dashboard runs inside the background service, whose PATH may not
  reach `npx`; when it does not, run `setup` from a terminal instead.
- **`agent_ex_feedback` no longer blanks out "the", "and" or "whatsapp" as
  `[name]`.** A few words that are no one's name ("the", "and", "for",
  "with" and the like) are no longer taken out as a part of a contact's
  name, and the name of WhatsApp's own service account, "WhatsApp", is no
  longer redacted. Any other part of a contact's name is still taken out
  wherever it appears, so a contact saved as "Rahul Computer" still
  blanks "computer".

## [0.4.2] - 2026-12-02

### Changed

- **`agent_ex_feedback` drafts take the same time however long the report
  is.** Names are matched against one read of every chat and contact name
  in the readable-chat scope, instead of two database scans per word. A
  contact's push name and business name are now redacted too, not only
  the name shown for them. If the names cannot be read, the draft fails
  instead of going out with names unchecked.

### Fixed

- **The dashboard shows a business message's header image as a picture.**
  A template, interactive or buttons message with an image header showed
  only a download link. `/api/messages` now gives each media row's
  attachment kind as `media_kind`, and the page shows image headers inline,
  with the message text under them.

## [0.4.1] - 2026-12-02

### Added

- **`agent_ex_feedback`: agents can report problems with this server.**
  When a tool errors, a description misleads, or a tool is missing, an
  agent can file it as an issue on this repository from the user's own
  GitHub login, instead of the finding being lost in chat. It follows the
  send tools' draft-then-commit flow with no trusted shortcut: the first
  call posts nothing and returns the exact text and a `draft_token`, and
  only the re-issued call with that token posts it. It checks for existing
  issues first and offers a comment on a likely match instead. It adds the
  version, OS, transport and `doctor`'s findings itself, and replaces JIDs,
  phone numbers, emails, paths, tokens, and the names of chats and contacts
  it finds in the agent's text with placeholders. It posts with the GitHub
  CLI's login or `feedback_github_token` in `config.json`; without either
  it returns the draft and a prefilled link. At most 3 posts a day,
  counted across restarts. `"feedback_disabled": true` in `config.json`
  removes the tool, and `doctor` reports which of these states applies.
  Like `doctor`, it works before pairing.

### Fixed

- **Business messages are stored with their text.** Templates,
  interactive menus, button and list messages, and the replies to them
  (`interactive_response`, `button_reply`, `list_reply`) used to be stored
  as `other:<type>` with no text, so `list_messages` showed only an id and
  `search_messages` could not find them. Their title, body, footer, button
  labels with the link or number each leads to, list rows, and the option a
  reply picked are now kept as the message's text, under the kinds
  `template`, `interactive`, `buttons`, `list`, `interactive_response`,
  `button_reply` and `list_reply`. A header image, video or document is
  downloadable with `download_media`. Any message type still without a
  decoder keeps the readable text it carries instead of being stored empty.
  Only messages received from now on are decoded; ones already stored
  stay as they were.

## [0.4.0] - 2026-12-01

### Breaking / Behaviour changes

- **An unpaired stdio server now starts and answers tool calls with a
  pairing error instead of waiting.** `serve` over stdio used to sit
  silent until a pairing existed, so a client set up before pairing hung
  at startup and a directory scanner, which can never scan a QR code, got
  no tool list at all. It now answers `initialize` and `tools/list` right
  away. Every tool call except `doctor` returns "not paired, run
  `whatsapp-connect-mcp setup`" until pairing completes, and the tools
  then start working without a restart. This applies only to a server
  that started unpaired: after a WhatsApp-side logout later in the run,
  local reads keep working as before. The WhatsApp connect also moves
  into the background with the same retry `serve --http` already had, so
  a stdio server whose first connect fails stays up and retries instead of
  exiting. `serve --http` is unchanged.

### Added

- **Tool annotations on all 28 tools.** Each tool now declares MCP's
  `readOnlyHint`, `destructiveHint`, `idempotentHint` and `openWorldHint`,
  so a client can tell a local lookup from a call that reaches WhatsApp or
  removes something. A test pins the value for every tool.
- **Tool descriptions say which tool to use instead.** For example,
  `list_messages` points to `search_messages` for finding messages by text,
  and `send_message` to `send_media`, `send_voice_note`, `create_poll` and
  `schedule_send`.
- `glama.json`, naming the listing's maintainers on Glama.

### Fixed

- The README said 24 tools (14 read, 10 gated); the server has 28: 15 read
  tools and 13 send tools.
- `poll_new_messages`'s description repeated half a sentence and
  contradicted itself about what the first call returns. It now describes
  both ways to start (no cursor, or `tail: N`) once each.

## [0.3.9] - 2026-09-10

### Fixed

- **The readable-chat mode is now a standing choice, not a button that
  appears in one state only.** Removing the last allowed chat correctly
  left an empty allowlist — agents able to read nothing — but the way back
  to "every chat" was a plain button at the foot of an empty list, easy to
  miss at exactly the moment it mattered. Both modes are now always on
  screen with the current one marked, so leaving the empty state never
  depends on finding a control inside it, and the warning banner names the
  way out rather than only the problem.

## [0.3.8] - 2026-09-10

### Added

- **Limit which chats agents may read.** Connecting an MCP client used to
  hand it every chat on the account. `setup` now asks what connected
  agents should see — every chat, only your own self-chat, or nothing
  until you say so — and the choice is editable afterwards from the
  dashboard's clients tab or the new `scope` command
  (`--allow`/`--deny`/`--all`/`--list`).

  Once a limit is on, chat-addressed reads outside it are refused and say
  the chat is out of scope rather than pretending it does not exist, so a
  model stops asking instead of retrying. Questions asked across all chats
  — global search, `poll_new_messages`, call history, contact search —
  come back filtered; contact search included, because an agent that can
  still enumerate your address book leaks exactly what the limit exists to
  withhold. Enforcement wraps the store once rather than at each call
  site, so a read tool added later cannot forget it.

  The limit is one setting for the whole server, not one per client: every
  client authenticates with the same bearer token, so the server cannot
  tell them apart. Only you can change it — no MCP tool writes
  `config.json`, the same rule the trust list already follows. And an
  empty allowlist means *nothing* is readable rather than everything,
  which is why the mode is stored separately from the list; `check` names
  that state, since every read tool then returning empty looks exactly
  like a broken install. The dashboard is deliberately exempt: it is your
  own window onto your own messages.

- **A clients tab in the dashboard.** Every MCP client detected on this
  machine, whether it is installed, whether this server is added to it,
  and where its entry points — with one click to add or remove that entry.
  A config the doctor calls broken can now be fixed without dropping to a
  terminal. The broken flag repeats the doctor's own verdict rather than
  inventing a second opinion.

### Fixed

- **Pairing a second number no longer shows the first number's data.**
  Everything that belongs to a WhatsApp account — its messages, downloaded
  media, backups, trust list, readable-chat allowlist and pending
  scheduled sends — now lives under `accounts/<number>/`, and only the
  machine's own settings (rate limits, outbox roots, the HTTP token) stay
  shared. Switching numbers is clean in both directions: pair the first
  one back and its history and settings are exactly as they were.

  The worst case this closes was not the visible one. A pending scheduled
  send sat in a single shared file, so a message scheduled under one
  number would have fired from whichever number happened to be paired when
  its time came — a real message, to a real person, from an account they
  did not expect.

  Separation is by file rather than by a column every query has to
  remember: two accounts cannot see each other because their rows are not
  in the same database, including from code written long after this. The
  upgrade moves an existing install into the new shape by renaming files,
  never rewriting rows — deliberately, because adding an account column to
  the existing tables would mean rebuilding them, and that renumbers
  SQLite rowids, which here are both the full-text index's link to its
  content and the cursor `poll_new_messages` hands out. Renumbering them
  would have silently corrupted search results and made agents skip
  messages they never received.

### Changed

- **`trust` and `scope` take a name or a phone number, not just a JID.**
  Nobody knows their friend as `15551234567@s.whatsapp.net`, and the old
  failure mode was silent: a mistyped JID was accepted, stored, and simply
  never matched anything. Both now accept a contact or group name, a phone
  number in any of the shapes people paste, or a JID. A name matching
  several people is never guessed at — the CLI lists the matches and asks,
  the dashboard shows them as a chooser, and nothing is written until one
  is picked. The same goes for the dashboard's trust and readable-chat
  boxes.

## [0.3.7] - 2026-08-25

### Fixed

- Reactions now sit on the message they react to, as a small pill on the
  bubble's lower edge, instead of floating as their own `[reaction]`
  bubbles — the way the real app shows them. One pill per person (a newer
  reaction from the same person replaces their older one, and an un-react
  removes it), with a count when several people used the same emoji.
- Images opened from the chat pane now scale to fit the screen. The
  lightbox sized the image against a content-derived box, so a tall or
  large picture overflowed the viewport; it is now bounded to the viewport
  in both dimensions and always fits.

## [0.3.6] - 2026-08-25

### Fixed

- The chat pane now shows a chat's newest messages again. It paginated by
  database rowid (insertion order), which assumed rowid order matched time
  order — but a chat can hold a history-sync backfill whose rows were
  written long after the moments they record, and the LID fold in 0.3.4
  merged chats whose rows interleave in time. The result was an active
  chat opening on months-old backfilled messages instead of today's. The
  pane (initial load and in-place refresh) is now ordered by timestamp.
  No data was lost — only the view's ordering was wrong. The
  `poll_new_messages` MCP tool keeps its rowid cursor, which is correct
  for an agent reacting to newly *ingested* messages.

### Added

- Scroll up in a chat to load older messages — the pane fetches further
  back a page at a time and keeps your place as it grows, instead of only
  ever showing the newest ~50.
- An "↑ older" control in the chat header asks your paired phone for
  messages from before the oldest one stored — the way to pull a chat's
  history in from scratch, one page at a time. It requests your own
  history from your own phone (it messages nobody) and is rate-limited by
  two cooldowns — one per chat, one global — so a held button or a script
  can't turn into the burst of history requests that risks a number being
  flagged; a cooldown shows as a short "try again in Ns" note, not an
  error.

## [0.3.5] - 2026-08-25

### Added

- Message search in the dashboard now works the way a chat app's does:
  results arrive as you type (no button), listed in the chat list's
  place with the chat's name, who said it, a snippet with the matches
  highlighted, and when. Clicking a result opens that chat parked on the
  message — scrolled to it and ringed — with a "latest" control to return
  to the live tail. With a chat open, results can be narrowed to it.
- Pictures in the chat pane open full-size on click, brought forward over
  the blurred page; click outside, the close control, or Escape returns.

### Fixed

- The pair tab no longer shows the "Start pairing" button alongside the
  linked panel when this server is already paired (clicking it only ever
  produced "already paired").

## [0.3.4] - 2026-08-25

### Fixed

- One person is one chat again. WhatsApp increasingly addresses people by
  a privacy LID (`...@lid`) instead of their phone number, and the same
  contact could show up twice in the chat list — a phone-number chat with
  the history and a nameless LID chat with the newest messages — with the
  LID half reading as `user …12345`. Every LID the server can pair with a
  phone number (from the message itself, or from the pairing table
  WhatsApp syncs to the device) is now keyed on the phone number as it is
  stored: chats, senders, contacts, read receipts and calls alike. What was
  stored split by earlier versions is folded together on the next start,
  and again after every history sync, so pairings that arrive late still
  take effect. LIDs WhatsApp never pairs stay as they are.
- History-sync stubs — the status lines WhatsApp keeps in a chat with no
  message behind them — no longer become empty `[other]` rows, or the
  phantom LID chats made of nothing else. Existing ones are dropped on the
  next start.

## [0.3.3] - 2026-08-25

### Fixed

- `serve --http` no longer gives up after one failed connect at startup.
  A service started at login often beat the network to it: with DNS not
  yet answering, the single connect attempt failed, and since WhatsApp's
  auto-reconnect only covers a connection that once existed, the process
  sat paired-but-offline until someone restarted it — with the dashboard
  reading "connecting" the entire time. The startup connect is now
  retried with a doubling backoff (5s up to a minute) until it lands, each
  failure logged with the wait before the next attempt, and a failed
  attempt now reports `offline` rather than a permanent `connecting`.

## [0.3.2] - 2026-08-24

### Added

- Refresh buttons on the dashboard's chat screen: one fetches only the
  messages that arrived since the pane was loaded (appending them in
  place, following the scroll only if you were already at the bottom)
  and one reloads the chat list. No background polling — updates load
  on demand.
- Profile pictures in the dashboard's chat list, served through the
  server itself (the page still makes no external requests). Lookups are
  cached for a day — including the "no picture" answer — and live
  fetches are rate-capped, so rendering the list never turns into a
  burst of WhatsApp queries. The initial-letter avatar remains the
  fallback whenever no picture is available.
- Media in the dashboard's chat screen: images and stickers preview
  inline (lazily, so only what scrolls into view is fetched), and every
  other attachment gets a download link. Files are served from the same
  per-chat media directory `download_media` uses, so each file is
  fetched from WhatsApp at most once, however many times it is viewed.
  Content types are verified server-side: only raster images ever
  render inline, and everything else — including SVG and HTML — comes
  down as an opaque attachment, so WhatsApp-supplied content can never
  run script on the dashboard's origin.

## [0.3.1] - 2026-08-24

### Fixed

- The dashboard UI is no longer cached by the browser: after an upgrade,
  a previously opened dashboard could keep showing the old interface
  (e.g. the pairing controls while already paired) until a hard refresh.
  The Pair tab also renders the correct linked/unpaired panel instantly
  from the last known state, and "Paired." only announces a pairing you
  actually watched complete.

## [0.3.0] - 2026-08-24

The personal-robustness release: the server heals itself after a
WhatsApp-side logout, Windows gets service support, messages get a backup
command — and a local web dashboard arrives, with QR pairing in the
browser, WhatsApp-style chat browsing, trust/schedule/draft management,
and one-click unlink.

### Added

- New `logout` command and an Unlink button on the dashboard's Pair tab:
  both sign this device out on WhatsApp's servers (the phone stops listing
  it under Linked devices), keeping local messages and settings, and reset
  to unpaired so a new QR pairing can start immediately. `remove` remains
  the local-only variant that never contacts WhatsApp.
- Chats with no stored name now resolve a display name through the
  contacts table and lid mapping — in the dashboard, in `list_chats`/
  `get_chat`, and in send previews — and the dashboard falls back to a
  readable "+number" instead of a raw JID. Empty-bodied messages (system
  events, removed reactions) render as dim kind placeholders instead of
  blank bubbles, and a signed-out dashboard now says so in its header
  instead of freezing on the last live state.
- The dashboard now shows designed signed-out and not-found pages that say
  how to get back in (run `whatsapp-connect-mcp dashboard` for a fresh
  login link), unknown API paths answer with a JSON 404, and a browser
  opening the bare server address is redirected to the dashboard.
- The dashboard's chat window now looks and scrolls like WhatsApp Web's
  dark theme: independently scrolling chat list and message pane, message
  bubbles with in-bubble times, day dividers, and per-sender colors in
  groups. The whole dashboard adopts WhatsApp's dark palette, with
  loading skeletons and clearer action feedback throughout.
- New `backup` command: writes a consistent snapshot of the message
  database to `<data-dir>/backups/` (or `--dest`), safe to run while the
  server is up. Message history is the one thing re-pairing cannot
  recover.
- `service install|uninstall|restart` now works on Windows, using a Task
  Scheduler logon task. The server runs as a minimized console window;
  closing it stops the server. Creating the task may require an
  Administrator terminal.
- Connection-health diagnostics: dropped connections, keepalive timeouts,
  refused connects, temporary bans, and an outdated client now each print
  one clear line to the server log instead of passing silently.
- Failed writes of incoming events to the message store are now counted
  and reported (previously silent).
- `check` (and the doctor tool) gains an `ingest` finding that fails when
  incoming events are not reaching the message store, and the session
  finding now says when the server was logged out by WhatsApp mid-run.
- `status` now shows connection state, last event time, reconnect count,
  and ingest-failure count.
- A local web dashboard on the shared HTTP server: open it with the new
  `dashboard` command (prints a one-time login link). This first slice
  shows connection health, store counts, and doctor findings; pairing and
  management arrive in following changes. Localhost-only, protected by
  the same bearer token as the HTTP transport.
- QR pairing from the dashboard: when the session is unpaired, the Pair
  tab shows the QR code in the browser — no terminal needed, including
  re-pairing after a WhatsApp-side logout.
- Dashboard: read-only chat browsing and full-text search. Media messages
  show as placeholders; the dashboard never fetches media.
- Dashboard: trust-list management (applies to a running server
  immediately), scheduled-send list/cancel, and a one-click backup.
- Dashboard: pending send drafts can be reviewed, approved, or discarded.
  Approving delivers the exact content the agent drafted (rate-limited as
  always); a draft can be committed at most once no matter how the
  dashboard and the agent race.

### Changed

- `serve --http` now starts its listener before waiting for pairing, so
  the server is reachable while unpaired: store-backed read tools serve
  local data, and live/send tools report "no longer paired" until pairing
  completes. stdio serve still waits for pairing before starting.

### Fixed

- A WhatsApp-side logout no longer leaves a running server permanently
  broken: the server now says clearly that it was logged out, waits, and
  reconnects on its own as soon as the device is paired again — no restart
  needed. Tool calls while unpaired fail with "no longer paired — run
  setup" instead of a generic connection error.
- A session-store failure while waiting for pairing (at startup, or after
  a logout) is no longer mistaken for a clean shutdown: it now prints a
  diagnostic and exits non-zero at startup, so a service manager restarts
  the server, and after a logout it says the re-check failed instead of
  going silent.
- Dashboard: a failed pair start, trust change, schedule cancel, backup,
  or draft approve/discard now shows a message in that tab instead of
  failing silently.
- Dashboard: starting pairing only accepts POST, matching every other
  mutating dashboard route.

## [0.2.0] - 2026-08-19

The shared http server becomes a first-class way to run this: one command
installs it as a background service that survives reboots and updates, and
the doctor tells you precisely when you are behind.

### Added

- **`service install|uninstall|restart`** (#15). One command installs a
  background service for the shared http server — a launchd user agent
  on macOS, a systemd user unit on Linux — starts it, and keeps it
  across reboots; `restart` picks up an updated binary, `uninstall`
  removes it cleanly. The definition is rendered from the resolved
  binary path with an explicit PATH (node's directory included for npm
  installs), which kills the `env: node: No such file or directory`
  crash-loop launchd's minimal default PATH causes, and for npm
  installs the service execs the stable shim rather than the
  version-suffixed cached binary that changes on every update. The
  static templates under `packaging/` are gone — the subcommand is the
  single source of the unit content.

### Changed

- **The version check names the mismatch.** When a newer release exists,
  `check` and the `doctor` MCP tool now say which version is running and
  which is latest — instead of a bare "a newer version has been
  released" — and the fix line lists the actual update commands. The
  README gained an Updating section: every install method updates in
  place, and pairing, history, trust, and client configs are never
  touched by an update.

## [0.1.3] - 2026-08-19

### Fixed

- **npm publish from the release workflow works.** 0.1.2's `publish-npm`
  job failed: the npm-side trusted publisher connection was not yet
  saved, and the npm package's `repository.url` spelled the GitHub org
  in lowercase where trusted publishing's provenance check requires the
  exact `Idle-Sync` casing. 0.1.2 therefore never reached npm; this
  release is otherwise identical to it.

## [0.1.2] - 2026-08-19

### Added

- **npm distribution.** `npx whatsapp-connect-mcp setup` (or
  `npm install -g`) now works: the `whatsapp-connect-mcp` package on npm
  is a dependency-free installer that fetches the matching release
  binary on first run. 0.1.1 was published by hand; every release from
  here is published by the release workflow via npm trusted publishing
  (OIDC, no stored token), the same way the MCP Registry publish
  already works.

## [0.1.1] - 2026-08-19

Day-one polish from field reports of real agent-driven use: `serve` now
says when it is up, the http transport's second step is documented as an
actual step (with keep-alive units for Linux and macOS), trust-list edits
apply to a running server, and an unpaired `serve` waits instead of
crash-looping under a service manager.

### Added

- **Field-report round (#12).** From an evening of real agent-driven
  use:
  - `serve` no longer exits when unpaired: it waits idle (re-checking
    every 15s) so a service manager with `Restart=always` cannot
    crash-loop it, and pairing via `setup` is picked up without a
    restart. A sample systemd user unit ships in `packaging/systemd/`.
  - A server-side logout is now loud: whatsmeow deletes the device
    store the moment it happens (that is how a pairing silently
    vanishes), so the bridge reports the logout, its reason, and the
    re-pair instruction to stderr, along with stream-replaced
    conflicts (another process using the same session).
  - `fetch_older_messages` reports the previous request's fate on the
    next call: how many older messages actually arrived, or that
    nothing did.
  - `poll_new_messages` gained `tail: N` — the newest N messages
    immediately, plus a cursor to continue from.
  - `list_messages` renders row timestamps in the requested `tz`
    (still RFC 3339), not just UTC.
  - Voice notes, audio, and video notes carry `duration=Ns` in the row
    text; albums decode as kind `album`; the view-once re-encryption
    marker decodes as `view_once` with a readable-only-on-phone hint.

### Fixed

- **The http transport's second step is now an explicit step** (#13).
  Picking http in `setup` leaves clients pointed at a server nothing
  starts for them, but the README framed the whole product as one step
  and mentioned `serve --http` only mid-paragraph — so the first thing
  an http user saw was `ConnectionRefused`. The Install section now
  carries a "step 2: start the server" callout with the exact command,
  the headline says which path is one-step, and keeping the server
  alive is documented for both platforms: the existing systemd user
  unit is finally referenced, and a launchd agent for macOS ships in
  `packaging/launchd/` with install commands in its comments.

- **`serve` acknowledges a successful start** (#14). A start that went
  well printed nothing — with http especially, a blank terminal was
  indistinguishable from a hang, and people killed and re-ran a server
  that was fine. The HTTP listener now binds synchronously and only
  then announces `serve: listening on http://<addr>` (so the line is
  truthful, and a port-in-use error can no longer race the shutdown
  path and be swallowed); stdio prints `serve: ready on stdio`. Both
  lines go to stderr, so stdio framing on stdout is untouched.

- **`trust --add`/`--remove` apply to a running serve** (#11). The
  persistent trust list was read once at startup, so changing it
  required a restart — inconsistent with `trust --session`, which has
  always applied live. The gate now re-reads config.json's list on
  every send decision (the file is tiny and sends are rate-limited); a
  transiently broken file neither grants nor revokes — the last good
  read stays in force. Trust remains CLI-only: no MCP tool writes the
  file.

## [0.1.0] - 2026-08-18

whatsapp-connect-mcp is a WhatsApp MCP server shipped as a single static Go
binary: pair once via QR code, and any MCP client can read, search, and send
WhatsApp messages through it.

### Added

- **Scheduled sends.** `schedule_send` queues a text or media message
  for a future time (up to 30 days ahead, via `send_at` or
  `delay_minutes`), with `list_scheduled` and `cancel_scheduled`
  alongside. The send gate applies **at scheduling time**: an untrusted
  recipient gets the usual draft-then-confirm, with the fire time part
  of both the preview and the draft token, and the human's commit
  stores the schedule; a trusted recipient schedules on the first call.
  At fire time the delivery consumes the same shared rate limiter as
  every live send. Schedules persist across restarts in the data
  directory, but fire only while `serve` runs: one that came due while
  the server was down fires on the next start only if it is under 15
  minutes late, and is dropped (and reported) otherwise.
- **`poll_new_messages`: agents can wait for new messages.** A
  cursor-based long poll in the shape Telegram's `getUpdates` and
  Matrix's `/sync` converged on: the first call (no cursor) anchors a
  `next_cursor` at now; later calls return what arrived after it,
  oldest first, optionally scoped to one chat, with a fresh cursor —
  replaying a cursor can neither skip nor duplicate a message. With
  `timeout_seconds` (max 240) the call blocks until a matching message
  arrives, emitting MCP progress notifications so client idle timers
  keep resetting — in clients that background long tool calls this
  behaves like push. Own sends are excluded by default so an agent is
  never woken by its own messages; results carry the untrusted-data
  banner; the tool is read-only and reacting still goes through the
  send gate unchanged.
- **Mentions in message text resolve to names.** WhatsApp renders a
  mention into the body as `@<digits>` (a phone number or privacy LID
  local part). Message rows now rewrite standalone mention tokens
  through the same chain sender names use — LID contact, mapped phone
  contact, phone-JID contact, then the mapped phone digits — so
  `@99566015803422` reads as `@Bhassker Ghosh`. Unresolvable tokens,
  email addresses, and mid-word `@` are left untouched.
- **Reads wait out the reconnect catch-up window.** WhatsApp redelivers
  messages that arrived while the server was down during the first
  seconds after connecting. Store-backed reads (`list_messages`,
  `search_messages`, and the rest) now wait for that offline queue to
  finish draining — signalled by the protocol, bounded by a 15-second
  grace deadline — before answering, so a read right after a restart
  reflects what arrived during the downtime instead of a mirror that is
  knowably behind. In the steady state the check is two atomic loads;
  no read is ever delayed once the session is caught up.
- **Transport choice in `setup`.** The wizard now asks how MCP clients
  should connect: **stdio** (default — each client starts its own server;
  one client/session at a time, since one `serve` holds the data
  directory's lock) or **http** (one shared local server on a port of
  your choosing, default 2178). The http choice injects a
  `type: http` entry with the server URL and the bearer token from
  `.http-token` — minted by setup if needed, so the header and
  `serve --http` agree without hand-copying — and ends by printing the
  `serve --http` command, since no client starts the shared server for
  you. `doctor` validates http entries as configuration (a URL names no
  binary to check).
- **Single-instance guard.** `serve` takes an OS-level exclusive lock on
  the data directory (flock on Unix, LockFileEx on Windows) before opening
  anything, and refuses to start with a clear error while another serve
  holds it — an MCP client reconnect can no longer leave two servers
  double-attached to the same SQLite files. The OS releases the lock on
  process exit, however the process dies, so there is no stale-lock case.
- **Ingestion-liveness check in doctor.** The bridge records when the last
  WhatsApp event reached the ingestion pipeline, and `doctor` warns when a
  connected session has seen no events for over 30 minutes — the
  silent-stall state (socket healthy, pipeline dead, messages lost) that
  previously passed every check.
- **Session-scoped trust (`trust --session`).** A recipient the human
  elevates mid-session auto-commits for the life of the current `serve`
  process, then evaporates: `trust --session --add <jid>` takes effect
  immediately in the running server, is never written to `config.json`,
  and is wiped automatically on the next `serve` start. It cuts the
  draft-then-confirm round-trip for a thread the human is actively,
  repeatedly approving, while keeping every gate invariant: the grant is
  CLI-only (no MCP tool can make one), every send stays rate-limited, and
  block/unblock still draft on every call regardless of any trust.
- **Message kinds beyond the basics.** Contact cards, locations (with name
  and address as the row text), polls (question as text), poll votes,
  group invites, round video notes (downloadable like any video), calendar
  events, and protocol bookkeeping now decode as `contact`, `location`,
  `poll`, `poll_update`, `group_invite`, `video_note`, `event`, and
  `system` instead of collapsing to `other`. Disappearing-chat,
  view-once, and document-with-caption wrappers are peeled first, so the
  content inside reads as what it is — and its media downloads. Anything
  still unrecognized reports `other:<subtype>` (e.g. `other:buttons`)
  from the message's own type name, so a reader always knows what the
  item is.
- **LID senders resolve to real names.** Group messages often identify the
  sender only by a privacy LID (`…@lid`). Message events that carry both of
  the sender's addresses now teach the store the LID→phone pairing (a new
  `lid_map` table, migrated in place on first open), and message rows
  resolve a LID sender through it: the LID's own contact name if one is
  known, else the phone-number contact's name, else at least the phone JID
  — the raw LID is the last resort, not the default. The sender's push
  name is recorded against the phone-number identity too, so
  `search_contacts` can find them.
- **Batch media download.** `download_media` now takes exactly one of: a
  single `message_id` (unchanged), a `message_ids` batch (max 100 per
  call), or a time window — the same before/after/date/window/tz forms as
  `list_messages`, optionally narrowed by media `kind` — so "pull every
  attachment from yesterday" is one call instead of one per file. In a
  batch, a failure on one file is reported on its own line and the rest
  still download.
- **Outbound sends land in the local store.** A message sent through this
  server (text, media, voice note, reaction, poll) is recorded exactly as an
  inbound copy would be, so it appears in `list_messages`,
  `search_messages`, and `get_message_context` immediately — the outbound
  half of a conversation is no longer invisible to reads — and
  `download_media` works on your own sent attachments. whatsmeow does not
  echo this client's own sends back as events, so the send path records
  them itself, only after WhatsApp accepts the send.
- **Server-side time windows.** `list_messages` and `get_call_history`
  resolve human-shaped time bounds themselves: a named `window` (`today`,
  `yesterday`, `last_24h`, `last_7d`) or a whole `date` (YYYY-MM-DD),
  interpreted in an IANA `tz`, against the server's own clock — no client
  ever has to compute epoch seconds or do timezone arithmetic. Explicit
  `before`/`after` bounds accept Unix seconds, RFC 3339 timestamps, or bare
  dates. The IANA timezone database is embedded, so `tz` works on every OS
  including Windows.
- **Twenty-eight MCP tools.** Fifteen read-only — `list_chats`, `get_chat`,
  `list_messages`, `search_messages`, `get_message_context`,
  `search_contacts`, `get_last_interaction`, `list_group_participants`,
  `get_group_info`, `get_blocklist`, `get_call_history`, `download_media`,
  `fetch_older_messages`, `poll_new_messages`, `doctor` —
  plus eleven gated writes:
  `send_message`, `send_media`, `send_voice_note`, `send_reaction`,
  `edit_message`, `delete_message`, `create_poll`, `block_contact`,
  `unblock_contact`, `mark_read`, `schedule_send` — and two schedule
  management tools, `list_scheduled` and `cancel_scheduled`. Every WhatsApp-originated result (messages, names, captions,
  contacts) is wrapped in an explicit untrusted-data banner, so nothing
  arriving over WhatsApp can be mistaken for instructions to the model.
- **A server-enforced send gate.** Every outbound action goes through one
  path: an untrusted recipient gets a draft-then-confirm preview before
  anything sends; `whatsapp-connect-mcp trust --add <jid>` marks a recipient
  as trusted so its sends commit on the first call (a CLI-only switch — no
  MCP tool can grant trust); and every send, trusted or not, is rate-limited
  with a hard 5-second-per-send floor no configuration can lower.
- **`setup`**, an interactive wizard: QR pairing, then detection of
  installed MCP clients (Claude Desktop, Claude Code, Cursor, Windsurf,
  Cline) with a numbered multi-select of which ones to configure. Nothing
  is written to any client config until you explicitly confirm.
- **`doctor`** (as the `check` CLI subcommand and as an MCP tool):
  diagnostics for session pairing/connection state, message database
  integrity, injected client configs, data directory permissions, and
  whether a newer release is available — every finding sanitized, no JID,
  phone number, message content, or filesystem path in its output.
- **Management commands:** `status` (pairing state, row counts, injected
  clients), `clients [--remove]` (list or uninject client entries), `trust
  [--add|--remove|--list]`, `remove` (deletes the local session), and
  `reset` (`remove` plus stored messages, media, and settings) — `remove`
  and `reset` both require a typed `yes`.
- **A browser client identity.** The paired device announces itself as
  Chrome rather than whatsmeow's default OS string of `whatsmeow` with an
  unknown platform type, which is also what the phone shows under Linked
  Devices. This only changes what is announced at pairing time: an
  already-paired session keeps its original identity until re-paired, and
  the user agent placeholders and on-wire behaviour are unchanged.
- **A WhatsApp Web version refresh.** `serve` and `setup` look up the
  current WhatsApp Web client version before connecting and apply it across
  every field that carries one, so the reported version and the build hash
  derived from it track a real release rather than whichever was vendored at
  build time. Best-effort on a 2-second timeout: a failure is reported and
  ignored, and a stale version still connects.
- **`get_blocklist`, `block_contact`, `unblock_contact`.** Reading, adding
  to, and removing from the account's block list. Blocking and unblocking go
  through the send gate but always draft, on every call, regardless of the
  trust list: trusting a recipient authorises auto-sending messages to them,
  which must not silently authorise changing their block status. Reading a
  contact's presence is not included.
- **`create_poll`.** A gated send that posts a poll — a question and two or
  more options, single- or multiple-choice — through the same draft-then-commit
  path as every other send. Reading who voted is not included: poll votes
  arrive as separate encrypted update messages that would need their own
  decryption and tallying, a feature in its own right.
- **`edit_message` and `delete_message`.** Two more gated sends. `edit_message`
  replaces the text of a message you sent, within WhatsApp's edit window;
  `delete_message` deletes a message for everyone (your own always, someone
  else's only as a group admin). Both take the same draft-then-commit path
  as every other send, and WhatsApp enforces the window and admin rules,
  reporting a failure as a send error.
- **A parent-process watchdog.** The stdio server also exits when its
  parent process goes away, not only when stdin closes, so an MCP client
  that crashes without cleanly closing the pipe does not leave an orphaned
  server holding the WhatsApp connection open. Where the parent id never
  changes after a parent exits (Windows), the watch is a safe no-op and
  stdin-close remains the signal.
- **Authentication for `--http`.** The streamable-HTTP transport now
  requires a bearer token, generated on first use, persisted owner-only to
  `.http-token`, and printed once for the operator to copy. Every request
  must additionally be addressed to a loopback Host, which blocks a browser
  from reaching the server by rebinding DNS to a loopback address. The stdio
  transport, which speaks only to its parent process, is unaffected.
- **An outbound file allowlist.** `send_media` and `send_voice_note` may
  only read files inside configured directories, defaulting to a dedicated
  `outbox` under the data directory and widened with `media_roots` in
  `config.json`. The send gate authorises a recipient and says nothing about
  the file a send names, so without this a manipulated model could attach
  any readable file to a recipient the user had already trusted. Paths are
  resolved before being checked, so a symlink is judged by its target; a
  refusal happens before a draft is minted or a rate-limit token spent, and
  names no path.
- **`fetch_older_messages`.** Asks the phone for messages from before the
  oldest one already stored in a chat, widening how far back that chat can
  be read and searched without re-pairing. Anchored on the oldest stored
  message, so calling it repeatedly pages further back. It messages nobody —
  it requests the user's own history from their own phone — so no send gate
  applies. Results arrive asynchronously through the same ingest path as
  pair-time sync, so the tool reports only that the request was accepted.
- **`setup --full-history`.** Asks the phone for up to ten years of history
  at pair time instead of whatsmeow's default of "recent" only, which the
  phone typically answers with about three months. The phone still decides
  what it actually sends. Only meaningful while pairing, and `setup` says so
  explicitly rather than ignoring the flag on an already-paired install.
- **Distribution:** GitHub Releases for six OS/architecture combinations, a
  one-line install script for macOS/Linux (`curl | sh`) and Windows (`irm |
  iex`), an `npx whatsapp-connect-mcp` wrapper, a per-platform MCPB bundle,
  and MCP Registry metadata.

### Known limitations

- This relies on the unofficial WhatsApp Web protocol (via
  [whatsmeow](https://github.com/tulir/whatsmeow)), not an official WhatsApp
  Business API. Meta bans numbers it detects on this protocol, and such bans
  are widely reported as permanent. The send gate and rate limiter cut the
  behavioral half of that risk. They cannot touch the other half, which is
  that the session is distinguishable from an official client; announcing a
  browser identity (below) defeats the most trivial form of that check and
  no more. Read the README's "Ban risk" section before pairing a number you
  care about.
- Not for business automation. Support bots, outreach, and auto-responders
  are the use case most consistently reported to get numbers banned, and are
  what the official WhatsApp Business API exists for.
- History depth is phone-decided: like any WhatsApp Web client, how much
  chat history syncs here is controlled by the paired phone.
- `send_voice_note` requires Ogg Opus input; there is no transcoding.
- No outbound calling — call history is readable, placing a call is not.
- One paired WhatsApp number per install.
- `--http` mode authenticates with a bearer token and accepts only loopback
  Host headers, but still bind it to `127.0.0.1` unless you are putting your
  own access control in front of it.
