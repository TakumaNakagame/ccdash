package server

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/TakumaNakagame/ccdash/internal/accounts"
	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/db"
	"github.com/TakumaNakagame/ccdash/internal/discovery"
	"github.com/TakumaNakagame/ccdash/internal/gitinfo"
	"github.com/TakumaNakagame/ccdash/internal/hookcfg"
	"github.com/TakumaNakagame/ccdash/internal/hubcfg"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/procmap"
	"github.com/TakumaNakagame/ccdash/internal/redact"
	"github.com/TakumaNakagame/ccdash/internal/settings"
	"github.com/TakumaNakagame/ccdash/internal/summarize"
	"github.com/TakumaNakagame/ccdash/internal/tracing"
	"github.com/TakumaNakagame/ccdash/internal/transcript"
)

type Server struct {
	db      *db.DB
	mux     *http.ServeMux
	addr    string
	srv     *http.Server
	token   string // shared secret; required on every hook + decision request
	limiter *tokenBucket
	// titler tracks discovery's prompt counts for automatic titles
	// (autotitle.go).
	titler autoTitler

	// pending tracks PermissionRequest hooks that are still blocking
	// inside the handler waiting for an operator decision. The TUI POSTs
	// to /approvals/<id>/decide which routes the message to the matching
	// channel and unblocks the handler.
	pendingMu sync.Mutex
	pending   map[int64]chan approvalDecision

	// ptyMu guards ptyMap. Long-lived PTY sessions are keyed by a ptyKey
	// (UUID assigned at start time) which is later aliased to the real
	// sessionID once discovery picks it up.
	ptyMu  sync.Mutex
	ptyMap map[string]*ptyEntry
	// ptyTagSeq hands out hook tags for spawned PTYs; see ptyTagBase.
	ptyTagSeq int

	// cancelFn stops the server's context (graceful shutdown).
	cancelFn context.CancelFunc
	// ctx is ListenAndServe's context; hijacked links (the local portal)
	// close when it ends, since Shutdown doesn't track them.
	ctx context.Context
	// CanRestart lets POST /api/restart stop the server with ErrRestart; set
	// only by `ccdash server`, which re-execs itself on that error.
	CanRestart   bool
	restartAsked atomic.Bool
	// restartMu guards the scheduled restart (restartwait.go).
	restartMu     sync.Mutex
	restartSched  *restartSchedule
	restartLast   string
	restartLastAt time.Time
	restartResult *model.RestartResult // what the restart that started this collector did
	// OnListening, when set, runs once every listener is bound (`ccdash
	// server` records its PID then — not before, or a server that loses
	// the port would overwrite the record of the one that has it).
	OnListening func()

	// The message inbox (message.go). msgMu serializes deliveries (the
	// loop and a just-arrived message) and guards the maps: msgLast is when
	// a session last got a message, msgHold when it was resumed with one
	// (nothing more until that turn is over), msgRetry when a failed resume
	// may be tried again. senderOnPeer asks another host, through the hub,
	// whether it has a session.
	msgMu        sync.Mutex
	msgLast      map[string]time.Time
	msgHold      map[string]time.Time
	msgRetry     map[string]time.Time
	senderOnPeer func(ctx context.Context, deviceID, id string) (bool, error)

	// login: this machine's Claude Code login and the sign-in the portal
	// runs (login.go).
	login loginRunner
	conn  connRunner // lost-connection nudges (connlost.go)
	// upd: this collector's own ccdash update (update.go).
	upd updater

	// statusLines: latest relayed statusLine JSON per session (statusline.go).
	statusMu    sync.Mutex
	statusLines map[string]statusSnap
}

type approvalDecision struct {
	Behavior string // "allow" or "deny"
	Reason   string
	// Keep, when true on an "allow" decision, asks Claude to remember the
	// permission for the rest of the session via hookSpecificOutput
	// updatedPermissions. We synthesize a rule from the tool name (and the
	// first token of a Bash command) so the next equivalent call doesn't
	// prompt again.
	Keep bool
}

func New(d *db.DB, addr string) *Server {
	tok, err := auth.LoadOrCreate()
	if err != nil {
		// Fall back to an empty token, which causes all auth-checked routes
		// to refuse traffic with 503. The operator's logs will show the
		// underlying error from auth.LoadOrCreate.
		log.Printf("auth token: %v", err)
	}
	s := &Server{
		db:      d,
		addr:    addr,
		mux:     http.NewServeMux(),
		token:   tok,
		limiter: newTokenBucket(50, 100),
		pending: map[int64]chan approvalDecision{},
		ptyMap:  map[string]*ptyEntry{},
		msgLast: map[string]time.Time{}, msgHold: map[string]time.Time{}, msgRetry: map[string]time.Time{},
	}
	s.senderOnPeer = hubSenderOf
	if err := d.SweepRunningTitles(context.Background()); err != nil {
		log.Printf("title sweep: %v", err)
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	// /healthz stays unauthenticated so the TUI can detect a running
	// server before deciding whether to spawn an embedded one. It returns
	// only "ok"; no sensitive info leaks.
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"pty":true}`))
	})
	// Compose: rate limit → token check → handler. Rate limit comes first
	// so a flood of unauth'd requests still gets 429 quickly without the
	// per-request token comparison.
	wrap := func(h http.HandlerFunc) http.HandlerFunc {
		return s.rateLimited(s.requireToken(h))
	}
	// Hook events also pass the automated-run gate (ignore.go).
	hook := func(h http.HandlerFunc) http.HandlerFunc { return wrap(s.ignoreGate(h)) }
	// A few reads also take a sender's token (sendermcp.go).
	senderRead := func(h http.HandlerFunc) http.HandlerFunc {
		return s.rateLimited(s.tokenOrSender(h))
	}
	s.mux.HandleFunc("/hooks/session-start", hook(s.handleSessionStart))
	s.mux.HandleFunc("/hooks/session-end", hook(s.handleSessionEnd))
	s.mux.HandleFunc("/hooks/user-prompt", hook(s.handleUserPrompt))
	s.mux.HandleFunc("/hooks/pre-tool", hook(s.handlePreTool))
	s.mux.HandleFunc("/hooks/post-tool", hook(s.handlePostTool))
	s.mux.HandleFunc("/hooks/post-tool-failure", hook(s.handlePostToolFailure))
	s.mux.HandleFunc("/hooks/permission-request", hook(s.handlePermissionRequest))
	s.mux.HandleFunc("/hooks/stop", hook(s.handleStop))
	s.mux.HandleFunc("/hooks/stop-failure", hook(s.handleStopFailure))
	s.mux.HandleFunc("/hooks/subagent-stop", hook(s.handleSubagentStop))
	s.mux.HandleFunc("/hooks/notification", hook(s.handleNotification))
	// Not rate-limited: it fires on every UI update of every running
	// claude and only touches memory (the limiter guards the SQLite writer).
	s.mux.HandleFunc("POST /hooks/statusline", s.requireToken(s.handleStatusLine))
	s.mux.HandleFunc("/approvals/", wrap(s.handleApprovalDecide))
	s.mux.HandleFunc("/pty/", wrap(s.handlePTY))
	s.mux.HandleFunc("/shutdown", wrap(s.handleShutdown))
	s.mux.HandleFunc("GET "+LocalPortalPath, wrap(s.handleLocalPortal))
	s.mux.HandleFunc("POST /api/restart", wrap(s.handleRestart))
	s.mux.HandleFunc("GET /api/restart", senderRead(s.handleRestartState))
	s.mux.HandleFunc("DELETE /api/restart", wrap(s.handleRestartCancel))
	s.mux.HandleFunc("GET /api/login", senderRead(s.handleLoginState))
	s.mux.HandleFunc("GET /api/login/flow", wrap(s.handleLoginFlow))
	s.mux.HandleFunc("POST /api/login/start", wrap(s.handleLoginStart))
	s.mux.HandleFunc("POST /api/login/code", wrap(s.handleLoginCode))
	s.mux.HandleFunc("POST /api/login/cancel", wrap(s.handleLoginCancel))
	s.mux.HandleFunc("GET /api/update", wrap(s.handleUpdateState))
	s.mux.HandleFunc("POST /api/update", wrap(s.handleUpdate))

	// Remote-mode API — consumed by internal/store.Remote so a TUI can run
	// on a different host than the collector. Same rate-limit + token
	// wrapper as the hook routes; nothing here is reachable without the
	// shared secret.
	s.mux.HandleFunc("GET /api/sessions", senderRead(s.handleAPISessions))
	s.mux.HandleFunc("GET /api/approvals", senderRead(s.handleAPIApprovals))
	s.mux.HandleFunc("POST /api/sessions/{id}/archive", wrap(s.handleAPIArchive))
	s.mux.HandleFunc("POST /api/sessions/{id}/favorite", wrap(s.handleAPIFavorite))
	s.mux.HandleFunc("POST /api/sessions/{id}/later", wrap(s.handleAPILater))
	s.mux.HandleFunc("POST /api/sessions/{id}/wait", wrap(s.handleAPIWait))
	s.mux.HandleFunc("POST /api/sessions/{id}/view", wrap(s.handleAPIView))
	s.mux.HandleFunc("GET /api/sessions/{id}/files", wrap(s.handleAPISessionFiles))
	s.mux.HandleFunc("POST /api/sessions/{id}/grid", wrap(s.handleAPIGrid))
	s.mux.HandleFunc("POST /api/sessions/{id}/color", wrap(s.handleAPIColor))
	s.mux.HandleFunc("POST /api/sessions/{id}/title", wrap(s.handleAPITitle))
	s.mux.HandleFunc("POST /api/sessions/{id}/group", wrap(s.handleAPIGroup))
	s.mux.HandleFunc("POST /api/sessions/{id}/seen", wrap(s.handleAPISeen))
	s.mux.HandleFunc("POST /api/sessions/{id}/project", wrap(s.handleAPIProject))
	s.mux.HandleFunc("POST /api/sessions/{id}/parent", wrap(s.handleAPIParent))
	s.mux.HandleFunc("POST /api/sessions/{id}/children-seen", wrap(s.handleAPIChildrenSeen))
	s.mux.HandleFunc("GET /api/sessions/{id}/brief", senderRead(s.handleAPIBrief))
	s.mux.HandleFunc("POST /api/sessions/{id}/message", wrap(s.handleAPIMessage))
	s.mux.HandleFunc("POST /api/sessions/{id}/mail", wrap(s.handleAPIMail))
	s.mux.HandleFunc("POST /api/outbox", wrap(s.handleAPIOutbox))
	s.mux.HandleFunc("GET /api/peers", wrap(s.handleAPIPeers))
	s.mux.HandleFunc("GET /api/projects", senderRead(s.handleAPIProjects))
	s.mux.HandleFunc("GET /api/views", senderRead(s.handleAPIViews))
	s.mux.HandleFunc("POST /api/views", wrap(s.handleAPIViewPut))
	s.mux.HandleFunc("PUT /api/views", wrap(s.handleAPIViewsMerge))
	s.mux.HandleFunc("POST /api/projects/color", wrap(s.handleAPIProjectColor))
	s.mux.HandleFunc("POST /api/projects/rename", wrap(s.handleAPIProjectRename))
	s.mux.HandleFunc("POST /api/projects/order", wrap(s.handleAPIProjectOrder))
	s.mux.HandleFunc("POST /api/projects/brief", wrap(s.handleAPIProjectBrief))
	s.mux.HandleFunc("POST /api/projects/dir", wrap(s.handleAPIProjectDir))
	s.mux.HandleFunc("POST /api/sessions/{id}/role", wrap(s.handleAPIRole))
	s.mux.HandleFunc("POST /api/projects/orchestrator", wrap(s.handleAPIProjectOrchestrator))
	s.mux.HandleFunc("GET /api/orchestrator-defaults", wrap(s.handleAPIOrchDefaults))
	s.mux.HandleFunc("POST /api/orchestrator-defaults", wrap(s.handleAPIOrchDefaultsSet))
	s.mux.HandleFunc("GET /api/brief-common", wrap(s.handleAPIBriefCommon))
	s.mux.HandleFunc("PUT /api/brief-common", wrap(s.handleAPIBriefCommonSet))
	s.mux.HandleFunc("GET /api/start-info", senderRead(s.handleAPIStartInfo))
	s.registerTaskRoutes(wrap)
	s.mux.HandleFunc("POST /api/titles", wrap(s.handleAPITitles))
	s.mux.HandleFunc("GET /api/sessions/{id}/transcript", senderRead(s.handleAPITranscript))
	s.mux.HandleFunc("GET /api/sessions/{id}/usage", wrap(s.handleAPISessionUsage))
	s.mux.HandleFunc("GET /api/sessions/{id}/statusline", wrap(s.handleAPIStatusLine))
	s.mux.HandleFunc("GET /api/usage", senderRead(s.handleAPIUsage))
	s.mux.HandleFunc("GET /api/usage/sessions", wrap(s.handleAPIUsageSessions))
	s.mux.HandleFunc("GET /api/settings", wrap(s.handleAPISettingsList))
	s.mux.HandleFunc("PUT /api/settings/{key}", wrap(s.handleAPISettingSet))
	// Outside senders (senders.go): /ext/* takes a sender's token only.
	ext := func(h func(http.ResponseWriter, *http.Request, model.Sender)) http.HandlerFunc {
		return s.rateLimited(s.senderAuth(h))
	}
	s.mux.HandleFunc("GET /ext/sessions", ext(s.handleExtSessions))
	// ccdash mcp --sender (sendermcp.go).
	s.mux.HandleFunc("GET /ext/whoami", ext(s.handleExtWhoami))
	s.mux.HandleFunc("GET /ext/pty", ext(s.handleExtPTY))
	s.mux.HandleFunc("POST /ext/start", ext(s.handleExtStart))
	s.mux.HandleFunc("POST /ext/children-seen", ext(s.handleExtChildrenSeen))
	s.mux.HandleFunc("POST /ext/sessions/{id}/message", ext(s.handleExtMessage))
	s.mux.HandleFunc("POST /ext/sessions/{id}/input", ext(s.handleExtInput))
	s.mux.HandleFunc("GET /api/sessions/{id}/inputs", senderRead(s.handleAPIInputs))
	s.mux.HandleFunc("GET /api/senders", wrap(s.handleAPISenders))
	s.mux.HandleFunc("POST /api/senders/{name}", wrap(s.handleAPISenderSet))
}

// requireToken wraps a handler so requests without a matching X-Ccdash-Token
// header are refused before reaching any side-effecting code. If the server
// failed to load a token at startup we refuse everything with 503 — better
// to be inert than silently unauthenticated.
func (s *Server) requireToken(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			http.Error(w, "ccdash: no auth token configured", http.StatusServiceUnavailable)
			return
		}
		got := r.Header.Get(auth.HeaderName)
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "ccdash: bad or missing token", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// listenAddrs derives the full set of addresses a collector must bind for a
// requested bind address. Claude Code's installed hooks are hardcoded to
// 127.0.0.1:<port> (install-hooks writes paths.DefaultHost into
// settings.json), and store.Local.DecideApproval targets the same loopback
// address — so a collector bound ONLY to a specific non-loopback IP would
// silently drop every hook event and approval decision on its own host.
// Therefore:
//
//   - loopback host → just that address
//   - wildcard host ("", 0.0.0.0, ::) → just that address (a wildcard bind
//     already accepts loopback connections; adding a second listener on the
//     same port would only fight it for the bind)
//   - specific non-loopback IP/name → that address PLUS 127.0.0.1:<port>
func listenAddrs(addr string) ([]string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("bad listen address %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	switch {
	case host == "" || (ip != nil && ip.IsUnspecified()):
		return []string{addr}, nil // wildcard covers loopback already
	case host == "localhost" || (ip != nil && ip.IsLoopback()):
		return []string{addr}, nil
	default:
		return []string{addr, net.JoinHostPort("127.0.0.1", port)}, nil
	}
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	// cancelFn lets POST /shutdown stop the server gracefully; cancelling
	// this context runs the Shutdown goroutine below, which closes every
	// listener the server serves.
	ctx, cancel := context.WithCancel(ctx)
	s.cancelFn = cancel
	s.ctx = ctx
	defer cancel()

	addrs, err := listenAddrs(s.addr)
	if err != nil {
		return err
	}
	lns := make([]net.Listener, 0, len(addrs))
	for _, a := range addrs {
		ln, err := net.Listen("tcp", a)
		if err != nil {
			for _, prev := range lns {
				_ = prev.Close()
			}
			return err
		}
		lns = append(lns, ln)
	}
	s.srv = &http.Server{
		Handler:           tracing.Handler(s.mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	for _, ln := range lns {
		log.Printf("ccdash server listening on http://%s", ln.Addr())
	}
	if s.OnListening != nil {
		s.OnListening()
	}
	if len(lns) > 1 {
		log.Printf("ccdash: loopback listener added alongside %s — Claude Code hooks and the local TUI always talk to 127.0.0.1; remote clients use the --listen address", s.addr)
	}
	go func() {
		<-ctx.Done()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = s.srv.Shutdown(shutCtx) // closes every listener the server serves
	}()
	s.syncInstalledHooks()
	go s.resumeSaved()
	go s.discoveryLoop(ctx)
	go s.hubLoop(ctx)
	go s.attentionLoop(ctx)
	go s.messageLoop(ctx)
	go s.outboxLoop(ctx)
	go s.loginLoop(ctx)
	go s.connLoop(ctx)
	go s.updateLoop(ctx)
	errCh := make(chan error, len(lns))
	for _, ln := range lns {
		go func(l net.Listener) { errCh <- s.srv.Serve(l) }(ln)
	}
	var firstErr error
	for range lns {
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			if firstErr == nil {
				firstErr = err
			}
			// A hard error on one listener (not a shutdown) should take the
			// whole server down rather than limp along half-bound.
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.srv.Shutdown(shutCtx)
			cancel()
		}
	}
	// The hosted claudes end with the collector, however it stops: a
	// caller that starts another collector in the same process (ccdash
	// web, a restart) must never find the old ones still running next to
	// the ones it resumes.
	s.closeAllPTYs()
	if firstErr == nil && s.restartAsked.Load() {
		return ErrRestart
	}
	return firstErr
}

// syncInstalledHooks compares the X-Ccdash-Token currently baked into
// ~/.claude/settings.json with the live one we loaded at startup. When they
// disagree (rotation, fresh state dir, install-hooks never ran, etc.) we
// rewrite the hook entries automatically so the operator doesn't have to
// remember to re-run install-hooks. The same rewrite runs when the token
// matches but the entries predate the hook.sh forwarder layout (see
// hookcfg.NeedsResync), so upgrading ccdash migrates existing installs.
//
// Skipped silently when no hook entries are present yet — a brand new
// install where the user hasn't run install-hooks at all should stay
// hands-off. Also skipped when the operator has disabled
// auto_install_sync via settings; in that case a token mismatch surfaces
// as 401s and the operator runs install-hooks deliberately.
func (s *Server) syncInstalledHooks() {
	if s.token == "" {
		return
	}
	cfg, err := settings.Load(context.Background(), s.db)
	if err == nil && !cfg.AutoInstallSync {
		return
	}
	if in, err := hookcfg.DefaultCodexInstall(); err == nil && hookcfg.CodexStale(in.Path) {
		if changed, err := in.ApplyCodex(); err != nil {
			log.Printf("codex hooks sync: %v", err)
		} else {
			log.Printf("codex hooks: hook.sh brought up to date (hooks.json changed: %v)", changed)
		}
	}
	in, err := hookcfg.DefaultInstall()
	if err != nil {
		log.Printf("hooks sync: %v", err)
		return
	}
	have, err := hookcfg.InstalledTokenAt(in.Path)
	if err != nil {
		log.Printf("hooks sync read: %v", err)
		return
	}
	if have == "" {
		// Operator hasn't run install-hooks. Don't ambush them by writing
		// to settings.json on first server start — they may be evaluating
		// ccdash without wanting hooks installed yet.
		return
	}
	if have == s.token {
		stale, err := hookcfg.NeedsResync(in.Path)
		if err != nil || !stale {
			return
		}
	}
	if _, err := in.Apply(); err != nil {
		log.Printf("hooks auto-resync: %v", err)
		return
	}
	log.Printf("hooks: rewrote %s (current token / hook layout)", in.Path)
}

// discoveryLoop runs an initial transcript scan and then refreshes every 10s.
// This populates and updates the sessions table from on-disk transcripts and
// running claude processes, so idle sessions appear without needing to wait
// for a hook event.
func (s *Server) discoveryLoop(ctx context.Context) {
	if err := s.refreshDiscovery(ctx); err != nil {
		log.Printf("discovery: %v", err)
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.refreshDiscovery(ctx); err != nil {
				log.Printf("discovery: %v", err)
			}
		}
	}
}

func (s *Server) refreshDiscovery(ctx context.Context) error {
	// Sweep stale approvals first — anything pending for longer than Claude's
	// own 30-second hook timeout cannot still be waiting on us.
	if err := s.db.MarkStalePendingTimeout(ctx, 45*time.Second); err != nil {
		log.Printf("approval sweep: %v", err)
	}
	defer func() {
		if err := s.db.AssignRunningColors(ctx); err != nil {
			log.Printf("assign colors: %v", err)
		}
		// After the scan, so last_seen / status are current.
		s.maybeAutoArchive(ctx, time.Now())
		s.maybeAutoTitle(ctx, time.Now())
		s.applyPTYProjects(ctx)
		s.linkExtInputs(ctx, "")
	}()

	accs, err := accounts.Load()
	if err != nil {
		log.Printf("discovery: accounts load: %v", err)
		// Fall back to a single default account so discovery doesn't stop entirely.
		accs = []accounts.Account{{Name: "default", Dir: ""}}
	}
	now := time.Now()
	s.refreshCodex(ctx, now)

	for _, acc := range accs {
		projectsBase := ""
		if acc.Dir != "" {
			projectsBase = acc.Dir + "/projects"
		}
		discovered, err := discovery.Scan(ctx, projectsBase)
		if err != nil {
			log.Printf("discovery[%s]: %v", acc.Name, err)
			continue
		}
		procs, _ := procmap.Snapshot(ctx, acc.Dir)
		s.aliasPTYsByParent(ctx, procs)
		hideHeadless := s.hideHeadless(ctx)
		ignored, err := s.db.IgnoredIDs(ctx)
		if err != nil {
			log.Printf("discovery: ignored ids: %v", err)
			ignored = map[string]bool{}
		}
		cfg, _ := settings.Load(ctx, s.db)
		loginMarked := map[string]bool{}
		if ids, err := s.db.LoginExpiredIDs(ctx); err == nil {
			for _, id := range ids {
				loginMarked[id] = true
			}
		}

		for _, d := range discovered {
			s.titler.note(d)
			sess := &model.Session{
				SessionID:      d.SessionID,
				Cwd:            d.Cwd,
				Branch:         d.GitBranch,
				Title:          d.Title,
				TranscriptPath: d.TranscriptPath,
				// The list shows when the operator last prompted.
				LastSeen:     d.LastPrompt,
				LastActivity: d.LastModified,
				Status:       classifyStatus(d.LastModified, now, ""),
				Account:      acc.Name,
				Entrypoint:   d.Entrypoint,
				HideHeadless: hideHeadless,
			}
			entrypoint := d.Entrypoint
			if entry, ok := procs[d.SessionID]; ok && entry.Entrypoint != "" {
				entrypoint = entry.Entrypoint
			}
			if s.discoverySkip(ctx, ignored, cfg.IgnoreDirs, d.SessionID, d.Cwd, entrypoint) {
				continue
			}
			if entry, ok := procs[d.SessionID]; ok {
				sess.ProcPID = entry.PID
				if entry.Entrypoint != "" { // the live process beats the transcript
					sess.Entrypoint = entry.Entrypoint
				}
				sess.Pane = entry.Pane
				if entry.TmuxSession != "" {
					sess.TmuxSession = entry.TmuxSession
				}
				sess.Status = classifyStatus(d.LastModified, now, entry.ClaudeStatus)
			}
			// Derive git info from cwd when discovery's gitBranch was unhelpful
			// (transcripts often record "HEAD" rather than the actual branch).
			if (sess.Branch == "" || sess.Branch == "HEAD") && sess.Cwd != "" {
				g := gitinfo.Lookup(ctx, sess.Cwd)
				if g.Branch != "" {
					sess.Branch = g.Branch
				}
				if sess.Repo == "" {
					sess.Repo = g.Repo
				}
				if sess.Commit == "" {
					sess.Commit = g.Commit
				}
			}
			if err := s.db.UpsertDiscoveredSession(ctx, sess); err != nil {
				log.Printf("discovery upsert %s: %v", d.SessionID, err)
			}
			if !d.AuthFailedAt.IsZero() && !model.Headless(sess.Entrypoint) {
				s.noteLoginFailure(ctx, d.SessionID, d.AuthFailedAt)
			} else if loginMarked[d.SessionID] {
				// The session went on (a new prompt, a /login inside it).
				_ = s.db.ClearLoginMark(ctx, d.SessionID, "")
			}
		}
	}
	return nil
}

// classifyStatus maps Claude's authoritative session state ("busy" / "idle")
// to ccdash's status taxonomy. When Claude is not running for the session
// (claudeStatus is empty), we infer from the transcript mtime: anything
// touched within the last 6 hours stays in the "recent" bucket so it shows
// up as something the operator probably still cares about.
func classifyStatus(mtime, now time.Time, claudeStatus string) model.SessionStatus {
	switch claudeStatus {
	case "busy":
		return model.StatusActive
	case "idle":
		return model.StatusIdle
	}
	if now.Sub(mtime) < 6*time.Hour {
		return model.StatusRecent
	}
	return model.StatusStopped
}

// hookPayload covers the union of all hook inputs we care about.
// Unknown fields are preserved in `raw` for storage.
type hookPayload struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	HookEventName  string          `json:"hook_event_name"`
	PermissionMode string          `json:"permission_mode"`
	Source         string          `json:"source"`
	Model          string          `json:"model"`
	Prompt         string          `json:"prompt"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	ToolUseID      string          `json:"tool_use_id"`
	Error          string          `json:"error"`
	DurationMS     int64           `json:"duration_ms"`
	Message        string          `json:"message"` // Notification hook
}

// eventStringMax caps each string in a stored hook payload (bytes).
const eventStringMax = 2048

func readPayload(r *http.Request) (*hookPayload, json.RawMessage, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20)) // 8 MiB cap
	if err != nil {
		return nil, nil, err
	}
	defer r.Body.Close()
	if len(body) == 0 {
		return &hookPayload{}, json.RawMessage("{}"), nil
	}
	var p hookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, nil, fmt.Errorf("decode payload: %w", err)
	}
	// Mask common secret patterns before anything reaches the DB. The
	// stored copy (the events row) keeps each string to eventStringMax:
	// only `ccdash events` reads it, and whole tool outputs were most of
	// the database's size.
	masked := redact.JSONTrim(body, eventStringMax)
	p.Prompt = redact.String(p.Prompt)
	p.Error = redact.String(p.Error)
	if len(p.ToolInput) > 0 {
		p.ToolInput = redact.JSON(p.ToolInput)
	}
	// Nothing reads the tool's response past this point; drop it rather
	// than mask it twice.
	p.ToolResponse = nil
	return &p, json.RawMessage(masked), nil
}

func writeOK(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if body == nil {
		_, _ = w.Write([]byte("{}"))
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	log.Printf("hook error: %v", err)
	http.Error(w, err.Error(), status)
}

func (s *Server) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Resuming only opens the session — don't let that move it to the
	// top of the list or mark it NEW (a restarted session, or every hosted
	// one after a collector restart, would come back unread). Fresh starts
	// and clears are real activity.
	fresh := p.Source != "resume"
	// A resumed claude waits for input; it isn't working. (A session
	// killed mid-turn — every hosted one at a collector restart — used to
	// stay "working" until the next discovery scan.)
	status := model.StatusActive
	if !fresh {
		status = model.StatusIdle
	}
	if err := s.ensureSessionAt(r, p, status, fresh, fresh); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if _, err := s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventSessionStart,
		Summary:   "session started (" + p.Source + ")",
		Payload:   raw,
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

// ensureSession creates or updates the session row using whatever metadata is
// available on this hook event. We call it from every handler so that
// already-running Claude sessions (which started before `ccdash install-hooks`
// and therefore never emit a SessionStart event) still appear in the dashboard
// once they fire any other hook.
// ensureSession never moves last_seen: a session's time in the list is
// its last prompt (handleUserPrompt, and discovery from the transcript),
// not tool traffic or notifications.
func (s *Server) ensureSession(r *http.Request, p *hookPayload, status model.SessionStatus) error {
	return s.ensureSessionAt(r, p, status, false, true)
}

// ensureSessionAt is ensureSession with control over last_seen: bump=true
// moves it to now; bump=false leaves an existing row's timestamp alone (a
// brand-new row starts at now, and discovery then sets it to the
// transcript's last prompt time). activity=true stamps last_activity
// (what makes a session NEW past seen_at); opening and closing a session
// pass false.
func (s *Server) ensureSessionAt(r *http.Request, p *hookPayload, status model.SessionStatus, bump, activity bool) error {
	if p.SessionID == "" {
		return nil
	}
	agent := hookAgent(r)
	pid, _ := strconv.Atoi(headerVal(r, "X-Ccdash-Wrapper-Pid"))
	entrypoint := headerVal(r, "X-Ccdash-Entrypoint")
	if model.Headless(entrypoint) {
		// A `claude -p` a hosted session ran: it inherited that session's
		// tag but has no terminal. Keyed to the PTY it would pass for a
		// session running there — be resumed by a restart, and typed into
		// or stopped in its parent's place.
		pid = 0
	}
	if pid >= ptyTagBase {
		// A claude we spawned in a PTY: key that PTY by its session ID
		// right away so the TUI can mirror it without waiting for
		// discovery to learn the PID.
		s.aliasPTYByTag(pid, p.SessionID, agent)
	}
	sess := &model.Session{
		SessionID:      p.SessionID,
		Agent:          agent,
		Cwd:            p.Cwd,
		Repo:           headerVal(r, "X-Ccdash-Git-Repo"),
		Branch:         headerVal(r, "X-Ccdash-Git-Branch"),
		Commit:         headerVal(r, "X-Ccdash-Git-Commit"),
		WrapperPID:     pid,
		TmuxPane:       headerVal(r, "X-Ccdash-Tmux-Pane"),
		TmuxSession:    headerVal(r, "X-Ccdash-Tmux-Session"),
		TranscriptPath: p.TranscriptPath,
		Model:          p.Model,
		Entrypoint:     entrypoint,
		Status:         status,
	}
	if model.Headless(sess.Entrypoint) {
		sess.HideHeadless = s.hideHeadless(r.Context())
	}
	if activity {
		// The session is doing something right now.
		sess.LastActivity = time.Now()
	}

	if sess.Repo == "" && sess.Branch == "" && sess.Commit == "" && sess.Cwd != "" {
		g := gitinfo.Cached(r.Context(), sess.Cwd)
		sess.Repo = g.Repo
		sess.Branch = g.Branch
		sess.Commit = g.Commit
	}
	var err error
	if !bump {
		err = s.db.UpsertSessionKeepLastSeen(r.Context(), sess)
	} else {
		err = s.db.UpsertSession(r.Context(), sess)
	}
	if err == nil && pid >= ptyTagBase {
		// The row exists now: give it the project / parent / brief it was
		// spawned with at once (a no-op after the first time), so whoever
		// started it sees them without waiting for the discovery tick.
		s.applyPTYProjects(r.Context())
	}
	return err
}

// hideHeadless is the hide_headless setting (its default when unreadable).
func (s *Server) hideHeadless(ctx context.Context) bool {
	cfg, _ := settings.Load(ctx, s.db)
	return cfg.HideHeadless
}

func (s *Server) handleSessionEnd(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// A session that ends before ccdash ever saw it never ran a turn:
	// `claude mcp list` and other subcommands fire only SessionEnd and
	// write no transcript. Don't create a row for it.
	if p.SessionID == "" || !s.db.SessionExists(r.Context(), p.SessionID) {
		writeOK(w, nil)
		return
	}
	// Closing a session isn't activity either (often it was only opened
	// to look at it).
	s.ensureSessionAt(r, p, model.StatusStopped, false, false)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventSessionEnd,
		Summary:   "session ended",
		Payload:   raw,
	})
	writeOK(w, nil)
}

func (s *Server) handleUserPrompt(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSessionAt(r, p, model.StatusActive, true, true) // a prompt is what moves last_seen
	_ = s.db.ClearAttention(r.Context(), p.SessionID, "")
	_ = s.db.SetWait(r.Context(), p.SessionID, "", "") // the declaration answered
	// Title a new session at its first prompt (discovery would only get to
	// it on its next scan, ~10 s later).
	_ = s.db.SetTitleIfEmpty(r.Context(), p.SessionID, discovery.CleanTitle(p.Prompt))
	summary := truncate(strings.TrimSpace(p.Prompt), 200)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventUserPrompt,
		Summary:   summary,
		Payload:   raw,
	})
	writeOK(w, nil)
}

func (s *Server) handlePreTool(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusActive)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventPreTool,
		Tool:      p.ToolName,
		Summary:   summarizeToolInput(p.ToolName, p.ToolInput),
		Payload:   raw,
	})
	s.attentionFromPreTool(r.Context(), p)
	writeOK(w, nil)
}

func (s *Server) handlePostTool(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusActive)
	summary := summarizeToolInput(p.ToolName, p.ToolInput)
	if p.DurationMS > 0 {
		summary = fmt.Sprintf("%s (%dms)", summary, p.DurationMS)
	}
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventPostTool,
		Tool:      p.ToolName,
		Summary:   summary,
		Payload:   raw,
	})
	if err := s.db.ResolvePendingByToolUseID(r.Context(), p.SessionID, p.ToolUseID, model.ApprovalResolved); err != nil {
		log.Printf("resolve approval: %v", err)
	}
	// PermissionRequest hooks don't carry tool_use_id, so the call above only
	// matches when we got lucky. Fall back to closing the oldest pending
	// approval with the same session+tool — that's almost always the one.
	_ = s.db.ResolveOldestPendingForTool(r.Context(), p.SessionID, p.ToolName, model.ApprovalResolved)
	s.attentionFromPostTool(r.Context(), p)
	writeOK(w, nil)
}

func (s *Server) handlePostToolFailure(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusActive)
	summary := p.ToolName
	if p.Error != "" {
		summary = fmt.Sprintf("%s: %s", p.ToolName, truncate(p.Error, 200))
	}
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventPostToolFailure,
		Tool:      p.ToolName,
		Summary:   summary,
		Payload:   raw,
	})
	_ = s.db.ResolvePendingByToolUseID(r.Context(), p.SessionID, p.ToolUseID, model.ApprovalFailed)
	_ = s.db.ResolveOldestPendingForTool(r.Context(), p.SessionID, p.ToolName, model.ApprovalFailed)
	s.attentionFromPostTool(r.Context(), p)
	writeOK(w, nil)
}

// handlePermissionRequest holds the hook response open for up to 25s waiting
// for a TUI operator decision. If one arrives we return the appropriate
// hookSpecificOutput JSON so Claude obeys (allow/deny without prompting). If
// nothing arrives we let the request fall through with an empty body so
// Claude shows its own interactive prompt — exactly the pre-Phase-2
// behavior.
// dialogTools are the tools whose permission prompt is their own dialog
// (see handlePermissionRequest). The portal's DIALOG_TOOLS mirrors it.
var dialogTools = map[string]bool{"AskUserQuestion": true, "ExitPlanMode": true}

func (s *Server) handlePermissionRequest(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusActive)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventPermissionRequest,
		Tool:      p.ToolName,
		Summary:   summarizeToolInput(p.ToolName, p.ToolInput),
		Payload:   raw,
	})
	// AskUserQuestion / ExitPlanMode "ask permission" only because they need
	// the operator: their dialog is the question / the plan approval itself,
	// which the TUI's live pane and the portal's cards drive directly. An
	// approval row would show the same thing twice (and allowing it answers
	// nothing), so let Claude show its own dialog at once.
	if dialogTools[p.ToolName] {
		writeOK(w, nil)
		return
	}
	id, err := s.db.InsertApproval(r.Context(), &model.Approval{
		SessionID: p.SessionID,
		Tool:      p.ToolName,
		ToolUseID: p.ToolUseID,
		ToolInput: p.ToolInput,
		Status:    model.ApprovalPending,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	// Secure-preset / explicit opt-out: if the operator turned approval
	// blocking off, return immediately so Claude shows its own prompt as
	// it would without ccdash. The pending row stays in the DB so the
	// dashboard still surfaces it for visibility, but the discovery loop
	// will sweep it to 'timeout' shortly.
	cfg, _ := settings.Load(r.Context(), s.db)
	if !cfg.ApproveEnabled {
		writeOK(w, nil)
		return
	}

	ch := make(chan approvalDecision, 1)
	s.pendingMu.Lock()
	s.pending[id] = ch
	s.pendingMu.Unlock()
	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, id)
		s.pendingMu.Unlock()
	}()

	const decideWindow = 25 * time.Second // Claude's hook timeout is 30s; leave headroom.
	select {
	case d := <-ch:
		status := model.ApprovalApproved
		if d.Behavior == "deny" {
			status = model.ApprovalDenied
		}
		_ = s.db.UpdateApprovalStatus(r.Context(), id, status, d.Reason)
		decision := map[string]any{"behavior": d.Behavior}
		if hookAgent(r) == "" || d.Behavior == "deny" {
			decision["message"] = d.Reason
		}
		// Codex refuses a reply that carries updatedPermissions.
		if d.Keep && d.Behavior == "allow" && hookAgent(r) == "" {
			decision["updatedPermissions"] = []map[string]any{{
				"rule":  ruleFor(p.ToolName, p.ToolInput),
				"scope": "session",
			}}
		}
		writeOK(w, map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName": "PermissionRequest",
				"decision":      decision,
			},
		})
	case <-time.After(decideWindow):
		_ = s.db.UpdateApprovalStatus(r.Context(), id, model.ApprovalTimeout, "ccdash: no decision within 25s")
		writeOK(w, nil)
	case <-r.Context().Done():
		// Claude gave up. Leave status as pending; the discovery loop will
		// timeout-sweep it.
	}
}

// handleApprovalDecide accepts POST /approvals/<id>/decide with body
// {"behavior":"allow|deny","reason":"..."} and routes it to the matching
// PermissionRequest goroutine. Returns 410 if no handler is waiting (the
// approval was already resolved or timed out).
func (s *Server) handleApprovalDecide(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/approvals/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[1] != "decide" {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	var body struct {
		Behavior string `json:"behavior"`
		Reason   string `json:"reason"`
		Keep     bool   `json:"keep"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&body); err != nil {
		http.Error(w, "bad body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if body.Behavior != "allow" && body.Behavior != "deny" {
		http.Error(w, "behavior must be 'allow' or 'deny'", http.StatusBadRequest)
		return
	}
	s.pendingMu.Lock()
	ch, ok := s.pending[id]
	s.pendingMu.Unlock()
	if !ok {
		http.Error(w, "no pending hold for that id (already resolved or timed out)", http.StatusGone)
		return
	}
	select {
	case ch <- approvalDecision{Behavior: body.Behavior, Reason: body.Reason, Keep: body.Keep}:
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		http.Error(w, "decision already accepted", http.StatusConflict)
	}
}

// ruleFor builds a Claude permission rule for the given tool / input. For
// Bash we glob on the first whitespace-separated token of the command so
// subsequent variants of the same command (`git status` → `git diff` →
// `git log`) don't re-prompt; for everything else we allow the whole tool
// kind, which is what matches Claude's own "always allow this tool"
// shortcut.
func ruleFor(tool string, input json.RawMessage) string {
	if tool == "Bash" && len(input) > 0 {
		var m struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(input, &m); err == nil {
			cmd := strings.TrimSpace(m.Command)
			if cmd != "" {
				if i := strings.IndexAny(cmd, " \t"); i > 0 {
					return fmt.Sprintf("Bash(%s *)", cmd[:i])
				}
				return fmt.Sprintf("Bash(%s)", cmd)
			}
		}
		return "Bash"
	}
	return tool
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusIdle)
	wait, note, _ := s.db.TurnWait(r.Context(), p.SessionID)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventStop,
		Summary:   "stop",
		Payload:   raw,
	})
	// A `claude -p` run finishing isn't a reply anyone waits for.
	if !model.Headless(headerVal(r, "X-Ccdash-Entrypoint")) {
		kind, reason := stopAttention(wait, note)
		_ = s.db.SetAttention(r.Context(), p.SessionID, kind, reason)
	}
	writeOK(w, nil)
}

// handleStopFailure: the turn ended on an API error instead of a Stop
// (Claude Code's StopFailure hook). A login error flags the session for
// the operator (login.go); any other ends the turn like a Stop.
func (s *Server) handleStopFailure(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.ensureSession(r, p, model.StatusIdle)
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventStop,
		Summary:   truncate("stop failure: "+p.Error, 80),
		Payload:   raw,
	})
	if model.Headless(headerVal(r, "X-Ccdash-Entrypoint")) {
		writeOK(w, nil)
		return
	}
	if p.Error == "authentication_failed" {
		s.noteLoginFailure(r.Context(), p.SessionID, time.Time{})
	} else {
		_ = s.db.SetAttention(r.Context(), p.SessionID, model.AttentionDone, "")
	}
	writeOK(w, nil)
}

func (s *Server) handleSubagentStop(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventSubagentStop,
		Summary:   "subagent stop",
		Payload:   raw,
	})
	writeOK(w, nil)
}

func (s *Server) handleNotification(w http.ResponseWriter, r *http.Request) {
	p, raw, err := readPayload(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	_, _ = s.db.AppendEvent(r.Context(), &model.Event{
		SessionID: p.SessionID,
		EventType: model.EventNotification,
		Summary:   "notification",
		Payload:   raw,
	})
	s.attentionFromNotification(r.Context(), p)
	writeOK(w, nil)
}

// headerVal returns the header value or "" if it's empty or an unfilled
// `${VAR}` interpolation placeholder (which can occur when the corresponding
// env var was not set at the time Claude Code emitted the hook).
func headerVal(r *http.Request, key string) string {
	v := strings.TrimSpace(r.Header.Get(key))
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
		return ""
	}
	return v
}

func summarizeToolInput(tool string, input json.RawMessage) string {
	if len(input) == 0 {
		return tool
	}
	// Defensive: redact again before computing the human-readable summary
	// in case the caller skipped the payload-level pass.
	input = redact.JSON(input)
	var m map[string]any
	if err := json.Unmarshal(input, &m); err != nil {
		return tool
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				if str, ok := v.(string); ok && str != "" {
					return str
				}
			}
		}
		return ""
	}
	switch tool {
	case "Bash":
		return truncate(pick("command"), 200)
	case "Edit", "Write", "Read":
		return pick("file_path")
	case "Glob", "Grep":
		return pick("pattern", "query")
	case "WebFetch", "WebSearch":
		return pick("url", "query")
	}
	if s := pick("file_path", "command", "url", "query", "pattern"); s != "" {
		return truncate(s, 200)
	}
	return tool
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // never split a character
		n--
	}
	return s[:n] + "..."
}

// --- Remote-mode API (internal/store.Remote's server side) -----------------

func decodeJSONBody(r *http.Request, v any) error {
	defer r.Body.Close()
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v); err != nil {
		return fmt.Errorf("decode request body: %w", err)
	}
	return nil
}

func writeJSONStatus(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body == nil {
		_, _ = w.Write([]byte("{}"))
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) handleAPISessions(w http.ResponseWriter, r *http.Request) {
	archived := r.URL.Query().Get("archived") == "1"
	ss, err := s.db.ListSessions(r.Context(), archived)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, hubcfg.WithLetter(ss))
}

func (s *Server) handleAPIApprovals(w http.ResponseWriter, r *http.Request) {
	as, err := s.db.ListPendingApprovals(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, as)
}

func (s *Server) handleAPIArchive(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Archived bool `json:"archived"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetArchived(r.Context(), id, body.Archived); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

// handleAPIColor: {"color":"#rrggbb"} sets the session's color, "random"
// re-rolls it against the running sessions, "" clears it.
func (s *Server) handleAPIColor(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Color string `json:"color"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if body.Color != "" && body.Color != db.ColorRandom && !model.ValidColor(body.Color) {
		writeErr(w, http.StatusBadRequest, errors.New(`color must be "#rrggbb", "random" or ""`))
		return
	}
	if err := s.db.SetColor(r.Context(), r.PathValue("id"), strings.ToLower(body.Color)); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPILater(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Later bool `json:"later"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetLater(r.Context(), r.PathValue("id"), body.Later); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPIGrid(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Grid bool `json:"grid"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetGrid(r.Context(), r.PathValue("id"), body.Grid); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPIFavorite(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Favorite bool `json:"favorite"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetFavorite(r.Context(), id, body.Favorite); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPITitle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Title string `json:"title"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetCustomTitle(r.Context(), id, body.Title); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPIGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Group string `json:"group"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetUserGroup(r.Context(), id, body.Group); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPIProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Project string `json:"project"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.db.SetProject(r.Context(), id, strings.TrimSpace(body.Project)); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

func (s *Server) handleAPIProjects(w http.ResponseWriter, r *http.Request) {
	ps, err := s.db.ListProjects(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, ps)
}

// handleAPIProjectRename: {"from", "to"}; renaming onto an existing
// project merges into it.
func (s *Server) handleAPIProjectRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	from, to := strings.TrimSpace(body.From), strings.TrimSpace(body.To)
	if from == "" || to == "" {
		http.Error(w, "from and to are required", http.StatusBadRequest)
		return
	}
	if err := s.db.RenameProject(r.Context(), from, to); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

// handleAPIProjectOrder: {"project", "delta"} moves one project; {"order":
// [names]} puts those first in that order.
func (s *Server) handleAPIProjectOrder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string   `json:"project"`
		Delta   int      `json:"delta"`
		Order   []string `json:"order"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var err error
	switch {
	case len(body.Order) > 0:
		err = s.db.SetProjectOrder(r.Context(), body.Order)
	case body.Project != "":
		err = s.db.MoveProject(r.Context(), body.Project, body.Delta)
	default:
		http.Error(w, "project+delta or order is required", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeOK(w, nil)
}

// handleAPIProjectColor: {"project": name, "color": "#rrggbb" | "random"}.
func (s *Server) handleAPIProjectColor(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		Color   string `json:"color"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	body.Project = strings.TrimSpace(body.Project)
	if body.Project == "" || (body.Color != db.ColorRandom && !model.ValidColor(body.Color)) {
		http.Error(w, "project and a #rrggbb color (or \"random\") are required", http.StatusBadRequest)
		return
	}
	if err := s.db.SetProjectColor(r.Context(), body.Project, body.Color); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}

// handleAPITitles kicks off batch title generation on the collector host
// (summarize.KickoffTitles; the summary_enabled gate is enforced inside). Body: {"sessionIds": ["...", ...]}.
func (s *Server) handleAPITitles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionIDs []string `json:"sessionIds"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	err := summarize.KickoffTitles(r.Context(), s.db, body.SessionIDs)
	switch {
	case errors.Is(err, summarize.ErrDisabled):
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	case errors.Is(err, summarize.ErrNoSessions):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSONStatus(w, http.StatusAccepted, nil)
}

// transcriptEnvelope mirrors store.Remote's decoding side.
type transcriptEnvelope struct {
	Mtime string `json:"mtime"`
	Size  int64  `json:"size"`
	Data  string `json:"data,omitempty"`
	// Whole: a tail that holds everything there is to show, so a client
	// offers no older history. Absent = there is more, or the collector is
	// older than the field.
	Whole bool `json:"whole,omitempty"`
}

// handleAPITranscript serves tail/full/stat reads of a session's transcript.
// The path always comes from the DB row keyed by the {id} in the URL — never
// from a client-supplied path — so there's no way to walk this into an
// arbitrary file on the collector host.
func (s *Server) handleAPITranscript(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok, err := s.db.GetSession(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !ok || sess.TranscriptPath == "" {
		http.NotFound(w, r)
		return
	}
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "tail"
	}
	switch mode {
	case "stat":
		fi, err := os.Stat(sess.TranscriptPath)
		if os.IsNotExist(err) {
			// Not written yet: nothing to show, which is not a failed read.
			http.NotFound(w, r)
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeOK(w, transcriptEnvelope{Mtime: fi.ModTime().UTC().Format(time.RFC3339Nano), Size: fi.Size()})
	case "full":
		data, err := transcript.ReadAll(sess.TranscriptPath)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		mtime, size := statOrZero(sess.TranscriptPath)
		writeOK(w, transcriptEnvelope{
			Mtime: mtime.UTC().Format(time.RFC3339Nano),
			Size:  size,
			Data:  base64.StdEncoding.EncodeToString(data),
		})
	case "tail":
		budget := int64(256 * 1024)
		if v := r.URL.Query().Get("bytes"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				budget = n
			}
		}
		tail, err := transcript.ReadTail(sess.TranscriptPath, budget)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		// ?lines=N keeps only the last N JSONL records of that tail (a
		// machine reader that wants "the latest few messages").
		if v := r.URL.Query().Get("lines"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				last := transcript.LastLines(tail.Data, n)
				tail.Whole = tail.Whole && len(last) == len(tail.Data)
				tail.Data = last
			}
		}
		writeOK(w, transcriptEnvelope{
			Mtime: tail.Mtime.UTC().Format(time.RFC3339Nano),
			Size:  tail.Size,
			Data:  base64.StdEncoding.EncodeToString(tail.Data),
			Whole: tail.Whole,
		})
	default:
		http.Error(w, "unknown mode (want tail, full, or stat)", http.StatusBadRequest)
	}
}

func statOrZero(path string) (time.Time, int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}, 0
	}
	return fi.ModTime(), fi.Size()
}

func (s *Server) handleAPISettingsList(w http.ResponseWriter, r *http.Request) {
	all, err := s.db.AllSettings(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Project onto the known key set: absent keys come back as "" so remote
	// settings.Load applies its defaults, and internal/legacy rows don't
	// leak into the payload.
	out := make(map[string]string, len(settings.AllKeys()))
	for _, key := range settings.AllKeys() {
		out[key] = all[key]
	}
	writeOK(w, out)
}

func (s *Server) handleAPISettingSet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	var body struct {
		Value string `json:"value"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// This route is how a remote-mode client (ccdash -r: anyone holding
	// the token, from another machine) writes settings. A key that runs a
	// command here, or that feeds every child session, is changed on the
	// machine itself only — the local TUI and CLI write the DB directly.
	if settings.LocalOnly(key) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("%s can only be changed on the machine itself (its own TUI, or the ccdash CLI there)", key))
		return
	}
	if err := s.db.SetSetting(r.Context(), key, body.Value); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, nil)
}
