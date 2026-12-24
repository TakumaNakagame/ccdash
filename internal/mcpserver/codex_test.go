package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/store"
)

// TestCodexMode: a Codex session gets two tools and no way to read another
// session; it is told apart by its PTY's tag alone.
func TestCodexMode(t *testing.T) {
	var waits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/pty/" || r.URL.Path == "/pty":
			io.WriteString(w, `[{"key":"pid-5","alive":true,"pid":5,"tag":77},{"key":"cx-1","alive":true,"pid":5,"tag":77},{"key":"cl-1","alive":true,"pid":6,"tag":78}]`)
		case r.URL.Path == "/api/sessions":
			io.WriteString(w, `[{"session_id":"cx-1","num":1,"agent":"codex","cwd":"/w","status":"active"},{"session_id":"cl-1","num":2,"cwd":"/w","status":"idle"}]`)
		case strings.HasSuffix(r.URL.Path, "/wait"):
			b, _ := io.ReadAll(r.Body)
			waits = append(waits, r.URL.Path+" "+string(b))
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	s := New(store.NewRemote(srv.URL, "x"), "test", false).WithCodex(77)
	var names []string
	for _, tl := range s.tools() {
		names = append(names, tl["name"].(string))
	}
	if strings.Join(names, ",") != strings.Join(codexToolNames, ",") {
		t.Errorf("tools = %v", names)
	}
	if n := len([]rune(s.instructions())); n > InstructionsMax {
		t.Errorf("instructions: %d characters", n)
	}
	for _, name := range []string{"get_session", "list_sessions", "overview", "start_session", "list_tasks", "open_file", "my_sessions"} {
		if _, err := s.call(ctx, name, json.RawMessage(`{"session":"2"}`)); err == nil || !strings.Contains(err.Error(), "not available to a Codex session") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// It may write to a session it knows the ref of; the result says
	// nothing about what that session is.
	if out, err := s.call(ctx, "tell_session", json.RawMessage(`{"session":"2","text":"hi"}`)); err != nil || strings.Contains(out, "peer") {
		t.Errorf("tell_session to another session: %v %s", err, out)
	}
	// Naming another session doesn't set that one's status.
	if _, err := s.call(ctx, "set_status", json.RawMessage(`{"status":"report","note":"done","session":"cl-1"}`)); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || !strings.HasPrefix(waits[0], "/api/sessions/cx-1/wait ") {
		t.Errorf("status written: %q", waits)
	}
	if _, err := New(store.NewRemote(srv.URL, "x"), "test", false).WithCodex(99).call(ctx, "set_status", json.RawMessage(`{"status":"report","note":"x"}`)); err == nil {
		t.Error("an unknown tag must fail, not fall back to some other session")
	}
}
