// Command fakecodex stands in for OpenAI's Codex CLI in ccdash's end-to-end
// tests, the way fakeclaude does for Claude Code. It does what ccdash
// watches a real codex (0.179.0) do, and nothing else:
//
//   - appends to $CODEX_HOME/sessions/<date>/rollout-<time>-<id>.jsonl from
//     the first prompt on
//   - runs the command hooks in $CODEX_HOME/hooks.json (as if the operator
//     had trusted them) and obeys a PermissionRequest decision
//   - draws its empty prompt and its approval dialog in Codex's shape. In the
//     dialog Enter confirms the selected "Yes": text typed there by mistake
//     would approve
//   - runs the MCP server given with -c mcp_servers.ccdash=…, passing only
//     the environment variables its env_vars names
//   - takes an Enter that comes within burstWindow of typed (not pasted)
//     characters for a new line, as Codex takes a quick burst of keys for a
//     paste, and shows the draft left in its composer
//
// The prompt's lines starting with "@" are steps:
//
//	@say <text>              a reply
//	@perm <command>          a command that needs approval
//	@mcp <tool> <json args>  a ccdash MCP tool call
//	@dialog <text>           a dialog ccdash has never seen; Enter accepts it
//
// A turn with no step answers "ok: <first line>".
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/term"
)

type obj = map[string]any

type fake struct {
	sid, cwd, home, path, model string
	mcpExe                      string
	mcpEnv                      []string
	started, resumed            bool
	in                          chan string // "\r<typed text>" for Enter, "\n<draft>" for a kept draft, else one key
	said                        []string
}

var mcpFlag = regexp.MustCompile(`^mcp_servers\.ccdash=\{command="([^"]*)".*env_vars=\[([^\]]*)\]`)

func main() {
	if f, err := os.OpenFile(os.Getenv("FAKECLAUDE_ARGS_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(f, "codex %q\n", os.Args[1:])
		f.Close()
	}
	f := &fake{model: "gpt-fake"}
	f.cwd, _ = os.Getwd()
	if f.home = os.Getenv("CODEX_HOME"); f.home == "" {
		h, _ := os.UserHomeDir()
		f.home = filepath.Join(h, ".codex")
	}
	var pos []string
	daemon := true
	args := os.Args[1:]
	resume := len(args) > 0 && args[0] == "resume"
	if resume {
		args = args[1:]
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--no-daemon":
			daemon = false
		case "--model":
			i++
			f.model = args[i]
		case "-c":
			i++
			if m := mcpFlag.FindStringSubmatch(args[i]); m != nil {
				f.mcpExe = m[1]
				for _, k := range strings.Split(m[2], ",") {
					f.mcpEnv = append(f.mcpEnv, strings.Trim(k, `"`))
				}
			}
		default:
			pos = append(pos, args[i])
		}
	}
	if daemon {
		// The real one would hand its hooks another session's environment.
		fmt.Fprintln(os.Stderr, "fakecodex: started without --no-daemon")
		os.Exit(2)
	}
	if resume {
		f.sid, pos = pos[0], pos[1:]
		found, _ := filepath.Glob(filepath.Join(f.home, "sessions", "*", "*", "*", "rollout-*-"+f.sid+".jsonl"))
		if len(found) != 1 {
			fmt.Fprintln(os.Stderr, "fakecodex: no session", f.sid)
			os.Exit(1)
		}
		f.path, f.started, f.resumed = found[0], true, true
	} else {
		f.sid = uuid()
	}
	if st, err := term.MakeRaw(int(os.Stdin.Fd())); err == nil {
		defer term.Restore(int(os.Stdin.Fd()), st)
	}
	f.in = make(chan string, 64)
	go f.read()
	if len(pos) > 0 {
		f.turn(pos[0])
	}
	for {
		f.draw("", "› Ask Codex to do anything", "", "  "+f.model+" default · "+f.cwd, "  ← for agents · ? for shortcuts")
		m, ok := <-f.in
		for ok && !strings.HasPrefix(m, "\r") {
			if d, held := strings.CutPrefix(m, "\n"); held {
				lines := strings.Split(d, "\n")
				lines[0] = "› " + lines[0]
				f.draw(append(append([]string{""}, lines...), "", "  "+f.model+" default · "+f.cwd)...)
			}
			m, ok = <-f.in
		}
		if !ok {
			f.hook("SessionEnd", obj{"reason": "other"})
			return
		}
		if t := m[1:]; t != "" {
			f.turn(t)
		}
	}
}

// burstWindow: an Enter this soon after a typed character is a new line,
// not a send (real Codex: about 120 ms still failed, 300 ms sent).
const burstWindow = 200 * time.Millisecond

// read turns the terminal's bytes into Enter presses carrying what was typed
// before them; a bracketed paste keeps its newlines.
func (f *fake) read() {
	defer close(f.in)
	br := bufio.NewReader(os.Stdin)
	var buf strings.Builder
	pasting := false
	var typedAt time.Time // the last character typed outside a paste
	for {
		c, _, err := br.ReadRune()
		if err != nil || c == 0x03 || c == 0x04 {
			return
		}
		switch {
		case c == 0x1b:
			var seq strings.Builder
			for {
				b, err := br.ReadByte()
				if err != nil {
					return
				}
				seq.WriteByte(b)
				if seq.Len() > 1 && b >= 0x40 && b <= 0x7e {
					break
				}
			}
			pasting = seq.String() == "[200~"
		case c == '\r' && !pasting && time.Since(typedAt) < burstWindow:
			buf.WriteRune('\n')
			f.in <- "\n" + buf.String()
		case c == '\r' && !pasting:
			f.in <- "\r" + strings.TrimRight(buf.String(), "\n")
			buf.Reset()
		default:
			buf.WriteRune(c)
			if !pasting {
				typedAt = time.Now()
			}
		}
	}
}

func (f *fake) draw(lines ...string) {
	var b strings.Builder
	b.WriteString("\x1b[2J\x1b[H")
	for _, l := range append(append([]string{}, f.said...), lines...) {
		b.WriteString(l + "\r\n")
	}
	os.Stdout.WriteString(b.String())
}

// enter waits for Enter, whatever was typed before it.
func (f *fake) enter() {
	for m := range f.in {
		if strings.HasPrefix(m, "\r") {
			return
		}
	}
}

func (f *fake) turn(prompt string) {
	if !f.started {
		f.started = true
		now := time.Now()
		dir := filepath.Join(f.home, "sessions", now.Format("2006/01/02"))
		_ = os.MkdirAll(dir, 0o755)
		f.path = filepath.Join(dir, "rollout-"+now.Format("2006-01-02T15-04-05")+"-"+f.sid+".jsonl")
		f.record("session_meta", obj{"id": f.sid, "cwd": f.cwd, "cli_version": "0.179.0", "originator": "codex-tui", "source": "cli", "thread_source": "user"})
		f.hook("SessionStart", obj{"source": "startup"})
	} else if f.resumed {
		f.resumed = false
		f.hook("SessionStart", obj{"source": "resume"})
	}
	f.record("event_msg", obj{"type": "task_started"})
	f.record("turn_context", obj{"cwd": f.cwd, "model": f.model})
	f.hook("UserPromptSubmit", obj{"prompt": prompt})
	f.record("response_item", obj{"type": "message", "role": "user", "content": []obj{{"type": "input_text", "text": prompt}}})
	f.item(obj{"type": "UserMessage", "id": uuid(), "content": []obj{{"type": "text", "text": prompt}}})
	f.said = []string{"› " + strings.SplitN(prompt, "\n", 2)[0]}
	f.draw("• Working (0s • esc to interrupt)")
	last, steps := "", 0
	say := func(t string) {
		last = t
		f.item(obj{"type": "AgentMessage", "id": uuid(), "content": []obj{{"type": "Text", "text": t}}})
		f.said = append(f.said, "• "+strings.SplitN(t, "\n", 2)[0])
	}
	for _, l := range strings.Split(prompt, "\n") {
		step, arg, _ := strings.Cut(strings.TrimSpace(l), " ")
		switch step {
		case "@say":
			say(arg)
		case "@perm":
			f.perm(arg)
		case "@mcp":
			name, args, _ := strings.Cut(arg, " ")
			say("mcp " + name + ": " + f.mcp(name, json.RawMessage(args)))
		case "@dialog":
			f.draw("  "+arg, "› 1. Go ahead", "  2. Stop")
			f.enter()
			say("dialog accepted")
		default:
			continue
		}
		steps++
	}
	if steps == 0 {
		say("ok: " + strings.SplitN(prompt, "\n", 2)[0])
	}
	f.record("event_msg", obj{"type": "task_complete", "last_agent_message": last})
	f.hook("Stop", obj{"stop_hook_active": false, "last_assistant_message": last})
}

func (f *fake) perm(cmd string) {
	in := obj{"command": cmd, "description": "because the test says so"}
	f.draw("  Would you like to run the following command?", "  $ "+cmd,
		"› 1. Yes, proceed (y)", "  2. No, and tell Codex what to do differently (esc)", "  Press enter to confirm or esc to cancel")
	var d struct {
		Out struct {
			Decision struct {
				Behavior string `json:"behavior"`
			} `json:"decision"`
		} `json:"hookSpecificOutput"`
	}
	_ = json.Unmarshal(f.hook("PermissionRequest", obj{"tool_name": "Bash", "tool_input": in}), &d)
	how := d.Out.Decision.Behavior
	if how == "" { // nobody decided: the dialog does
		f.enter()
		how = "the dialog"
	}
	ok := how != "deny"
	code, status := 0, "completed"
	if !ok {
		code, status = 1, "declined"
	}
	f.item(obj{"type": "CommandExecution", "id": "exec-" + uuid(), "command": []string{"/bin/bash", "-lc", cmd}, "status": status, "aggregated_output": "by " + how, "exit_code": code})
}

func (f *fake) mcp(name string, args json.RawMessage) string {
	if f.mcpExe == "" {
		return "no server"
	}
	cmd := exec.Command(f.mcpExe, "mcp", "--agent", "codex")
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH")}
	for _, k := range f.mcpEnv {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	var in bytes.Buffer
	for _, m := range []obj{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": obj{"protocolVersion": "2025-06-18"}},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": obj{"name": name, "arguments": args}},
	} {
		b, _ := json.Marshal(m)
		in.Write(append(b, '\n'))
	}
	cmd.Stdin = &in
	out, err := cmd.Output()
	for _, l := range bytes.Split(out, []byte{'\n'}) {
		var r struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal(l, &r) == nil && r.ID == 2 && len(r.Result.Content) > 0 {
			return r.Result.Content[0].Text
		}
	}
	return fmt.Sprintf("no answer (%v)", err)
}

// hook runs event's command hooks and returns what the last one printed.
func (f *fake) hook(event string, extra obj) []byte {
	var cfg struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	b, _ := os.ReadFile(filepath.Join(f.home, "hooks.json"))
	_ = json.Unmarshal(b, &cfg)
	p := obj{"session_id": f.sid, "transcript_path": f.path, "cwd": f.cwd, "hook_event_name": event, "model": f.model, "permission_mode": "default"}
	for k, v := range extra {
		p[k] = v
	}
	body, _ := json.Marshal(p)
	var out []byte
	for _, g := range cfg.Hooks[event] {
		for _, h := range g.Hooks {
			c := exec.Command("/bin/sh", "-c", h.Command)
			c.Dir, c.Stdin = f.cwd, bytes.NewReader(body)
			out, _ = c.Output()
		}
	}
	return out
}

func (f *fake) item(it obj) { f.record("event_msg", obj{"type": "item_completed", "item": it}) }

func (f *fake) record(kind string, payload obj) {
	b, _ := json.Marshal(obj{"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "type": kind, "payload": payload})
	if w, err := os.OpenFile(f.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		w.Write(append(b, '\n'))
		w.Close()
	}
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
