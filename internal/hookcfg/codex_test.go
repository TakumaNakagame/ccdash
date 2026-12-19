package hookcfg

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/paths"
)

func TestCodexHooks(t *testing.T) {
	var agent, entry string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent, entry = r.Header.Get("X-Ccdash-Agent"), r.Header.Get("X-Ccdash-Entrypoint")
		if r.URL.Path == "/hooks/permission-request" {
			io.WriteString(w, `{"decision":"x"}`)
		}
	}))
	defer srv.Close()
	in := newInstall(t, srv.URL)
	foreign := map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "mine"}}}}}}
	if err := writeSettings(in.Path, foreign); err != nil {
		t.Fatal(err)
	}
	if changed, err := in.ApplyCodex(); err != nil || !changed {
		t.Fatalf("apply = %v, %v", changed, err)
	}
	if changed, err := in.ApplyCodex(); err != nil || changed {
		t.Errorf("a second apply changed the file (Codex would ask to trust it again): %v, %v", changed, err)
	}
	hooks := loadHooks(t, in.Path)
	for _, e := range codexEvents {
		if h := handlerOf(t, hooks, e); h["type"] != "command" {
			t.Errorf("%s: %v", e, h)
		}
	}
	if n := len(hooks["Stop"].([]any)); n != 2 {
		t.Errorf("Stop has %d entries, want the operator's and ours", n)
	}

	// The permission request waits for the collector's answer and prints it.
	cmd := exec.Command("sh", "-c", handlerOf(t, hooks, "PermissionRequest")["command"].(string))
	cmd.Env = append(cmd.Environ(), "CLAUDE_CODE_ENTRYPOINT=cli")
	cmd.Stdin = strings.NewReader(`{}`)
	out, err := cmd.Output()
	if err != nil || string(out) != `{"decision":"x"}` || agent != "codex" || entry != "" {
		t.Errorf("permission hook: %q, %v (agent %q, entrypoint %q)", out, err, agent, entry)
	}
	srv.Close()
	cmd = exec.Command("sh", "-c", handlerOf(t, hooks, "PermissionRequest")["command"].(string))
	cmd.Stdin = strings.NewReader(`{}`)
	if out, err := cmd.Output(); err != nil || len(out) != 0 {
		t.Errorf("collector down: %q, %v; want silence and exit 0", out, err)
	}

	if err := in.RemoveCodex(); err != nil {
		t.Fatal(err)
	}
	if h := loadHooks(t, in.Path); len(h) != 1 || len(h["Stop"].([]any)) != 1 {
		t.Errorf("after removal: %v", h)
	}
	if _, err := paths.HookScriptPath(); err != nil {
		t.Fatal(err)
	}
}
