// Command fakeclaude stands in for Claude Code in ccdash's end-to-end tests.
// It does what ccdash watches a real claude do, and nothing else:
//
//   - writes ~/.claude/sessions/<pid>.json (busy / idle) and removes it on exit
//   - appends user / assistant / tool entries to the transcript under
//     ~/.claude/projects/<cwd>/<session id>.jsonl
//   - runs the hooks in ~/.claude/settings.json the way Claude Code does
//     (command hooks with the payload on stdin, HTTP hooks with ${VAR}
//     headers limited to allowedEnvVars) and obeys a PermissionRequest
//     decision
//   - draws its dialogs on the terminal in the shape ccdash's screen readers
//     expect, and reads typed input (bracketed paste, Enter, digits)
//   - calls ccdash's MCP tools by running `ccdash mcp` as its child, so the
//     caller lookup through the parent PID works as with a real claude
//
// What it does in a turn comes from the prompt: every line starting with
// "@" is a step, every other line is just text.
//
//	@say <text>                 an assistant reply
//	@tool <Name> <json input>   a tool call that needs no permission
//	@perm <Name> <json input>   a tool call that asks for permission
//	@question <q>|<opt>|<opt>   an AskUserQuestion dialog
//	@mcp <tool> <json args>     a ccdash MCP tool call
//	@statusline <json>          run the statusLine command with this status
//	@sleep <duration>           wait
//	@headless <text>            run `claude -p <text>` as a child: its own session
//	                            and hooks, this one's environment
//	@exit                       end the process after this turn
//
// Esc during a @sleep stops the turn the way a person does: the transcript
// gets "[Request interrupted by user]" and no Stop hook runs. With a file
// named .untrusted in the directory it asks the folder-trust question before
// anything else, and a directory with .broken makes it exit at once.
//
// A turn with no step answers "ok: <prompt>". Flags it understands:
// --resume <id>, --model, --effort, --permission-mode, --disallowedTools=;
// the last non-flag argument is the first prompt. Every argument is also
// appended to $FAKECLAUDE_ARGS_LOG when that is set.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

// thinkTime stands for the model call before a tool call.
const thinkTime = 250 * time.Millisecond

type fake struct {
	sid, cwd, model, mode, claudeDir, transcript string
	pid                                          int
	started                                      time.Time
	lastUUID                                     string
	mu                                           sync.Mutex
	in                                           *input
	exit, stopped                                bool
	entrypoint                                   string
}

func main() {
	f := &fake{pid: os.Getpid(), started: time.Now(), model: "claude-fake-1", entrypoint: "cli"}
	var prompt string
	resume := ""
	args := os.Args[1:]
	logArgs(args)
	if len(args) > 0 && args[0] == "auth" {
		os.Exit(auth(args[1:]))
	}
	for _, a := range args {
		if a == "-p" || a == "--print" {
			os.Exit(printMode(args))
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--resume" && i+1 < len(args):
			resume = args[i+1]
			i++
		case (a == "--model" || a == "--effort" || a == "--permission-mode") && i+1 < len(args):
			if a == "--model" {
				f.model = args[i+1]
			}
			if a == "--permission-mode" {
				f.mode = args[i+1]
			}
			i++
		case strings.HasPrefix(a, "-"):
		default:
			prompt = a
		}
	}
	f.cwd, _ = os.Getwd()
	home, _ := os.UserHomeDir()
	f.claudeDir = filepath.Join(home, ".claude")
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		f.claudeDir = d
	}
	f.sid = resume
	if f.sid == "" {
		f.sid = newUUID()
	}
	enc := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(f.cwd, "-")
	f.transcript = filepath.Join(f.claudeDir, "projects", enc, f.sid+".jsonl")
	_ = os.MkdirAll(filepath.Dir(f.transcript), 0o755)

	if term.IsTerminal(int(os.Stdin.Fd())) {
		if st, err := term.MakeRaw(int(os.Stdin.Fd())); err == nil {
			defer term.Restore(int(os.Stdin.Fd()), st)
		}
	}
	if _, err := os.Stat(".broken"); err == nil {
		fmt.Println("no conversation found")
		return
	}
	f.in = newInput(os.Stdin)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() { <-sig; f.end("other"); os.Exit(0) }()

	if _, err := os.Stat(".untrusted"); err == nil {
		f.printf("\r\n Trust this folder?\r\n\r\n ❯ 1. Yes\r\n   2. No\r\n\r\n Enter to confirm · Esc to cancel\r\n")
		for {
			if k, ok := f.in.key(); !ok || k == "2" || k == "\x1b" {
				return
			} else if k == "1" || k == "\r" {
				break
			}
		}
	}
	f.writeSession("idle")
	source := "startup"
	if resume != "" {
		source = "resume"
	}
	f.hook("SessionStart", map[string]any{"source": source, "model": f.model}, "")
	f.printf("fakeclaude %s\r\n", f.sid)
	if prompt != "" {
		f.turn(prompt)
	}
	for !f.exit {
		f.printf("\r\n────────\r\n❯ \r\n────────\r\n")
		line, ok := f.in.line()
		if !ok {
			break
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		f.turn(line)
	}
	f.end("prompt_input_exit")
}

// auth answers `claude auth status --json` and runs `claude auth login`.
// Logged out while $FAKECLAUDE_LOGGED_OUT is set and no login has gone
// through; `auth login` prints an oauth URL, reads a code from stdin and
// marks the machine logged in (~/.claude/.fake-login).
func auth(args []string) int {
	home, _ := os.UserHomeDir()
	marker := filepath.Join(home, ".claude", ".fake-login")
	if len(args) > 0 && args[0] == "login" {
		fmt.Println("Opening browser to sign in…")
		fmt.Println("If the browser didn't open, visit: https://claude.ai/oauth/authorize?code=true&client_id=fake&state=" + randHex(8))
		fmt.Print("Paste code here if prompted > ")
		code, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && strings.TrimSpace(code) == "" {
			return 1
		}
		_ = os.MkdirAll(filepath.Dir(marker), 0o755)
		_ = os.WriteFile(marker, []byte(strings.TrimSpace(code)), 0o600)
		fmt.Println("\nLogin successful.")
		return 0
	}
	if len(args) == 0 || args[0] != "status" {
		fmt.Fprintln(os.Stderr, "fakeclaude: only `auth status` and `auth login` are implemented")
		return 1
	}
	_, err := os.Stat(marker)
	in := os.Getenv("FAKECLAUDE_LOGGED_OUT") == "" || err == nil
	b, _ := json.Marshal(map[string]any{
		"loggedIn": in, "authMethod": "claude.ai", "apiProvider": "firstParty",
		"loginExpiresAt": time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
	})
	fmt.Println(string(b))
	if !in {
		return 1
	}
	return 0
}

// printMode is `claude -p`: one answer on stdout, no session. ccdash's
// title request ("[ccdash:summary]" … "=== SESSION <n> ===" on stdin) gets
// a JSON array of "fake title <n>"; anything else gets "ok: <prompt>".
func printMode(args []string) int {
	prompt := args[len(args)-1]
	in, _ := io.ReadAll(os.Stdin)
	if strings.Contains(prompt, "[ccdash:summary]") {
		var items []map[string]any
		for _, m := range regexp.MustCompile(`=== SESSION (\d+)`).FindAllStringSubmatch(string(in), -1) {
			var n int
			fmt.Sscan(m[1], &n)
			items = append(items, map[string]any{"id": n, "title": "fake title " + m[1]})
		}
		b, _ := json.Marshal(items)
		fmt.Println(string(b))
		return 0
	}
	if os.Getenv("FAKECLAUDE_PRINT_HOOKS") != "" {
		// A `claude -p` with a session and hooks, like the real one.
		f := &fake{pid: os.Getpid(), started: time.Now(), model: "claude-fake-1", entrypoint: "sdk-cli", sid: newUUID()}
		f.cwd, _ = os.Getwd()
		home, _ := os.UserHomeDir()
		f.claudeDir = filepath.Join(home, ".claude")
		f.transcript = filepath.Join(f.claudeDir, "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(f.cwd, "-"), f.sid+".jsonl")
		f.hook("SessionStart", map[string]any{"source": "startup", "model": f.model}, "")
		f.hook("UserPromptSubmit", map[string]any{"prompt": prompt}, "")
		f.entry("user", map[string]any{"role": "user", "content": prompt}, nil)
		f.entry("assistant", map[string]any{"role": "assistant", "model": f.model, "id": "msg_" + randHex(8),
			"content": []any{map[string]any{"type": "text", "text": "ok: " + firstLine(prompt)}}}, nil)
		f.hook("Stop", map[string]any{"stop_hook_active": false}, "")
		f.hook("SessionEnd", map[string]any{"reason": "other"}, "")
		fmt.Println("session " + f.sid)
		return 0
	}
	fmt.Println("ok: " + firstLine(prompt))
	return 0
}

func logArgs(args []string) {
	p := os.Getenv("FAKECLAUDE_ARGS_LOG")
	if p == "" {
		return
	}
	b, _ := json.Marshal(args)
	fh, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer fh.Close()
	fh.Write(append(b, '\n'))
}

func (f *fake) end(reason string) {
	f.hook("SessionEnd", map[string]any{"reason": reason}, "")
	_ = os.Remove(filepath.Join(f.claudeDir, "sessions", fmt.Sprintf("%d.json", f.pid)))
}

func (f *fake) printf(format string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fmt.Fprintf(os.Stdout, format, a...)
}

// ---- one turn ---------------------------------------------------------

func (f *fake) turn(text string) {
	f.writeSession("busy")
	f.hook("UserPromptSubmit", map[string]any{"prompt": text}, "")
	f.entry("user", map[string]any{"role": "user", "content": text}, nil)
	f.printf("> %s\r\n", firstLine(text))
	steps := 0
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "@") {
			continue
		}
		steps++
		f.step(l)
		if f.stopped {
			f.stopped = false
			return // Esc: no Stop hook, the row keeps saying active
		}
	}
	if steps == 0 {
		f.say("ok: " + firstLine(text))
	}
	f.hook("Stop", map[string]any{"stop_hook_active": false}, "")
	f.writeSession("idle")
}

func (f *fake) step(l string) {
	verb, rest, _ := strings.Cut(l, " ")
	rest = strings.TrimSpace(rest)
	switch verb {
	case "@say":
		f.say(rest)
	case "@tool", "@perm":
		name, in, _ := strings.Cut(rest, " ")
		f.tool(name, rawJSON(in), verb == "@perm")
	case "@question":
		f.question(strings.Split(rest, "|"))
	case "@mcp":
		// A real claude spends at least a model call before a tool call;
		// without that pause the MCP call could reach the collector before
		// this turn's hooks (hook.sh posts them in the background).
		time.Sleep(thinkTime)
		name, in, _ := strings.Cut(rest, " ")
		f.mcp(name, rawJSON(in))
	case "@screenshot":
		kb, _ := strconv.Atoi(rest)
		f.screenshot(kb)
	case "@statusline":
		f.statusLine(rawJSON(rest))
	case "@sleep":
		d, _ := time.ParseDuration(rest)
		for end := time.After(d); ; {
			select {
			case <-end:
				return
			case m, ok := <-f.in.ch:
				if !ok {
					return
				}
				if strings.HasPrefix(m, "\x1b") {
					f.stopped = true
					f.entry("user", map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "[Request interrupted by user]"}}}, nil)
					return
				}
				f.in.pushBack(m)
			}
		}
	case "@headless":
		cmd := exec.Command(os.Args[0], "-p", rest)
		cmd.Env = append(os.Environ(), "FAKECLAUDE_PRINT_HOOKS=1")
		cmd.Stdin = strings.NewReader("")
		out, _ := cmd.CombinedOutput()
		f.say("headless said: " + strings.TrimSpace(string(out)))
	case "@exit":
		f.exit = true
	default:
		f.say("unknown step " + verb)
	}
}

func (f *fake) say(text string) {
	f.entry("assistant", map[string]any{
		"role": "assistant", "model": f.model, "id": "msg_" + randHex(8),
		"content": []any{map[string]any{"type": "text", "text": text}},
		"usage":   map[string]any{"input_tokens": 10, "output_tokens": len(text)},
	}, nil)
	f.printf("● %s\r\n", text)
}

// screenshot is the operator sending a picture of about kb KB mid-session:
// the prompt holding it, the injected note on where it came from, and Claude
// Code's own record of the request, which repeats the picture. Either line
// alone can be larger than the part of the transcript a viewer reads.
func (f *fake) screenshot(kb int) {
	content := []any{
		map[string]any{"type": "text", "text": "[Image #1] see the screenshot"},
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": strings.Repeat("A", kb<<10)}},
	}
	f.entry("user", map[string]any{"role": "user", "content": content}, nil)
	f.entry("user", map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "[Image: source: /tmp/shot.png]"}}}, map[string]any{"isMeta": true})
	f.writeLine(map[string]any{"type": "api-request-blob", "sessionId": f.sid,
		"message": map[string]any{"role": "user", "content": content}})
}

func (f *fake) tool(name string, in json.RawMessage, needsPermission bool) {
	id := "toolu_" + randHex(10)
	f.entry("assistant", map[string]any{
		"role": "assistant", "model": f.model, "id": "msg_" + randHex(8),
		"content": []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": in}},
	}, nil)
	f.printf("● %s(%s)\r\n", name, string(in))
	base := map[string]any{"tool_name": name, "tool_input": in, "tool_use_id": id}
	f.hook("PreToolUse", base, name)
	allowed := true
	if needsPermission {
		allowed = f.permission(name, in)
	}
	if !allowed {
		f.toolResult(id, "The user doesn't want to proceed with this tool use.", nil, true)
		f.hook("PostToolUseFailure", merge(base, map[string]any{"error": "denied"}), name)
		return
	}
	resp := map[string]any{"stdout": "fake output of " + name, "stderr": "", "interrupted": false}
	f.toolResult(id, "fake output of "+name, resp, false)
	f.hook("PostToolUse", merge(base, map[string]any{"tool_response": resp}), name)
}

// statusLine runs the statusLine command from settings.json the way Claude
// Code refreshes its status line: the status JSON on stdin (session, cwd,
// model, plus the fields given in the step), the output thrown away.
func (f *fake) statusLine(extra json.RawMessage) {
	b, err := os.ReadFile(filepath.Join(f.claudeDir, "settings.json"))
	if err != nil {
		return
	}
	var s struct {
		StatusLine struct {
			Command string `json:"command"`
		} `json:"statusLine"`
	}
	if json.Unmarshal(b, &s) != nil || s.StatusLine.Command == "" {
		return
	}
	st := map[string]any{
		"hook_event_name": "Status", "session_id": f.sid, "transcript_path": f.transcript, "cwd": f.cwd,
		"model":     map[string]any{"id": f.model, "display_name": f.model},
		"workspace": map[string]any{"current_dir": f.cwd, "project_dir": f.cwd},
	}
	var more map[string]any
	if json.Unmarshal(extra, &more) == nil {
		st = merge(st, more)
	}
	body, _ := json.Marshal(st)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", s.StatusLine.Command)
	cmd.Stdin = bytes.NewReader(body)
	_, _ = cmd.Output()
}

// permission runs the PermissionRequest hooks; with no decision it asks on
// the terminal, like Claude Code's own dialog.
func (f *fake) permission(name string, in json.RawMessage) bool {
	switch f.hookDecision("PermissionRequest", map[string]any{"tool_name": name, "tool_input": in}, name) {
	case "allow":
		return true
	case "deny":
		return false
	}
	f.printf("\r\n╭──────────╮\r\n│ %s\r\n│ Do you want to proceed?\r\n│ ❯ 1. Yes\r\n│   2. No\r\n╰──────────╯\r\n", name)
	for {
		k, ok := f.in.key()
		if !ok {
			return false
		}
		switch k {
		case "1", "\r":
			return true
		case "2", "\x1b":
			return false
		}
	}
}

func (f *fake) question(parts []string) {
	q := strings.TrimSpace(parts[0])
	opts := parts[1:]
	id := "toolu_" + randHex(10)
	var optObjs []any
	for _, o := range opts {
		optObjs = append(optObjs, map[string]any{"label": strings.TrimSpace(o), "description": ""})
	}
	in, _ := json.Marshal(map[string]any{"questions": []any{map[string]any{
		"question": q, "header": "Q", "options": optObjs, "multiSelect": false,
	}}})
	// Like Claude Code, the question reaches the transcript only once it
	// is answered; until then it is only on the screen.
	base := map[string]any{"tool_name": "AskUserQuestion", "tool_input": json.RawMessage(in), "tool_use_id": id}
	f.hook("PreToolUse", base, "AskUserQuestion")
	f.hookDecision("PermissionRequest", map[string]any{"tool_name": "AskUserQuestion", "tool_input": json.RawMessage(in)}, "AskUserQuestion")
	var b strings.Builder
	b.WriteString("\r\n────────────────\r\n ☐ Q \r\n\r\n" + q + "\r\n\r\n")
	for i, o := range opts {
		cur := "  "
		if i == 0 {
			cur = "❯ "
		}
		fmt.Fprintf(&b, "%s%d. %s\r\n", cur, i+1, strings.TrimSpace(o))
	}
	fmt.Fprintf(&b, "  %d. Type something.\r\n  %d. Chat about this\r\n\r\nEnter to select · ↑/↓ to navigate · Esc to cancel\r\n", len(opts)+1, len(opts)+2)
	f.printf("%s", b.String())
	answer := ""
	for answer == "" {
		k, ok := f.in.key()
		if !ok {
			return
		}
		if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
			if n := int(k[0] - '1'); n < len(opts) {
				answer = strings.TrimSpace(opts[n])
			}
		}
	}
	f.entry("assistant", map[string]any{
		"role": "assistant", "model": f.model, "id": "msg_" + randHex(8),
		"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "AskUserQuestion", "input": json.RawMessage(in)}},
	}, nil)
	res := map[string]any{"questions": json.RawMessage(in), "answers": map[string]string{q: answer}}
	f.toolResult(id, fmt.Sprintf("User has answered your questions: %q=%q.", q, answer), res, false)
	f.hook("PostToolUse", merge(base, map[string]any{"tool_response": res}), "AskUserQuestion")
	f.printf("● answered %s\r\n", answer)
}

func (f *fake) toolResult(id, text string, res any, isErr bool) {
	var extra map[string]any
	if res != nil {
		extra = map[string]any{"toolUseResult": res}
	}
	f.entry("user", map[string]any{"role": "user", "content": []any{map[string]any{
		"type": "tool_result", "tool_use_id": id, "content": text, "is_error": isErr,
	}}}, extra)
}

// ---- ccdash mcp --------------------------------------------------------

func (f *fake) mcp(name string, args json.RawMessage) {
	id := "toolu_" + randHex(10)
	full := "mcp__ccdash__" + name
	f.entry("assistant", map[string]any{
		"role": "assistant", "model": f.model, "id": "msg_" + randHex(8),
		"content": []any{map[string]any{"type": "tool_use", "id": id, "name": full, "input": args}},
	}, nil)
	base := map[string]any{"tool_name": full, "tool_input": args, "tool_use_id": id}
	f.hook("PreToolUse", base, full)
	out, err := callMCP(name, args)
	if err != nil {
		out = "error: " + err.Error()
	}
	f.toolResult(id, out, []any{map[string]any{"type": "text", "text": out}}, err != nil)
	f.hook("PostToolUse", merge(base, map[string]any{"tool_response": out}), full)
	f.printf("● %s → %s\r\n", full, firstLine(out))
}

func callMCP(name string, args json.RawMessage) (string, error) {
	bin := os.Getenv("FAKECLAUDE_CCDASH")
	if bin == "" {
		bin = "ccdash"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "mcp")
	cmd.Env = os.Environ()
	var in bytes.Buffer
	for i, m := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fakeclaude", "version": "0"}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}},
	} {
		_ = i
		b, _ := json.Marshal(m)
		in.Write(append(b, '\n'))
	}
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		return "", err
	}
	go func() { stdin.Write(in.Bytes()) }()
	defer func() { stdin.Close(); _ = cmd.Wait() }()
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &resp) != nil || resp.ID != 2 {
			continue
		}
		if resp.Error != nil {
			return "", fmt.Errorf("%s", resp.Error.Message)
		}
		var t []string
		for _, c := range resp.Result.Content {
			t = append(t, c.Text)
		}
		if resp.Result.IsError {
			return "", fmt.Errorf("%s", strings.Join(t, "\n"))
		}
		return strings.Join(t, "\n"), nil
	}
	return "", fmt.Errorf("ccdash mcp gave no answer")
}

// ---- files -------------------------------------------------------------

func (f *fake) writeSession(status string) {
	dir := filepath.Join(f.claudeDir, "sessions")
	_ = os.MkdirAll(dir, 0o755)
	now := time.Now().UnixMilli()
	b, _ := json.Marshal(map[string]any{
		"pid": f.pid, "sessionId": f.sid, "cwd": f.cwd, "startedAt": f.started.UnixMilli(),
		"kind": "interactive", "entrypoint": "cli", "name": fmt.Sprintf("fake-%d", f.pid),
		"status": status, "updatedAt": now, "statusUpdatedAt": now,
	})
	p := filepath.Join(dir, fmt.Sprintf("%d.json", f.pid))
	_ = os.WriteFile(p+".tmp", b, 0o600)
	_ = os.Rename(p+".tmp", p)
}

func (f *fake) entry(kind string, msg map[string]any, extra map[string]any) {
	u := newUUID()
	e := map[string]any{
		"type": kind, "uuid": u, "parentUuid": nilIfEmpty(f.lastUUID), "sessionId": f.sid,
		"cwd": f.cwd, "timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"entrypoint": f.entrypoint, "userType": "external", "isSidechain": false, "version": "fake",
		"message": msg,
	}
	for k, v := range extra {
		e[k] = v
	}
	f.lastUUID = u
	f.writeLine(e)
}

func (f *fake) writeLine(e map[string]any) {
	b, _ := json.Marshal(e)
	fh, err := os.OpenFile(f.transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer fh.Close()
	fh.Write(append(b, '\n'))
}

// ---- hooks -------------------------------------------------------------

type hookDef struct {
	Type           string            `json:"type"`
	Command        string            `json:"command"`
	URL            string            `json:"url"`
	Headers        map[string]string `json:"headers"`
	AllowedEnvVars []string          `json:"allowedEnvVars"`
	Timeout        int               `json:"timeout"`
}

type matcherGroup struct {
	Matcher string    `json:"matcher"`
	Hooks   []hookDef `json:"hooks"`
}

func (f *fake) hooksFor(event, tool string) []hookDef {
	b, err := os.ReadFile(filepath.Join(f.claudeDir, "settings.json"))
	if err != nil {
		return nil
	}
	var s struct {
		Hooks map[string][]matcherGroup `json:"hooks"`
	}
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	var out []hookDef
	for _, g := range s.Hooks[event] {
		if g.Matcher != "" && g.Matcher != "*" && tool != "" {
			if re, err := regexp.Compile("^(" + g.Matcher + ")$"); err == nil && !re.MatchString(tool) {
				continue
			}
		}
		out = append(out, g.Hooks...)
	}
	return out
}

func (f *fake) payload(event string, extra map[string]any) []byte {
	p := map[string]any{
		"session_id": f.sid, "transcript_path": f.transcript, "cwd": f.cwd,
		"hook_event_name": event, "permission_mode": orDefault(f.mode, "default"),
	}
	for k, v := range extra {
		p[k] = v
	}
	b, _ := json.Marshal(p)
	return b
}

func (f *fake) hook(event string, extra map[string]any, tool string) {
	f.hookDecision(event, extra, tool)
}

// hookDecision runs every hook for the event and returns the
// PermissionRequest behavior one of them decided ("" for none).
func (f *fake) hookDecision(event string, extra map[string]any, tool string) string {
	body := f.payload(event, extra)
	decision := ""
	for _, h := range f.hooksFor(event, tool) {
		timeout := time.Duration(h.Timeout) * time.Second
		if timeout <= 0 {
			timeout = 60 * time.Second
		}
		var out []byte
		switch h.Type {
		case "command":
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			cmd := exec.CommandContext(ctx, "sh", "-c", h.Command)
			cmd.Stdin = bytes.NewReader(body)
			cmd.Env = append(os.Environ(), "CLAUDE_CODE_ENTRYPOINT="+f.entrypoint, "CLAUDE_PROJECT_DIR="+f.cwd)
			out, _ = cmd.Output()
			cancel()
		case "http":
			req, err := http.NewRequest(http.MethodPost, h.URL, bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			for k, v := range h.Headers {
				req.Header.Set(k, expand(v, h.AllowedEnvVars))
			}
			resp, err := (&http.Client{Timeout: timeout}).Do(req)
			if err != nil {
				continue
			}
			out, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		var r struct {
			HookSpecificOutput struct {
				Decision struct {
					Behavior string `json:"behavior"`
				} `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		if json.Unmarshal(out, &r) == nil && r.HookSpecificOutput.Decision.Behavior != "" {
			decision = r.HookSpecificOutput.Decision.Behavior
		}
	}
	return decision
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// expand fills ${VAR} / $VAR from the environment, but only for the
// variables the hook lists in allowedEnvVars (Claude Code's rule).
func expand(v string, allowed []string) string {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	return envRef.ReplaceAllStringFunc(v, func(m string) string {
		name := strings.Trim(m, "${}")
		if !ok[name] {
			return ""
		}
		return os.Getenv(name)
	})
}

// ---- input -------------------------------------------------------------

// input turns the terminal's bytes into lines (Enter ends one; bracketed
// paste markers are dropped, a pasted newline stays in the line) and single
// keys for dialogs.
type input struct {
	ch   chan string
	back []string
}

func (in *input) pushBack(m string) { in.back = append(in.back, m) }

func (in *input) next() (string, bool) {
	if len(in.back) > 0 {
		m := in.back[0]
		in.back = in.back[1:]
		return m, true
	}
	m, ok := <-in.ch
	return m, ok
}

func newInput(r io.Reader) *input {
	in := &input{ch: make(chan string, 64)}
	go func() {
		br := bufio.NewReader(r)
		var buf []rune
		pasting := false
		for {
			c, _, err := br.ReadRune()
			if err != nil {
				close(in.ch)
				return
			}
			if c == 0x1b {
				seq := readEscape(br)
				switch seq {
				case "[200~":
					pasting = true
				case "[201~":
					pasting = false
				default:
					in.ch <- "\x1b" + seq
				}
				continue
			}
			if pasting {
				if c == '\r' {
					c = '\n'
				}
				buf = append(buf, c)
				continue
			}
			switch {
			case c == '\r' || c == '\n':
				in.ch <- "\r" + string(buf)
				buf = buf[:0]
			case c == 0x04 || c == 0x03:
				close(in.ch)
				return
			case c == 0x7f:
				if len(buf) > 0 {
					buf = buf[:len(buf)-1]
				}
			default:
				buf = append(buf, c)
				if len(buf) == 1 {
					// A lone key may be a dialog answer; the line reader
					// ignores it when more follows.
					in.ch <- "k" + string(c)
				}
			}
		}
	}()
	return in
}

func readEscape(br *bufio.Reader) string {
	if br.Buffered() == 0 {
		return "" // a lone Esc: a sequence arrives in one piece
	}
	var b strings.Builder
	for i := 0; i < 8; i++ {
		br2, err := br.Peek(1)
		if err != nil {
			break
		}
		c, _ := br.ReadByte()
		b.WriteByte(c)
		if i > 0 && (br2[0] >= 0x40 && br2[0] <= 0x7e) {
			break
		}
	}
	return b.String()
}

// line waits for Enter and returns what was typed since the last one.
func (in *input) line() (string, bool) {
	for {
		m, ok := in.next()
		if !ok {
			return "", false
		}
		if strings.HasPrefix(m, "\r") {
			return m[1:], true
		}
	}
}

// key waits for one key: a digit, Enter ("\r") or an escape sequence.
func (in *input) key() (string, bool) {
	for {
		m, ok := in.next()
		if !ok {
			return "", false
		}
		switch {
		case strings.HasPrefix(m, "k"):
			// "1" then Enter arrives as the key and a one-character line;
			// drop that line so it doesn't become the next prompt.
			k := m[1:]
			select {
			case n, ok := <-in.ch:
				if ok && n != "\r"+k {
					in.pushBack(n)
				}
			case <-time.After(150 * time.Millisecond):
			}
			return k, true
		case m == "\r":
			return "\r", true
		case strings.HasPrefix(m, "\r"):
			// a digit followed by Enter: the digit already went out as a key
		case strings.HasPrefix(m, "\x1b"):
			return "\x1b", true
		}
	}
}

// ---- helpers -----------------------------------------------------------

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func rawJSON(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" || !json.Valid([]byte(s)) {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(l) > 80 {
		l = l[:80]
	}
	return l
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
