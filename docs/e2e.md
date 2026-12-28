# End-to-end tests

`internal/e2e` runs ccdash the way a machine runs it, with no real Claude Code:

- the **real `ccdash` binary** as the collector (`ccdash server`), with the hooks
  `ccdash install-hooks` writes (`hook.sh` for the fire-and-forget events, the
  blocking HTTP hook for PermissionRequest);
- **`fakecodex`** (`internal/e2e/fakecodex`) installed as `codex`: records, hooks, dialogs and MCP in Codex 0.179.0's shape (steps `@say`, `@perm <command>`, `@mcp`, `@dialog`). In its dialogs Enter accepts, as in Codex, and an Enter within 200 ms of typed (not pasted) characters is a new line that leaves the draft in the composer, as Codex takes such a burst for a paste.
- **`fakeclaude`** (`internal/e2e/fakeclaude`) installed as `claude` on `PATH`, so the
  collector's PTY spawns (`$SHELL -i -c claude …`) start it. It writes
  `~/.claude/sessions/<pid>.json` and the transcript, runs the hooks from
  `~/.claude/settings.json` the way Claude Code does, obeys a PermissionRequest
  decision, draws its dialogs on the terminal, reads typed input, and calls ccdash's
  MCP tools by running `ccdash mcp` as its child (so the caller lookup by parent PID
  is the real one);
- for hub flows, a real **`ccdash hub serve --no-auth`** on loopback with the
  collector joined (`ccdash hub join`), so requests go hub → tunnel → collector.

- for the TUI, the real **`ccdash` TUI in a pseudo terminal** (`s.openTUI()` in
  `tui_test.go`): its output goes through the same vt emulator the collector uses for
  hosted claudes, so a test reads the screen as text (`tui.see(...)`) and types keys
  (`tui.press(...)`, `tui.selectRow(title)`);
- for the portal, **Playwright** (`e2e/web`): `TestWebPortal` puts sessions into the
  states the portal handles (a held approval, a question on claude's screen, a plain
  chat), then runs `npx playwright test` there against the hub with the ids in
  `CCDASH_*` variables, and checks the collector side afterwards. The sign-in spec
  gets a second hub with a logged-out machine of its own (`CCDASH_LOGIN_HUB` /
  `CCDASH_LOGIN_DEV`), since signing in changes the machine for every spec. It needs `npm ci`
  and `npx playwright install chromium` in `e2e/web`; without them it is skipped
  locally and fails in CI (`CCDASH_E2E_WEB=1`, the `e2e-web` job).

- for the Android app (ccdash-android), **`TestServeStack`**: with
  `CCDASH_E2E_SERVE=<file>` it stands a hub + collector + fakeclaude up, writes
  `{"hub","device","work"}` to the file and waits for `<file>.stop`; the app's e2e
  tests (Robolectric, its real screens and HubClient) run against it.

Every test gets its own `HOME`, state dir and port (`CCDASH_PORT`, read by
`internal/paths.DefaultPort`), so it never touches the operator's collector or
`~/.claude/settings.json`. The tests run in parallel; the package takes ~15 s.
`go test -short` skips them. CI runs them with the rest of `go test ./...`.

## Enough e2e: the ratchet

"Enough" is a rule, checked by `TestE2EDebt` in `internal/features`: every feature
needs a **core** flow (Go, `internal/e2e`) unless it is infrastructure, and every
client marked yes / partial needs a flow on **its own driver** — `web` (Playwright
title), `android` (a ccdash-android test), `tui`, `mcp` (a Go flow calling the tool
through `ccdash mcp`). A cell without one must be listed in the feature's
`e2e_todo`; a listed cell that gained a flow fails until it is taken off. So the
debt list is the work queue and only shrinks, and a new feature arrives with its
flows or with its debt written down.

`go test -v -run TestE2EDebt ./internal/features` prints the count
(2026-12-06: 110 of 110 cells covered — every client of every feature has an e2e flow on its own driver).

## Keeping CI fast

The jobs run side by side (`.github/workflows/ci.yml`), so the wall time is the
slowest job, not the sum:

- `test`: vet, `go test ./... -short` (every e2e flow skips under `-short`), build;
- `e2e` × 3: `scripts/e2e-shard.sh i 3` deals the Go flows out round-robin by name;
  inside a shard they run in parallel (`t.Parallel`, each its own HOME and port);
- `e2e-web` × 2: Playwright's `--shard`, 4 specs at a time per shard (every spec
  starts its own sessions through the hub, so they don't collide).

When a job gets slow, raise its shard count. A newer push cancels a PR's running
CI. Releases (`release.yml`, on a tag) don't wait for CI at all; what e2e time
delays is the merge.

## Writing a flow

A session does what its prompt says: every line starting with `@` is a step.

| step | what fakeclaude does |
|---|---|
| `@say <text>` | an assistant reply |
| `@tool <Name> <json>` | a tool call that needs no permission (Pre/PostToolUse hooks) |
| `@perm <Name> <json>` | a tool call that asks: PermissionRequest hook, then its own `Do you want to proceed?` dialog when nobody decided |
| `@question <q>\|<opt>\|<opt>` | an AskUserQuestion dialog in the shape `screenAsk` reads; a digit answers |
| `@mcp <tool> <json>` | a ccdash MCP tool call through `ccdash mcp` |
| `@statusline <json>` | runs the `statusLine` command from settings.json with the status JSON on stdin (session, cwd, model, plus these fields), as Claude Code refreshes its status line |
| `@screenshot <KB>` | a prompt with a picture of that size, plus Claude Code's own record of the request repeating it (the lines that used to blank the chat) |
| `@sleep <duration>` | wait |
| `@exit` | end the process after the turn (SessionEnd) |

`claude -p` (print mode) answers ccdash's title request with `fake title <n>` per
session, anything else with `ok: <prompt>`. `claude auth login` prints an oauth URL,
reads a code and marks the machine logged in.

`claude auth status --json` answers logged in (`FAKECLAUDE_LOGGED_OUT=1` → logged out
until `claude auth login` went through; `newStack(t, withEnv(...))` sets it).
Every command line fakeclaude gets is appended to `$FAKECLAUDE_ARGS_LOG`.

The helpers in `stack_test.go`: `newStack(t, joined(hub, name))`, `s.start(req)` (POST
`/pty/start`), `s.sessionOfPTY(key)`, `s.sessions()`, `s.transcriptText(id)`,
`s.input(key, body)`, `newHub(t)`, `h.do` / `h.getJSON`, `h.online(id)`,
`eventually(...)`. A failing test logs every PTY's screen, the claude command lines,
the files under `~/.claude`, the session rows and the collector / hub output.

## Updating ccdash

`TestFlowSelfUpdate` points a stack (on its own copy of the binary, `ownBinary()`) at a
stand-in for GitHub's releases API (`CCDASH_RELEASES_API`, read by
`selfupdate.apiBase`; the GitHub token is never sent anywhere but api.github.com)
serving this tree built as v99.0.0: the collector finds it, downloads it, checks the
`.sha256`, replaces its binary, restarts by itself and comes back as v99.0.0.
`TestFlowSelfUpdateBadChecksum`: a wrong checksum installs nothing.
`TestFlowUpdateViaMCP`: a session calls `update_ccdash` (`check`, then an update) and the
collector comes back as v99.0.0 once the session is idle.

## Is fakeclaude still Claude Code?

The flows are only as good as fakeclaude's likeness. `TestFakeMatchesRealClaude`
compares the shape (keys only, never values) of real transcripts on a machine
that uses Claude Code with what fakeclaude writes: fakeclaude may not invent a key
the real one doesn't write, and the real one must still write every key ccdash
reads (`ccdashReads`). It needs `CCDASH_REAL_CLAUDE_DIR` (e.g. `~/.claude/projects`)
and is skipped elsewhere, so it runs on the work machine, not in CI:

    CCDASH_REAL_CLAUDE_DIR=~/.claude/projects go test ./internal/e2e/ -run TestFakeMatchesRealClaude

(2026-12-04, the work machine: 10 entry kinds compared, including AskUserQuestion's
answers — no drift. A deliberately invented key fails it.) Screen layouts (the
dialogs `screenAsk` reads) aren't covered by this; that needs a real claude in a
PTY.

## Flows

The yardstick: which of the operator's flows run end to end, through which layers.
Layers: **C** collector + DB (hooks, API), **M** `ccdash mcp`, **H** hub + tunnel,
**W** the portal in a browser, **A** the Android app, **T** the TUI.
✓ = covered by an e2e test, – = not yet.

| # | flow | test | C | M | H | W | A | T |
|---|---|---|:-:|:-:|:-:|:-:|:-:|:-:|
| P0-1 | a started session's hooks make its row: idle, unread, project, title; seen clears NEW | `TestFlowStartHooksRow`, web: session list | ✓ | | ✓ | ✓ | – | – |
| P0-2 | a tool call asking permission is held, decided through the API, claude goes on | `TestFlowApprovalRelay`, web: approval card | ✓ | | ✓ | ✓ | – | – |
| P0-3 | typed text (the chat composer) becomes the next prompt | `TestFlowTypeIntoSession`, web: composer | ✓ | | ✓ | ✓ | – | |
| P0-4 | `set_status answer` → needs you with the note; the next prompt clears it | `TestFlowDeclaredStatus`, web: decisions page | ✓ | ✓ | ✓ | ✓ | – | – |
| P0-5 | `start_session` makes a child with the caller as parent, project, kept brief; `my_sessions` lists it | `TestFlowStartSessionChild` | ✓ | ✓ | | – | – | |
| P0-6 | `tell_session` to a stopped child resumes it with the `[ccdash 伝言]` message | `TestFlowTellStoppedChild` | ✓ | ✓ | | – | – | |
| P0-7 | through the hub: start, approval on the board, decide, type, unread, seen | `TestFlowThroughHub` | ✓ | | ✓ | – | – | |
| P1-1 | two machines on one hub: peer access, `list_sessions` covers both hosts | `TestFlowMultiHost` | ✓ | ✓ | ✓ | – | – | |
| P1-1b | two machines: sessions that aren't parent and child write to each other and answer by ref; a message to a machine that is off waits and arrives once | `TestFlowTellAcrossHosts` | ✓ | ✓ | ✓ | – | – | |
| P1-2 | AskUserQuestion answered from the screen card | web: question card | ✓ | | ✓ | ✓ | – | |
| P1-3 | tasks: MCP ↔ portal | web: task list | ✓ | | ✓ | ✓ | – | |
| P1-4 | scheduled restart when idle; hosted sessions resume | web: restart mark (scheduled, opened and cancelled, never run: the collector is shared); restart now — the cut session goes on once, a lost dialog needs you, `claude -p` helpers aren't reopened (`restart_test.go`) | ✓ | | ✓ | ✓ | – | |
| P1-5 | login expired → banner → sign in again | `TestFlowLogin`, web: login bar | ✓ | | ✓ | ✓ | – | |
| P1-6 | image / file upload from the chat reaches claude | – | | | | | | |
| P1-7 | roles: global / project orchestrator routing | – | | | | | | |
| P1-8 | an outside sender (`ccdash sender add`) types into a session that waits for an answer; the prompt is the operator's (no header), matched to its entry, marked with the sender | `TestFlowOutsideSender`, web: sender bubble, sender dialog | ✓ | | ✓ | ✓ | – | |
| P1-9 | `ccdash mcp --sender` (a front end behind an MCP gateway): `start_session` makes a child whose parent is the sender, its request is marked as the sender's, `my_sessions` lists it, `tell_session` arrives under the sender's `[ccdash 伝言]` line; nothing else is offered | `TestFlowMCPSender`, web: sender-started row and bubble | ✓ | ✓ | ✓ | ✓ | – | |
| P2 | TUI, handoff-mcp, read tokens, OIDC, hub replicas | – | | | | | | |

Counts (2026-12-04): 12 flows end to end through C (+M / H where they apply), 8 of
them also in the browser (W), 0 through A / T. Run time ~15 s for the Go flows
(parallel), ~22 s for the 24 portal specs (4 workers; ~11 s per CI shard).

## Feature × platform

The source of truth is **`internal/features/features.json`**: one entry per
capability with its routes, each client's state (yes / partial / no / n/a, with a
note for anything short of yes), a mark per client (a route, function or tool name
its code must contain) and the e2e flows that check it. `go test ./internal/features`
fails when

- a route the collector or the hub registers belongs to no entry (so a new route
  comes with "which clients offer this"), or an entry names a route nobody registers;
- a client is claimed yes / partial but its code lacks the mark (Android is checked
  when `CCDASH_ANDROID_DIR` points at a ccdash-android checkout);
- an entry names an e2e flow that doesn't exist;
- a state short of yes has no note.

`go test -v -run TestCoverageSummary ./internal/features` prints the counts. The
table below is the same data for reading (2026-12-04). ○ yes · × no · △ partial ·
― n/a.

| feature | Web | Android | TUI | MCP |
|---|:-:|:-:|:-:|:-:|
| approvals (allow / deny) | ○ | ○ | ○ | ― |
| AskUserQuestion answer card | ○ | ○ | △ read only | ― |
| tool-call headline (`toolHead`) | ○ | ○ | × | ― |
| declared status labels | ○ | ○ | ○ | ○ |
| login expired / sign in again | ○ | ○ | × | ○ |
| self-update | ○ | ○ | ○ | ― |
| scheduled restart | ○ | ○ | ○ | ○ |
| roles, children | ○ | ○ | ○ | ○ |
| decisions inbox | ○ | ○ | △ children window | △ `my_sessions` |
| brief / messages view | ○ | ○ | × | ○ |
| outside senders (relayed input marked) | ○ | ○ | △ transcript pane | ― |
| tasks | ○ | ○ | ○ | ○ |
| projects: set, color, order, notes, dir | ○ | ○ | △ notes / dir via CLI | ○ |
| project rename | × | × | × | ○ |
| pin, watch later, seen, archive, grid, color | ○ | ○ | ○ | ○ |
| model / effort at start | ○ | ○ | × | ○ |
| stop / resume / restart a session | ○ | ○ | △ no stop | ○ |
| upload image / file | ○ | ○ | × | ― |
| files Claude sent | ○ | ○ | × | ― |
| `! command` | ○ | ○ | ○ | ― |
| subagents, diff review, status line | ○ | ○ | × | ― |
| file pane (`/hub/fs`) | ○ | ○ | ○ own files, text (`i`) | ○ `open_file` |
| slash completion, terminal, push | ○ | ○ | ○ | ― |
| device management | ○ | ○ | ― | ― |

Twins with a shared fixture (identical copies in ccdash-android): `orchtree.json`,
`toolhead.json`. Twins without one: `screenAsk` / `screenPrompt` (Go, JS, Kotlin),
`WAIT_LABEL`, `DIALOG_TOOLS`, `SESSION_PALETTE`.

The portal specs (`e2e/web/tests`): `portal.spec.ts` (list, approval, decisions,
question, composer), `chat.spec.ts` (one session's chat: NEW / seen, tool headline,
status line, pin / watch later, titles, projects, children pane, file pane,
terminal, an outside sender's bubble) and `host.spec.ts` (new-session dialog with model / effort, devices,
settings, common note, outside senders, tasks, usage, restart, update, login); `helpers.ts` has
`start()` and friends. Two of them stop short on purpose: the restart spec keeps a
session busy so the scheduled restart never fires, and cancels it from the mark;
the update spec makes the page's device list say a release is out (whether one
is depends on GitHub) and closes the dialog without updating.

## Found while writing these

- The first keys typed into a raw terminal (the portal's terminal, the TUI's
  fullscreen attach) could be dropped: the stream's handshake was read with a
  read-ahead decoder. Fixed.
- A session resumed after being killed mid-turn (every hosted one at a collector
  restart) showed as working for ~10 s. Fixed.
- The English TUI's restart band showed the wait reason in Japanese. Fixed.
- The Android app's session menu cancelled its own request when it closed
  (pin, watch later, archive, title…): fixed in the app.
- The Android app's document preview stayed on 読み込み中… under the e2e
  tests although the bytes had arrived (read only inside the dialog): fixed in
  the app.

- The title came from the transcript on the discovery tick, so a new session was
  untitled in every list for up to ~10 s — fixed: the UserPromptSubmit hook sets it
  (only while the row has none).
- set_status could reach the collector before the turn's own hooks (hook.sh posts in
  the background); harmless for a real claude, which spends a model call first.
- The e2e collectors look up the newest release on GitHub like a real one
  (`GET /api/update` refreshes it in the background), so the update state of a
  test machine depends on the network and the API rate limit.
- The hub tunnel dropped ~10 s after a collector's first connection: `hubWatch`
  compared the whole hub.json with the config it dialed, and the collector writes the
  letter and name the hub sends right after dialing. Fixed (`sameJoin`).
- `seen_at` / `last_activity` are whole seconds: a turn that starts and ends within
  the second the row was created never shows as NEW.
