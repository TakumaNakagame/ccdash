package server

import (
	"encoding/json"
	"os/exec"

	"github.com/TakumaNakagame/ccdash/internal/attach"
	"github.com/TakumaNakagame/ccdash/internal/claudecfg"
)

// newPTYCommand builds the child for POST /pty/start: claude through the
// login shell, with ccdash's own MCP tools (sessionMCPArgs). A variable so
// tests can substitute a shell instead of the real claude binary.
var newPTYCommand = func(args ...string) *exec.Cmd {
	return attach.ViaShell(append(sessionMCPArgs(), args...)...)
}

// sessionMCPArgs makes sure a claude ccdash starts can declare its status
// and write to other sessions (docs/decisions/0021): on a machine where
// nobody ran `ccdash setup`, a child could be started but had no way to
// report back, and nothing showed it. The server is named on the command
// line only when the operator's config has none, so theirs (--read-only …)
// wins; no file is changed. Both tools run without a permission prompt: a
// report that waits for an approval is a report that doesn't arrive, and a
// message is never an approval on the receiving side.
//
// Each flag takes a list, so its value is joined with "=": as an argument
// of its own it would swallow the prompt that follows.
func sessionMCPArgs() []string {
	args := []string{"--allowedTools=mcp__ccdash__set_status,mcp__ccdash__tell_session"}
	exe := ccdashExe()
	path, err := claudecfg.Path()
	if exe == "" || err != nil || claudecfg.HasMCPServer(path, "ccdash") {
		return args
	}
	b, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"ccdash": map[string]any{"type": "stdio", "command": exe, "args": []string{"mcp"}},
	}})
	if err != nil {
		return args
	}
	return append(args, "--mcp-config="+string(b))
}
