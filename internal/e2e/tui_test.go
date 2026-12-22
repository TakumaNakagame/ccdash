package e2e

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

// tuiProc is the real `ccdash` TUI of a stack, running in a pseudo
// terminal; its screen is kept by a vt emulator (the one the collector
// uses for hosted claudes), so a test reads what a person would see and
// types what a person would type.
type tuiProc struct {
	t    *testing.T
	cmd  *exec.Cmd
	tty  *os.File
	mu   sync.Mutex
	emu  *vt.Emulator
	done chan struct{}
}

const tuiCols, tuiRows = 180, 48

// openTUI starts `ccdash` against the stack's collector.
func (s *stack) openTUI(args ...string) *tuiProc {
	s.t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "ccdash"), args...)
	cmd.Env = append(s.env, "COLORTERM=truecolor")
	cmd.Dir = s.work()
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: tuiCols, Rows: tuiRows})
	if err != nil {
		s.t.Fatal(err)
	}
	p := &tuiProc{t: s.t, cmd: cmd, tty: f, emu: vt.NewEmulator(tuiCols, tuiRows), done: make(chan struct{})}
	go func() { // terminal output → emulator
		buf := make([]byte, 32<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				p.mu.Lock()
				_, _ = p.emu.Write(buf[:n])
				p.mu.Unlock()
			}
			if err != nil {
				close(p.done)
				return
			}
		}
	}()
	go func() { // the emulator's replies (DSR, DA, …) → the TUI
		buf := make([]byte, 1024)
		for {
			n, err := p.emu.Read(buf)
			if n > 0 {
				_, _ = f.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	s.t.Cleanup(func() {
		if s.t.Failed() {
			s.t.Logf("TUI screen:\n%s", p.screen())
		}
		_, _ = f.Write([]byte("q"))
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Signal(syscall.SIGKILL)
		}
		_ = cmd.Wait()
		_ = f.Close()
	})
	// Ready once the footer is drawn (it always ends with "? help").
	p.see("help")
	return p
}

// screen is the visible text, one line per row, styles stripped.
func (p *tuiProc) screen() string {
	p.mu.Lock()
	raw := p.emu.Render()
	p.mu.Unlock()
	lines := strings.Split(ansi.Strip(raw), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return strings.Join(lines, "\n")
}

// see waits until the screen shows every text.
func (p *tuiProc) see(what ...string) {
	p.t.Helper()
	eventually(p.t, 20*time.Second, "TUI shows "+strings.Join(what, " + "), func() bool {
		sc := p.screen()
		for _, w := range what {
			if !strings.Contains(sc, w) {
				return false
			}
		}
		return true
	})
}

// press types keys (raw bytes), with a pause so the TUI handles each.
func (p *tuiProc) press(keys ...string) {
	p.t.Helper()
	for _, k := range keys {
		if _, err := io.WriteString(p.tty, k); err != nil {
			p.t.Fatalf("type %q: %v", k, err)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// selectRow puts the cursor on the session titled title: search for it,
// confirm, so the list holds that row alone.
func (p *tuiProc) selectRow(title string) {
	p.t.Helper()
	p.press("/")
	p.press(title)
	p.press("\r")
	p.see(title)
}

// TUI-1: the session list shows a session with its project, and the right
// pane shows what claude said.
func TestTUIListAndTranscript(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.idleSession("tui listed session\n@say reply shown in the tui", map[string]any{"project": "tui-proj"})
	tui := s.openTUI()
	tui.see("tui listed session", "tui-proj")
	tui.selectRow("tui listed session")
	tui.see("reply shown in the tui")
}

// The i window lists what the session made (here with a here-document)
// and reads one.
func TestTUIFiles(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, id := s.idleSession("tui files\n@tool Bash {\"command\":\"mkdir made && cd made && cat > 決裁資料.md\"}\n@say wrote it", nil)
	dir := filepath.Join(s.work(), "made")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "決裁資料.md"), []byte("# heading\nbody of the file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, b := s.do(http.MethodGet, "/api/sessions/"+id+"/files", nil)
	if code != 200 || !strings.Contains(string(b), `"made/決裁資料.md"`) {
		t.Fatalf("files: %d %s", code, b)
	}
	tui := s.openTUI()
	tui.selectRow("tui files")
	tui.press("i")
	tui.see("> 決裁資料.md", "made")
	tui.press("\r")
	tui.see("body of the file")
	tui.press("i")
}

// TUI-2: a held approval is allowed with `a` on the selected row, and
// claude goes on.
func TestTUIApproval(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	tui := s.openTUI()
	key := s.start(map[string]any{"prompt": "tui approval\n@perm Bash {\"command\":\"make release\",\"description\":\"release\"}\n@say released"})
	id := s.sessionOfPTY(key)
	eventually(t, 20*time.Second, "approval pending", func() bool {
		r, _ := s.sessionByID(id)
		return r.PendingCount > 0
	})
	tui.selectRow("tui approval")
	tui.see("make release")
	tui.press("a")
	eventually(t, 20*time.Second, "claude goes on", func() bool {
		return strings.Contains(s.transcriptText(id), "released")
	})
}

// TUI-3: pin (f) and watch later (L) on the selected row reach the
// collector, as the portal and the app read them.
func TestTUIOrganize(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, id := s.idleSession("tui organize me", nil)
	tui := s.openTUI()
	tui.selectRow("tui organize me")
	tui.press("f", "L")
	eventually(t, 10*time.Second, "pinned and watch later", func() bool {
		r := s.rawSession(id)
		return r != nil && r["favorite"] == true && r["later"] == true
	})
}

// TUI-4: a declared wait shows on the row (its label; the note is cut to
// the row's width).
func TestTUIDeclaredStatus(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.idleSession("tui declared\n@mcp set_status {\"status\":\"answer\",\"note\":\"choose red or blue\"}", nil)
	tui := s.openTUI()
	tui.see("tui declared", "Awaiting answer")
}

// TUI-5: the task pane (open by default on a wide terminal) shows the
// machine's tasks; W focuses it and space marks the selected one done.
func TestTUITasks(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.postOK("/api/tasks", map[string]any{"title": "tui task to finish"})
	tui := s.openTUI()
	tui.see("tui task to finish")
	tui.press("W", " ")
	eventually(t, 10*time.Second, "task done", func() bool {
		code, b := s.do("GET", "/api/tasks?include_finished=1", nil)
		return code == 200 && strings.Contains(string(b), `"status":"done"`)
	})
}

// TUI-6: the children window (m) of a session that started another lists
// that child.
func TestTUIChildren(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, parent := s.idleSession("tui parent\n"+mcpCall("start_session", map[string]any{"prompt": "tui child work\n@say child ok", "in_place": "e2e", "cwd": s.work()}), nil)
	eventually(t, 30*time.Second, "child row", func() bool {
		for _, r := range s.sessions() {
			if r.Parent == parent {
				return true
			}
		}
		return false
	})
	tui := s.openTUI()
	tui.selectRow("tui parent")
	tui.press("m")
	tui.see("tui child work")
}
