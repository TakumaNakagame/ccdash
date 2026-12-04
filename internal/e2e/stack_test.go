// Package e2e runs ccdash end to end: the real ccdash binary as the
// collector, the hooks `ccdash install-hooks` writes (hook.sh and the
// PermissionRequest HTTP hook), `ccdash mcp`, and fakeclaude
// (./fakeclaude) in place of Claude Code — each test in its own HOME on its
// own port, so it never touches the operator's collector or settings.
//
// The flows the tests cover are listed in docs/e2e.md. go test -short skips
// them.
package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// binDir holds the ccdash binary and fakeclaude installed as "claude".
var binDir string

func TestMain(m *testing.M) {
	short := false
	for _, a := range os.Args {
		if a == "-test.short=true" || a == "-test.short" {
			short = true
		}
	}
	if short {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "ccdash-e2e-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(here), "..", "..")
	for _, b := range []struct{ out, pkg string }{
		{"ccdash", "./cmd/ccdash"},
		{"claude", "./internal/e2e/fakeclaude"},
	} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, b.out), b.pkg)
		cmd.Dir = root
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "build", b.pkg, err)
			os.Exit(1)
		}
	}
	binDir = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// stack is one isolated ccdash: HOME, state, port, collector process.
type stack struct {
	t       *testing.T
	home    string
	port    int
	env     []string
	token   string
	srv     *exec.Cmd
	srvLog  *bytes.Buffer
	argsLog string

	hub                  *hubProc
	deviceName, deviceID string
	extraEnv             []string
}

// stackOpt changes how newStack sets a stack up.
type stackOpt func(*stack)

// withEnv adds variables to the collector's (and so every claude's)
// environment.
func withEnv(kv ...string) stackOpt {
	return func(s *stack) { s.extraEnv = append(s.extraEnv, kv...) }
}

// joined makes the stack's collector a device of h (joined before the
// collector starts, so its first hub dial already has the token).
func joined(h *hubProc, name string) stackOpt {
	return func(s *stack) { s.hub, s.deviceName = h, name }
}

// inShard skips the e2e tests under -short. (CI splits them into shards
// with scripts/e2e-shard.sh, which picks tests by name.)
func inShard(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("e2e: skipped with -short")
	}
}

func newStack(t *testing.T, opts ...stackOpt) *stack {
	t.Helper()
	inShard(t)
	home := t.TempDir()
	s := &stack{t: t, home: home, port: freePort(t), srvLog: &bytes.Buffer{}}
	s.argsLog = filepath.Join(home, "claude-args.log")
	for _, o := range opts {
		o(s)
	}
	for _, d := range []string{".claude", "state", "config", "work"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.env = []string{
		"HOME=" + home,
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"CCDASH_PORT=" + fmt.Sprint(s.port),
		"PATH=" + binDir + ":/usr/local/bin:/usr/bin:/bin",
		"SHELL=/bin/sh",
		"LANG=C.UTF-8",
		"TERM=xterm-256color",
		"FAKECLAUDE_CCDASH=" + filepath.Join(binDir, "ccdash"),
		"FAKECLAUDE_ARGS_LOG=" + s.argsLog,
	}
	s.env = append(s.env, s.extraEnv...)
	if s.hub != nil {
		s.deviceID = s.hub.addDevice(s, s.deviceName)
	}
	s.srv = exec.Command(filepath.Join(binDir, "ccdash"), "server")
	s.srv.Env = s.env
	s.srv.Dir = filepath.Join(home, "work")
	s.srv.Stdout, s.srv.Stderr = s.srvLog, s.srvLog
	s.srv.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := s.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stop)
	s.waitHealthy()
	tok, err := os.ReadFile(filepath.Join(home, "state", "ccdash", "token"))
	if err != nil {
		t.Fatal(err)
	}
	s.token = strings.TrimSpace(string(tok))
	s.ccdash("install-hooks")
	t.Cleanup(s.dumpOnFailure)
	return s
}

// dumpOnFailure logs what a failed test needs to see: every PTY's screen,
// the claude command lines, and the files fakeclaude wrote.
func (s *stack) dumpOnFailure() {
	if !s.t.Failed() {
		return
	}
	code, b := s.do(http.MethodGet, "/pty/", nil)
	var list []ptyEntry
	_ = json.Unmarshal(b, &list)
	s.t.Logf("GET /pty: %d %s", code, b)
	for _, e := range list {
		_, scr := s.do(http.MethodGet, "/pty/"+e.Key+"/text", nil)
		s.t.Logf("screen of %s:\n%s", e.Key, tail(string(scr), 3000))
	}
	if a, err := os.ReadFile(s.argsLog); err == nil {
		s.t.Logf("claude args:\n%s", a)
	}
	_ = filepath.Walk(filepath.Join(s.home, ".claude"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			s.t.Logf("file %s (%d B)", strings.TrimPrefix(p, s.home), info.Size())
		}
		return nil
	})
	_, sess := s.do(http.MethodGet, "/api/sessions", nil)
	s.t.Logf("sessions: %s", tail(string(sess), 3000))
}

func (s *stack) stop() {
	if s.srv.Process != nil {
		_ = syscall.Kill(-s.srv.Process.Pid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = s.srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-s.srv.Process.Pid, syscall.SIGKILL)
		}
	}
	if s.t.Failed() {
		s.t.Logf("collector output:\n%s", tail(s.srvLog.String(), 4000))
	}
}

func (s *stack) waitHealthy() {
	s.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get(s.url("/healthz"))
		if err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.t.Fatalf("collector did not come up on %d:\n%s", s.port, s.srvLog.String())
}

// work is the directory sessions start in.
func (s *stack) work() string { return filepath.Join(s.home, "work") }

func (s *stack) url(p string) string { return fmt.Sprintf("http://127.0.0.1:%d%s", s.port, p) }

// ccdash runs a ccdash subcommand in this stack's environment.
func (s *stack) ccdash(args ...string) string {
	s.t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "ccdash"), args...)
	cmd.Env = s.env
	cmd.Dir = filepath.Join(s.home, "work")
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("ccdash %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// do sends an authenticated request; body may be nil or anything JSON.
func (s *stack) do(method, path string, body any) (int, []byte) {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, s.url(path), rd)
	req.Header.Set("X-Ccdash-Token", s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (s *stack) getJSON(path string, v any) {
	s.t.Helper()
	code, b := s.do(http.MethodGet, path, nil)
	if code != 200 {
		s.t.Fatalf("GET %s: %d %s", path, code, b)
	}
	if err := json.Unmarshal(b, v); err != nil {
		s.t.Fatalf("GET %s: %v\n%s", path, err, b)
	}
}

func (s *stack) postOK(path string, body any) []byte {
	s.t.Helper()
	code, b := s.do(http.MethodPost, path, body)
	if code/100 != 2 {
		s.t.Fatalf("POST %s: %d %s", path, code, b)
	}
	return b
}

// session is the part of a GET /api/sessions row the tests read.
type session struct {
	SessionID       string `json:"session_id"`
	Num             int64  `json:"num"`
	Cwd             string `json:"cwd"`
	Title           string `json:"title"`
	Status          string `json:"status"`
	Project         string `json:"project"`
	Parent          string `json:"parent"`
	Attention       string `json:"attention"`
	AttentionReason string `json:"attention_reason"`
	Wait            string `json:"wait"`
	WaitNote        string `json:"wait_note"`
	Unseen          bool   `json:"unseen"`
	PendingCount    int    `json:"pending_count"`
	Archived        bool   `json:"archived"`
}

func (s *stack) sessions() []session {
	var out, archived []session
	s.getJSON("/api/sessions", &out)
	s.getJSON("/api/sessions?archived=1", &archived)
	return append(out, archived...)
}

func (s *stack) sessionByID(id string) (session, bool) {
	for _, x := range s.sessions() {
		if x.SessionID == id {
			return x, true
		}
	}
	return session{}, false
}

// ptyEntry is a GET /pty row.
type ptyEntry struct {
	Key    string `json:"key"`
	Alive  bool   `json:"alive"`
	PID    int    `json:"pid"`
	Prompt string `json:"prompt"`
	Parent string `json:"parent"`
}

// start spawns claude (fakeclaude) through POST /pty/start in the stack's
// work dir and returns the PTY key.
func (s *stack) start(req map[string]any) string {
	s.t.Helper()
	if _, ok := req["cwd"]; !ok {
		req["cwd"] = filepath.Join(s.home, "work")
	}
	var out struct {
		PtyKey string `json:"ptyKey"`
	}
	if err := json.Unmarshal(s.postOK("/pty/start", req), &out); err != nil || out.PtyKey == "" {
		s.t.Fatalf("pty/start: %v %q", err, out.PtyKey)
	}
	return out.PtyKey
}

// sessionOfPTY waits until the PTY's claude has a session row and returns
// its id.
func (s *stack) sessionOfPTY(key string) string {
	s.t.Helper()
	var id string
	eventually(s.t, 20*time.Second, "pty "+key+" gets a session", func() bool {
		code, b := s.do(http.MethodGet, "/pty/", nil)
		if code != 200 {
			return false
		}
		var list []ptyEntry
		_ = json.Unmarshal(b, &list)
		pid := 0
		for _, e := range list {
			if e.Key == key {
				pid = e.PID
			}
		}
		for _, e := range list {
			if e.PID == pid && pid != 0 && !strings.HasPrefix(e.Key, "pid-") {
				if _, ok := s.sessionByID(e.Key); ok {
					id = e.Key
					return true
				}
			}
		}
		return false
	})
	return id
}

// transcriptText is every user / assistant text and tool name in the
// session's transcript, through the collector's own transcript route.
func (s *stack) transcriptText(id string) string {
	s.t.Helper()
	code, b := s.do(http.MethodGet, "/api/sessions/"+id+"/transcript?mode=full", nil)
	if code != 200 {
		return ""
	}
	var env struct {
		Data string `json:"data"`
	}
	_ = json.Unmarshal(b, &env)
	raw, _ := base64.StdEncoding.DecodeString(env.Data)
	return string(raw)
}

func (s *stack) input(key string, body map[string]any) {
	s.t.Helper()
	s.postOK("/pty/"+key+"/input", body)
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", d, what)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

var _ = context.Background

// hubProc is a `ccdash hub serve --no-auth` on loopback, with its own HOME.
type hubProc struct {
	t   *testing.T
	url string
	cmd *exec.Cmd
	log *bytes.Buffer
}

func newHub(t *testing.T) *hubProc {
	t.Helper()
	inShard(t)
	home := t.TempDir()
	port := freePort(t)
	h := &hubProc{t: t, url: fmt.Sprintf("http://127.0.0.1:%d", port), log: &bytes.Buffer{}}
	h.cmd = exec.Command(filepath.Join(binDir, "ccdash"), "hub", "serve", "--no-auth",
		"--listen", fmt.Sprintf("127.0.0.1:%d", port), "--data-dir", filepath.Join(home, "hub"))
	h.cmd.Env = []string{"HOME=" + home, "XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	h.cmd.Stdout, h.cmd.Stderr = h.log, h.log
	h.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGTERM)
		_ = h.cmd.Wait()
		if t.Failed() {
			t.Logf("hub output:\n%s", tail(h.log.String(), 4000))
		}
	})
	eventually(t, 15*time.Second, "hub up", func() bool {
		r, err := http.Get(h.url + "/api/me")
		if err != nil {
			return false
		}
		r.Body.Close()
		return r.StatusCode == 200
	})
	return h
}

// do sends a request to the hub (no login: --no-auth).
func (h *hubProc) do(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.url+path, rd)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		h.t.Fatalf("hub %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (h *hubProc) getJSON(path string, v any) {
	h.t.Helper()
	code, b := h.do(http.MethodGet, path, nil)
	if code != 200 {
		h.t.Fatalf("hub GET %s: %d %s", path, code, b)
	}
	if err := json.Unmarshal(b, v); err != nil {
		h.t.Fatalf("hub GET %s: %v\n%s", path, err, b)
	}
}

// addDevice registers a device and joins the stack's collector to it.
func (h *hubProc) addDevice(s *stack, name string) string {
	h.t.Helper()
	code, b := h.do(http.MethodPost, "/api/devices", map[string]any{"name": name})
	if code != 200 {
		h.t.Fatalf("create device: %d %s", code, b)
	}
	var out struct {
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(b, &out)
	s.ccdash("hub", "join", "--url", h.url, "--token", out.Token, "--skip-check")
	h.seedIdentity(s, out.Device.ID, name)
	return out.Device.ID
}

// seedIdentity writes the letter and name the hub gave the device into its
// hub.json, as a machine has them after its first connection. Without it
// the collector drops its tunnel ~10 s after the first connect: the hub
// loop saves the identity from the dial's response, and hubWatch then sees
// hub.json differ from the config it dialed with and closes the session
// (it reconnects a second later). Tests that run past those 10 s — the
// portal specs — would see "device is offline" for that second.
func (h *hubProc) seedIdentity(s *stack, id, name string) {
	h.t.Helper()
	var devs []struct {
		ID     string `json:"id"`
		Letter string `json:"letter"`
	}
	h.getJSON("/api/devices", &devs)
	letter := ""
	for _, d := range devs {
		if d.ID == id {
			letter = d.Letter
		}
	}
	p := filepath.Join(s.home, "state", "ccdash", "hub.json")
	b, err := os.ReadFile(p)
	if err != nil {
		h.t.Fatal(err)
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(b, &cfg); err != nil {
		h.t.Fatal(err)
	}
	cfg["letter"], cfg["name"] = letter, name
	b, _ = json.Marshal(cfg)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// online waits until the device's tunnel is up.
func (h *hubProc) online(id string) {
	h.t.Helper()
	eventually(h.t, 20*time.Second, "device "+id+" online", func() bool {
		var devs []struct {
			ID     string `json:"id"`
			Online bool   `json:"online"`
		}
		h.getJSON("/api/devices", &devs)
		for _, d := range devs {
			if d.ID == id && d.Online {
				return true
			}
		}
		return false
	})
}
