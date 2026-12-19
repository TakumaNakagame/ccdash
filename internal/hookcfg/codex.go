package hookcfg

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/TakumaNakagame/ccdash/internal/auth"
	"github.com/TakumaNakagame/ccdash/internal/codex"
	"github.com/TakumaNakagame/ccdash/internal/paths"
)

// codexEvents are the hooks Codex has a use for here. It names events and
// stdin fields like Claude Code does, so they go to the same endpoints.
var codexEvents = []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Stop"}

// codexTimeouts: Codex allows a SessionEnd hook 3 s at most.
var codexTimeouts = map[string]int{"SessionEnd": 3, "PermissionRequest": blockingTimeoutSecs}

// DefaultCodexInstall is the Install for Codex's user hooks file.
func DefaultCodexInstall() (*Install, error) {
	home, err := codex.Home()
	if err != nil {
		return nil, err
	}
	return &Install{
		BaseURL: fmt.Sprintf("http://%s:%d", paths.DefaultHost, paths.DefaultPort),
		Path:    filepath.Join(home, "hooks.json"),
	}, nil
}

// ApplyCodex merges ccdash's hooks into Codex's hooks.json, keeping every
// other entry. Codex runs a new or changed hook only after the operator
// trusts it in Codex itself; ccdash doesn't do that for them.
func (in *Install) ApplyCodex() (bool, error) {
	if _, err := auth.LoadOrCreate(); err != nil { // hook.sh reads the file
		return false, fmt.Errorf("load auth token: %w", err)
	}
	cfg, err := readSettings(in.Path)
	if err != nil {
		return false, err
	}
	script, err := paths.HookScriptPath()
	if err != nil {
		return false, err
	}
	token, err := paths.TokenPath()
	if err != nil {
		return false, err
	}
	before, _ := json.Marshal(cfg)
	hooks, _ := cfg["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for _, event := range codexEvents {
		timeout := commandTimeoutSecs
		if t, ok := codexTimeouts[event]; ok {
			timeout = t
		}
		hooks[event] = mergeEvent(hooks[event], map[string]any{"hooks": []any{map[string]any{
			"type":    "command",
			"command": "CCDASH_HOOK_AGENT=codex " + shellQuote(script) + " " + Endpoints[event],
			"timeout": timeout,
		}}})
	}
	cfg["hooks"] = hooks
	if in.DryRun {
		buf, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Println(string(buf))
		return false, nil
	}
	if err := writeHookScript(script, token, in.BaseURL); err != nil {
		return false, fmt.Errorf("write hook script: %w", err)
	}
	after, _ := json.Marshal(cfg)
	if string(before) == string(after) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(in.Path), 0o700); err != nil {
		return false, err
	}
	return true, writeSettings(in.Path, cfg)
}

// CodexStale reports whether Codex's hooks at path are ccdash's but hook.sh
// isn't the current one: a machine with only Codex has nothing else that
// would bring it up to date after an update.
func CodexStale(path string) bool {
	cfg, err := readSettings(path)
	if err != nil {
		return false
	}
	hooks, _ := cfg["hooks"].(map[string]any)
	ours := false
	for _, v := range hooks {
		arr, _ := v.([]any)
		for _, item := range arr {
			ours = ours || isManagedEntry(item)
		}
	}
	if !ours {
		return false
	}
	script, err := paths.HookScriptPath()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(script)
	return err != nil || !scriptCurrent(b)
}

// RemoveCodex takes ccdash's hooks out of Codex's hooks.json. hook.sh stays:
// Claude Code's hooks may use it.
func (in *Install) RemoveCodex() error {
	cfg, err := readSettings(in.Path)
	if err != nil {
		return err
	}
	hooks, _ := cfg["hooks"].(map[string]any)
	if hooks == nil {
		return nil
	}
	for event := range hooks {
		hooks[event] = removeManagedFromEvent(hooks[event])
		if arr, ok := hooks[event].([]any); ok && len(arr) == 0 {
			delete(hooks, event)
		}
	}
	return writeSettings(in.Path, cfg)
}
