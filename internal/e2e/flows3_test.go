package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// F13: restarting the collector keeps the hosted sessions: the next
// collector resumes each one (claude --resume <id>) under the same key,
// and it still answers.
func TestFlowRestartResumes(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key, id := s.idleSession("survive a restart\n@say before", nil)
	// A turn still running when the collector restarts.
	s.input(key, map[string]any{"text": "busy\n@sleep 60s", "submit": true})
	eventually(t, 10*time.Second, "working", func() bool {
		r, _ := s.sessionByID(id)
		return r.Status == "active"
	})
	s.postOK("/api/restart", map[string]any{"when": "now", "by": "e2e"})
	eventually(t, 30*time.Second, "claude resumed after the restart", func() bool {
		b, _ := os.ReadFile(s.argsLog)
		return strings.Contains(string(b), `"--resume","`+id+`"`)
	})
	s.waitHealthy()
	eventually(t, 20*time.Second, "the session is hosted again under its id", func() bool {
		code, b := s.do(http.MethodGet, "/pty/", nil)
		return code == 200 && strings.Contains(string(b), `"key":"`+id+`"`)
	})
	_ = key
	// The resumed claude waits for input: no longer "working" at once,
	// not after the next discovery scan. (The new collector's first scan
	// may briefly call it stopped before the resumed claude has written
	// its session file; the scan after fixes that.)
	eventually(t, 4*time.Second, "resumed session not working", func() bool {
		r, ok := s.sessionByID(id)
		return ok && r.Status != "active"
	})
	s.input(id, map[string]any{"text": "after\n@say answered after the restart", "submit": true})
	eventually(t, 20*time.Second, "answers after the restart", func() bool {
		return strings.Contains(s.transcriptText(id), "answered after the restart")
	})
}

// F14: generated titles — POST /api/titles runs `claude -p` (fakeclaude's
// print mode) and the row gets the title; it never shows as a session.
func TestFlowGeneratedTitle(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, id := s.idleSession("something to title", nil)
	s.postOK("/api/titles", map[string]any{"sessionIds": []string{id}})
	eventually(t, 30*time.Second, "generated title on the row", func() bool {
		r := s.rawSession(id)
		g, _ := r["gen_title"].(string)
		return strings.HasPrefix(g, "fake title ")
	})
	if n := len(s.sessions()); n != 1 {
		t.Errorf("%d sessions: the title run showed up as a session", n)
	}
}

// F15: what the portal reads of a device's files, through the hub: upload
// (the chat's attach), the file pane (list + read in the session's cwd),
// the diff review, the skills list, the directory picker, the device info.
func TestFlowDeviceFilesThroughHub(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	s := newStack(t, joined(h, "files-dev"))
	h.online(s.deviceID)
	dev := "/api/d/" + s.deviceID
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = s.work()
		cmd.Env = append(s.env, "GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid", "GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(s.work(), "README.md"), []byte("# hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-qm", "init")
	if err := os.WriteFile(filepath.Join(s.work(), "README.md"), []byte("# hello\nchanged line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, id := s.idleSession("files", nil)

	get := func(path string) string {
		code, b := h.do(http.MethodGet, dev+path, nil)
		if code != 200 {
			t.Errorf("GET %s: %d %s", path, code, b)
		}
		return string(b)
	}
	if b := get("/hub/fs/list?session=" + id + "&dir="); !strings.Contains(b, "README.md") {
		t.Errorf("file pane list lacks README.md: %s", tail(b, 500))
	}
	if b := get("/hub/fs/read?session=" + id + "&path=README.md"); !strings.Contains(b, "changed line") {
		t.Errorf("file pane read: %s", tail(b, 500))
	}
	// Only what changed since the session began is its own.
	now := time.Now().Add(time.Second)
	if err := os.Chtimes(filepath.Join(s.work(), "README.md"), now, now); err != nil {
		t.Fatal(err)
	}
	if b := get("/hub/fs/session?session=" + id); !strings.Contains(b, `"path":"README.md"`) {
		t.Errorf("the session's own files lack the changed README.md: %s", tail(b, 500))
	}
	if code, b := h.do(http.MethodPost, dev+"/hub/fs/resolve", map[string]any{"session": id, "refs": []string{"README.md:2", "nope.md"}}); code != 200 || !strings.Contains(string(b), `"line":2`) || strings.Contains(string(b), "nope") {
		t.Errorf("resolve: %d %s", code, b)
	}
	if b := get("/hub/git/diff?session=" + id); !strings.Contains(b, "changed line") {
		t.Errorf("diff review: %s", tail(b, 500))
	}
	get("/hub/git/status?session=" + id)
	get("/hub/skills?session=" + id)
	get("/hub/info")

	req, _ := http.NewRequest(http.MethodPost, h.url+dev+"/hub/upload", bytes.NewReader([]byte("\x89PNG\r\n\x1a\nfake")))
	req.Header.Set("Content-Type", "image/png")
	req.Header.Set("X-Filename", "shot.png")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var up struct {
		Path string `json:"path"`
	}
	if resp.StatusCode != 200 || json.Unmarshal(b, &up) != nil || up.Path == "" {
		t.Fatalf("upload: %d %s", resp.StatusCode, b)
	}
	if st, err := os.Stat(up.Path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("uploaded file %s: %v %v", up.Path, st, err)
	}
	// The chat pastes the path into claude.
	h.do(http.MethodPost, dev+"/pty/"+id+"/input", map[string]any{"text": up.Path, "paste": true, "submit": true})
	eventually(t, 15*time.Second, "claude got the pasted path", func() bool {
		return strings.Contains(s.transcriptText(id), filepath.Base(up.Path))
	})
}
