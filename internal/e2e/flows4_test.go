package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// F16: updating ccdash — the collector finds a newer release (a stand-in
// for GitHub's releases API serving a ccdash built as v99.0.0), installs it
// over its own binary after checking the .sha256, restarts by itself and
// comes back as v99.0.0. The stack runs its own copy of the binary.
func TestFlowSelfUpdate(t *testing.T) {
	t.Parallel()
	inShard(t)
	api := releasesAPI(t, false)
	defer api.Close()
	selfUpdateFlow(t, api)
}

// releaseV99 is this tree built as v99.0.0 (once per test binary).
var (
	releaseOnce sync.Once
	releaseBin  []byte
	releaseErr  error
)

func releaseV99(t *testing.T) []byte {
	t.Helper()
	releaseOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ccdash-e2e-release-")
		if err != nil {
			releaseErr = err
			return
		}
		defer os.RemoveAll(dir)
		_, here, _, _ := runtime.Caller(0)
		build := exec.Command("go", "build", "-o", filepath.Join(dir, "ccdash"),
			"-ldflags", "-X github.com/TakumaNakagame/ccdash/internal/buildinfo.Version=v99.0.0", "./cmd/ccdash")
		build.Dir = filepath.Join(filepath.Dir(here), "..", "..")
		if out, err := build.CombinedOutput(); err != nil {
			releaseErr = fmt.Errorf("%v\n%s", err, out)
			return
		}
		releaseBin, releaseErr = os.ReadFile(filepath.Join(dir, "ccdash"))
	})
	if releaseErr != nil {
		t.Fatalf("build the release: %v", releaseErr)
	}
	return releaseBin
}

// releasesAPI stands in for GitHub's releases API with v99.0.0 for this
// OS / arch; badSum serves a checksum that doesn't match.
func releasesAPI(t *testing.T, badSum bool) *httptest.Server {
	t.Helper()
	bin := releaseV99(t)
	asset := fmt.Sprintf("ccdash-%s-%s", runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(bin)
	if badSum {
		sum = sha256.Sum256([]byte("not the binary"))
	}
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v99.0.0", "assets": []map[string]string{
				{"name": asset, "browser_download_url": api.URL + "/dl/" + asset},
				{"name": asset + ".sha256", "browser_download_url": api.URL + "/dl/" + asset + ".sha256"},
			}})
		case r.URL.Path == "/dl/"+asset:
			_, _ = w.Write(bin)
		case r.URL.Path == "/dl/"+asset+".sha256":
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), asset)
		default:
			http.NotFound(w, r)
		}
	}))
	return api
}

// selfUpdateFlow is a stack on its own binary, updating from api.
func selfUpdateFlow(t *testing.T, api *httptest.Server) *stack {
	t.Helper()
	s := newStack(t, ownBinary(), withEnv("CCDASH_RELEASES_API="+api.URL+"/repos/TakumaNakagame/ccdash"))
	type state struct {
		Current, Latest, Installed string
		Available, Running         bool
	}
	read := func() state {
		// The collector restarts by itself during this test: a refused
		// connection is "not yet", not a failure.
		req, _ := http.NewRequest(http.MethodGet, s.url("/api/update"), nil)
		req.Header.Set("X-Ccdash-Token", s.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return state{}
		}
		defer resp.Body.Close()
		var st struct {
			Current   string `json:"current"`
			Latest    string `json:"latest"`
			Installed string `json:"installed"`
			Available bool   `json:"available"`
			Running   bool   `json:"running"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&st)
		return state{st.Current, st.Latest, st.Installed, st.Available, st.Running}
	}
	eventually(t, 20*time.Second, "v99.0.0 offered", func() bool {
		st := read()
		return st.Latest == "v99.0.0" && st.Available
	})
	if t.Name() == "TestFlowSelfUpdateBadChecksum" {
		before, _ := os.ReadFile(s.bin)
		s.postOK("/api/update", map[string]any{"channel": "stable"})
		eventually(t, 30*time.Second, "the update failed", func() bool {
			code, b := s.do(http.MethodGet, "/api/update", nil)
			return code == 200 && strings.Contains(string(b), `"ok":false`)
		})
		after, _ := os.ReadFile(s.bin)
		if string(before) != string(after) {
			t.Errorf("a release with a wrong checksum replaced the binary")
		}
		if st := read(); st.Current == "v99.0.0" {
			t.Errorf("running v99.0.0 after a failed checksum")
		}
		return s
	}
	s.postOK("/api/update", map[string]any{"channel": "stable"})
	eventually(t, 60*time.Second, "the collector came back as v99.0.0", func() bool {
		return read().Current == "v99.0.0"
	})
	out, err := exec.Command(s.bin, "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "v99.0.0") {
		t.Errorf("the binary on disk: %v %s", err, out)
	}
	return s
}

// F16c: a session updates ccdash through ccdash mcp's update_ccdash: check
// reports the release, the update installs it and the collector comes back
// as v99.0.0 once the session is idle.
func TestFlowUpdateViaMCP(t *testing.T) {
	t.Parallel()
	inShard(t)
	api := releasesAPI(t, false)
	defer api.Close()
	s := newStack(t, ownBinary(), withEnv("CCDASH_RELEASES_API="+api.URL+"/repos/TakumaNakagame/ccdash"))
	current := func() string {
		req, _ := http.NewRequest(http.MethodGet, s.url("/api/update"), nil)
		req.Header.Set("X-Ccdash-Token", s.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "" // restarting
		}
		defer resp.Body.Close()
		var st struct {
			Current string `json:"current"`
			Latest  string `json:"latest"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&st)
		return st.Current + "/" + st.Latest
	}
	eventually(t, 20*time.Second, "v99.0.0 offered", func() bool { return strings.HasSuffix(current(), "/v99.0.0") })
	key, id := s.idleSession("updater", nil)
	text := s.runTurn(key, id, mcpCall("update_ccdash", map[string]any{"check": true}))
	if !strings.Contains(text, `\"latest\": \"v99.0.0\"`) && !strings.Contains(text, "v99.0.0") {
		t.Fatalf("check didn't report v99.0.0:\n%s", tail(text, 3000))
	}
	s.runTurn(key, id, mcpCall("update_ccdash", map[string]any{"channel": "stable"}))
	eventually(t, 90*time.Second, "the collector came back as v99.0.0", func() bool {
		return strings.HasPrefix(current(), "v99.0.0/")
	})
}

// F16b: a release whose .sha256 doesn't match is never installed: the
// binary stays as it was and the update reports the failure.
func TestFlowSelfUpdateBadChecksum(t *testing.T) {
	t.Parallel()
	inShard(t)
	api := releasesAPI(t, true)
	defer api.Close()
	selfUpdateFlow(t, api)
}

// F17: the terminal view through the hub: the browser's WebSocket to
// /api/d/<dev>/ws/pty/<key> gets claude's screen, and what is typed there
// reaches claude.
func TestFlowTerminalThroughHub(t *testing.T) {
	t.Parallel()
	h := newHub(t)
	s := newStack(t, joined(h, "term-dev"))
	h.online(s.deviceID)
	_, id := s.idleSession("terminal session\n@say on the screen", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(h.url, "http") + "/api/d/" + s.deviceID + "/ws/pty/" + id + "?cols=100&rows=30"
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": []string{h.url}}})
	if err != nil {
		t.Fatalf("dial the terminal: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	c.SetReadLimit(4 << 20)
	var seen strings.Builder
	readUntil := func(want string) {
		t.Helper()
		for !strings.Contains(seen.String(), want) {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("terminal read waiting for %q: %v\nso far: %s", want, err, tail(seen.String(), 1500))
			}
			seen.Write(b)
		}
	}
	// The stream relays what claude writes from now on (no replay of the
	// screen): type, then read claude's answer.
	if err := c.Write(ctx, websocket.MessageBinary, []byte("typed in the terminal\r")); err != nil {
		t.Fatal(err)
	}
	readUntil("typed in the terminal")
	eventually(t, 20*time.Second, "claude got the typed prompt", func() bool {
		return strings.Contains(s.transcriptText(id), "ok: typed in the terminal")
	})
}

// F18: an orchestrator schedules a collector restart through MCP
// (schedule_restart, when idle); the collector restarts once no hosted
// session is busy and resumes them — the caller included.
func TestFlowScheduleRestartViaMCP(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key, id := s.idleSession("orchestrator", nil)
	s.runTurn(key, id, mcpCall("schedule_restart", map[string]any{"when": "idle"}))
	eventually(t, 60*time.Second, "restarted and resumed", func() bool {
		b, _ := os.ReadFile(s.argsLog)
		return strings.Contains(string(b), `"--resume","`+id+`"`)
	})
	s.waitHealthy()
	eventually(t, 20*time.Second, "hosted again", func() bool {
		code, b := s.do(http.MethodGet, "/pty/", nil)
		return code == 200 && strings.Contains(string(b), `"key":"`+id+`"`)
	})
}

// F19: get_session (MCP) reads another session's conversation, and
// open_file (MCP) marks a file of the caller's to show in the portal's pane.
func TestFlowGetSessionAndOpenFile(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, other := s.idleSession("to be read\n@say a reply worth reading", nil)
	if err := os.WriteFile(filepath.Join(s.work(), "plan.md"), []byte("# plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key, id := s.idleSession("reader", nil)
	tx := s.runTurn(key, id,
		mcpCall("get_session", map[string]any{"session": other}),
		mcpCall("open_file", map[string]any{"path": "plan.md"}))
	if !strings.Contains(tx, "a reply worth reading") {
		t.Errorf("get_session lacks the other session's reply:\n%s", tail(tx, 2000))
	}
	eventually(t, 10*time.Second, "file view on the caller's row", func() bool {
		r := s.rawSession(id)
		v, _ := json.Marshal(r["file_view"])
		if r["view"] != nil {
			v, _ = json.Marshal(r["view"])
		}
		return strings.Contains(string(v), "plan.md")
	})
}
