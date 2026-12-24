package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSessionMCPArgs: a machine without ccdash in Claude Code's config gets
// it on the command line, in one argument; the operator's own entry wins.
func TestSessionMCPArgs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	old := ccdashExe
	ccdashExe = func() string { return "/opt/cc dash/ccdash" }
	t.Cleanup(func() { ccdashExe = old })
	allow := "--allowedTools=mcp__ccdash__set_status,mcp__ccdash__tell_session"

	args := sessionMCPArgs()
	if len(args) != 2 || args[0] != allow || !strings.HasPrefix(args[1], "--mcp-config=") {
		t.Fatalf("args = %q", args)
	}
	var cfg struct {
		McpServers map[string]struct {
			Command string
			Args    []string
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(args[1], "--mcp-config=")), &cfg); err != nil {
		t.Fatal(err)
	}
	if s := cfg.McpServers["ccdash"]; s.Command != "/opt/cc dash/ccdash" || len(s.Args) != 1 || s.Args[0] != "mcp" {
		t.Errorf("server = %+v", s)
	}
	for _, body := range []string{`{"mcpServers":{"ccdash":{"command":"x","args":["mcp","--read-only"]}}}`, `{broken`} {
		if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if args := sessionMCPArgs(); len(args) != 1 || args[0] != allow {
			t.Errorf("with %s: %q", body, args)
		}
	}
}
