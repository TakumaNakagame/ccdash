package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/TakumaNakagame/ccdash/internal/attach"
	"github.com/TakumaNakagame/ccdash/internal/claudecfg"
	"github.com/TakumaNakagame/ccdash/internal/codex"
	"github.com/TakumaNakagame/ccdash/internal/discovery"
	"github.com/TakumaNakagame/ccdash/internal/gitinfo"
	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/settings"
)

// Codex sessions (docs/decisions/0016-codex-agent.md): how they are started,
// found on disk, and when ccdash may type into one.

// newCodexCommand builds the child for a Codex session; a variable like
// newPTYCommand, for tests.
var newCodexCommand = attach.CodexViaShell

// headerAgent is what hook.sh sends for an agent other than Claude Code.
const headerAgent = "X-Ccdash-Agent"

// codexNotReady is why nothing is typed into a Codex screen that isn't
// recognised as an empty prompt.
const codexNotReady = "the Codex screen isn't an empty prompt (a dialog, or something already typed)"

// agentFor is the agent a start runs: the request's for a new session, the
// row's for a resume — a transcript can only be continued by its own agent.
func (s *Server) agentFor(req ptyStartReq) (string, error) {
	if req.ResumeID != "" {
		if s.db == nil {
			return "", nil
		}
		x, ok, err := s.db.GetSession(context.Background(), req.ResumeID)
		if err != nil || !ok {
			return "", err
		}
		return x.Agent, nil
	}
	switch req.Agent {
	case "", "claude":
		return "", nil
	case model.AgentCodex:
		return model.AgentCodex, nil
	}
	return "", fmt.Errorf("agent must be claude or codex")
}

// ccdashExe is this binary's path, for the MCP server a Codex session runs;
// a variable for tests.
var ccdashExe = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe
}

// codexStartArgs is Codex's command line for req, or why ccdash won't start
// it. What Codex may do (sandbox, approvals) stays with the machine's own
// Codex config: a flag here would override limits the operator set there.
// A new session that names no model / effort takes the default_codex_*
// settings (default_model / default_effort name Claude's); a resume keeps its
// own.
func codexStartArgs(req ptyStartReq, cfg settings.Settings) ([]string, error) {
	switch {
	case req.Role != "":
		return nil, fmt.Errorf("a Codex session can't be an orchestrator")
	case req.PermissionMode != "" && req.PermissionMode != "manual":
		return nil, fmt.Errorf("permissionMode %s is Claude Code's; Codex follows the machine's own Codex config", req.PermissionMode)
	case req.Model != "" && !settings.ValidModel(req.Model):
		return nil, fmt.Errorf("model must be a model id (letters, digits and . _ - : [ ], at most 64, starting with a letter or digit)")
	case !codex.ValidEffort(req.Effort):
		return nil, fmt.Errorf("effort must be one of %s", strings.Join(codex.Efforts, ", "))
	}
	modelID, effort := req.Model, req.Effort
	if req.ResumeID == "" {
		if modelID == "" {
			modelID = cfg.DefaultCodexModel
		}
		if effort == "" {
			effort = cfg.DefaultCodexEffort
		}
	}
	trust := ""
	if req.Cwd != "" && claudecfg.Under(req.Cwd, cfg.TrustedDirs) {
		trust = req.Cwd // the operator's trusted_dirs, as pretrust does for claude
	}
	return codex.Args(req.ResumeID, modelID, effort, trust, ccdashExe(), req.Prompt), nil
}

// hookAgent is the agent that fired a hook.
func hookAgent(r *http.Request) string {
	if headerVal(r, headerAgent) == model.AgentCodex {
		return model.AgentCodex
	}
	return ""
}

func screenRows(e *ptyEntry) []string {
	rows, _, _, _ := e.snapshot()
	for i, r := range rows {
		rows[i] = strings.TrimRight(ansi.Strip(r), " ")
	}
	return rows
}

// promptUnsure reports a screen ccdash can't vouch for. Claude Code's
// dialogs are recognised (screenReason), so for it this is never true;
// Codex must show its empty prompt, since an Enter on a dialog ccdash
// doesn't know would answer it.
func promptUnsure(e *ptyEntry) bool {
	return e.agent == model.AgentCodex && !codex.ComposerEmpty(screenRows(e))
}

// refreshCodex lists the Codex sessions on disk, like refreshDiscovery does
// Claude Code's. Codex keeps no list of running processes, so only a session
// hosted here is known to be alive; its record says whether a turn runs.
func (s *Server) refreshCodex(ctx context.Context, now time.Time) {
	found, err := codex.Scan(ctx, "")
	if err != nil {
		log.Printf("discovery[codex]: %v", err)
		return
	}
	for kind, n := range codex.Unknown() {
		log.Printf("codex: %d record(s) of a kind ccdash doesn't know: %s", n, kind)
	}
	if len(found) == 0 {
		return
	}
	ignored, err := s.db.IgnoredIDs(ctx)
	if err != nil {
		log.Printf("discovery: ignored ids: %v", err)
		ignored = map[string]bool{}
	}
	cfg, _ := settings.Load(ctx, s.db)
	for _, d := range found {
		entrypoint := "cli"
		if d.Exec {
			entrypoint = "sdk-codex" // `codex exec`, filed away like `claude -p`
		}
		if s.discoverySkip(ctx, ignored, cfg.IgnoreDirs, d.SessionID, d.Cwd, entrypoint) {
			continue
		}
		s.titler.note(discovery.Discovered{SessionID: d.SessionID, Prompts: d.Prompts, LastModified: d.LastEntry})
		status := classifyStatus(d.LastEntry, now, "")
		s.ptyMu.Lock()
		e := s.ptyMap[d.SessionID]
		s.ptyMu.Unlock()
		if e != nil && e.sess.Alive() {
			status = model.StatusIdle
			if d.Busy {
				status = model.StatusActive
			}
		}
		g := gitinfo.Cached(ctx, d.Cwd)
		if err := s.db.UpsertDiscoveredSession(ctx, &model.Session{
			SessionID: d.SessionID, Agent: model.AgentCodex, Cwd: d.Cwd,
			Repo: g.Repo, Branch: g.Branch, Commit: g.Commit,
			Title: discovery.CleanTitle(d.Title), TranscriptPath: d.Path, Model: d.Model,
			LastSeen: d.LastPrompt, LastActivity: d.LastEntry, Status: status,
			Entrypoint: entrypoint, HideHeadless: cfg.HideHeadless,
		}); err != nil {
			log.Printf("discovery upsert %s: %v", d.SessionID, err)
		}
	}
}
