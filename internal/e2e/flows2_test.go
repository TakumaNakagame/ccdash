package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// mcpCall is one "@mcp tool {args}" line for a fakeclaude prompt.
func mcpCall(tool string, args map[string]any) string {
	b, _ := json.Marshal(args)
	return "@mcp " + tool + " " + string(b)
}

// runTurn types a turn into a hosted session and waits until the
// transcript holds the marker its last line says.
func (s *stack) runTurn(key, id string, lines ...string) string {
	s.t.Helper()
	marker := "turn-done-" + randName()
	lines = append(lines, "@say "+marker)
	s.input(key, map[string]any{"text": strings.Join(lines, "\n"), "submit": true})
	// The marker is in the prompt too: wait for claude to have said it.
	eventually(s.t, 30*time.Second, "turn "+marker, func() bool {
		return strings.Contains(s.transcriptText(id), `"text":"`+marker+`"`)
	})
	return s.transcriptText(id)
}

func randName() string { return time.Now().Format("150405.000000000") }

// idleSession starts a hosted session and waits for its first turn to end.
func (s *stack) idleSession(prompt string, extra map[string]any) (key, id string) {
	s.t.Helper()
	req := map[string]any{"prompt": prompt}
	for k, v := range extra {
		req[k] = v
	}
	key = s.start(req)
	id = s.sessionOfPTY(key)
	eventually(s.t, 20*time.Second, "first turn over", func() bool {
		r, _ := s.sessionByID(id)
		return r.Status == "idle"
	})
	return key, id
}

// rawSession is a GET /api/sessions row as a map, for fields the session
// struct doesn't carry.
func (s *stack) rawSession(id string) map[string]any {
	s.t.Helper()
	for _, q := range []string{"/api/sessions", "/api/sessions?archived=1"} {
		var rows []map[string]any
		s.getJSON(q, &rows)
		for _, r := range rows {
			if r["session_id"] == id {
				return r
			}
		}
	}
	return nil
}

// F7: organizing through the MCP tools a session calls — pin, watch later,
// grid, color, title, project, rename the project, seen, archive — lands
// on the rows the clients read.
func TestFlowOrganizeViaMCP(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	_, other := s.idleSession("the one to organize", nil)
	key, id := s.idleSession("organizer", nil)
	ref := map[string]any{"sessions": []string{other}}
	with := func(kv ...any) map[string]any {
		m := map[string]any{"sessions": []string{other}}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	s.runTurn(key, id,
		mcpCall("set_pinned", with("pinned", true)),
		mcpCall("set_later", with("later", true)),
		mcpCall("set_grid", with("grid", true)),
		mcpCall("set_color", with("color", "#123456")),
		mcpCall("set_title", map[string]any{"session": other, "title": "renamed by mcp"}),
		mcpCall("set_project", with("project", "proj-old")),
		mcpCall("mark_seen", ref),
	)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("row: %v\nturns:\n%s", s.rawSession(other), tail(s.transcriptText(id), 4000))
		}
	})
	eventually(t, 10*time.Second, "organized row", func() bool {
		r := s.rawSession(other)
		return r != nil && r["favorite"] == true && r["grid"] == true && r["color"] == "#123456" &&
			r["custom_title"] == "renamed by mcp" && r["project"] == "proj-old" && r["unseen"] != true &&
			r["later_at"] != nil
	})
	s.runTurn(key, id, mcpCall("rename_project", map[string]any{"from": "proj-old", "to": "proj-new"}))
	eventually(t, 10*time.Second, "project renamed", func() bool {
		r := s.rawSession(other)
		return r != nil && r["project"] == "proj-new"
	})
	var projects []map[string]any
	s.getJSON("/api/projects", &projects)
	names := ""
	for _, p := range projects {
		names += " " + p["name"].(string)
	}
	if !strings.Contains(names, "proj-new") || strings.Contains(names, "proj-old") {
		t.Errorf("projects after rename:%s", names)
	}
	s.runTurn(key, id, mcpCall("set_pinned", with("pinned", false)), mcpCall("set_later", with("later", false)),
		mcpCall("set_archived", with("archived", true)))
	eventually(t, 10*time.Second, "archived", func() bool {
		r := s.rawSession(other)
		return r != nil && r["archived"] == true
	})
}

// F8: tasks — Claude adds and moves a task through MCP; the collector's
// API (what the portal and the app read) shows it, and a person-sized edit
// through the API shows back in list_tasks.
func TestFlowTasks(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key, id := s.idleSession("task keeper", nil)
	t.Cleanup(func() {
		if t.Failed() {
			_, b := s.do(http.MethodGet, "/api/tasks", nil)
			t.Logf("GET /api/tasks: %s\nturns:\n%s", tail(string(b), 1500), tail(s.transcriptText(id), 3000))
		}
	})
	s.runTurn(key, id, mcpCall("add_task", map[string]any{"title": "write the e2e flows", "priority": 1}))
	var tasks []map[string]any
	eventually(t, 10*time.Second, "task listed by the API", func() bool {
		var out struct {
			Tasks []map[string]any `json:"tasks"`
		}
		code, b := s.do(http.MethodGet, "/api/tasks", nil)
		if code != 200 {
			return false
		}
		if json.Unmarshal(b, &out) != nil || len(out.Tasks) == 0 {
			_ = json.Unmarshal(b, &tasks)
		} else {
			tasks = out.Tasks
		}
		for _, x := range tasks {
			if x["title"] == "write the e2e flows" {
				return true
			}
		}
		return false
	})
	var taskID any
	for _, x := range tasks {
		if x["title"] == "write the e2e flows" {
			taskID = x["id"]
		}
	}
	ref := "#" + strings.TrimSuffix(strings.TrimSuffix(jsonText(taskID), ".0"), "")
	tx := s.runTurn(key, id, mcpCall("set_task_status", map[string]any{"task": ref, "status": "doing", "why": "started"}),
		mcpCall("list_tasks", map[string]any{}))
	if !strings.Contains(tx, "doing") {
		t.Errorf("list_tasks doesn't show the new status:\n%s", tail(tx, 1500))
	}
	s.postOK("/api/tasks/"+jsonText(taskID), map[string]any{"title": "write the e2e flows (edited)"})
	tx = s.runTurn(key, id, mcpCall("get_task", map[string]any{"task": ref}))
	if !strings.Contains(tx, "(edited)") {
		t.Errorf("an API edit doesn't show in get_task:\n%s", tail(tx, 1500))
	}
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return strings.Trim(string(b), `"`)
}

// F9: start_session with a model and effort starts claude with them; the
// operator's common notes are appended to an orchestrated brief.
func TestFlowStartOptionsAndNotes(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	code, b := s.do(http.MethodPut, "/api/brief-common", map[string]any{"brief": "NOTE-FROM-OPERATOR: say hi first"})
	if code/100 != 2 {
		t.Fatalf("PUT brief-common: %d %s", code, b)
	}
	var info map[string]any
	s.getJSON("/api/start-info?project=", &info)
	key, id := s.idleSession("parent", nil)
	s.runTurn(key, id, mcpCall("start_session", map[string]any{
		"prompt": "child with options\n@say child ok", "cwd": s.work(), "in_place": "e2e", "model": "claude-test-9", "effort": "high",
	}))
	var child session
	eventually(t, 30*time.Second, "child row", func() bool {
		for _, r := range s.sessions() {
			if r.Parent == id {
				child = r
				return true
			}
		}
		return false
	})
	args, _ := os.ReadFile(s.argsLog)
	if !strings.Contains(string(args), `"--model","claude-test-9"`) || !strings.Contains(string(args), `"--effort","high"`) {
		t.Errorf("claude was not started with the model / effort:\n%s", args)
	}
	_, brief := s.do(http.MethodGet, "/api/sessions/"+child.SessionID+"/brief", nil)
	if !strings.Contains(string(brief), "NOTE-FROM-OPERATOR") {
		t.Errorf("the common notes are not in the child's brief: %s", brief)
	}
}

// F10: a machine whose Claude Code is logged out shows it on GET /api/login
// and in MCP overview; signing in through the API (URL, then the code)
// clears it.
func TestFlowLogin(t *testing.T) {
	t.Parallel()
	s := newStack(t, withEnv("FAKECLAUDE_LOGGED_OUT=1"))
	loggedIn := func() (bool, bool) {
		var st map[string]any
		s.getJSON("/api/login", &st)
		v, ok := st["expired"].(bool)
		return !v, ok
	}
	eventually(t, 20*time.Second, "logged out reported", func() bool {
		v, ok := loggedIn()
		return ok && !v
	})
	key, id := s.idleSession("look", nil)
	if tx := s.runTurn(key, id, mcpCall("overview", map[string]any{})); !strings.Contains(tx, "login_expired") {
		t.Errorf("overview doesn't report the expired login:\n%s", tail(tx, 1500))
	}
	var flow map[string]any
	if err := json.Unmarshal(s.postOK("/api/login/start", map[string]any{}), &flow); err != nil {
		t.Fatal(err)
	}
	if u, _ := flow["url"].(string); !strings.Contains(u, "oauth") {
		t.Fatalf("no sign-in URL: %v", flow)
	}
	s.postOK("/api/login/code", map[string]any{"id": flow["id"], "code": "FAKECODE-12345678"})
	eventually(t, 20*time.Second, "logged in again", func() bool {
		v, ok := loggedIn()
		return ok && v
	})
}

// F11: a question drawn on claude's screen (not yet in the transcript)
// makes the session need the operator; the keys a person presses answer
// it.
func TestFlowScreenQuestion(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	key := s.start(map[string]any{"prompt": "ask\n@question Pick a fruit?|Apple|Banana\n@say picked"})
	id := s.sessionOfPTY(key)
	eventually(t, 20*time.Second, "needs you from the screen", func() bool {
		r, _ := s.sessionByID(id)
		return r.Attention == "needs_you"
	})
	s.input(key, map[string]any{"keys": "2"})
	eventually(t, 20*time.Second, "answered Banana", func() bool {
		tx := s.transcriptText(id)
		return strings.Contains(tx, "picked") && strings.Contains(tx, `"Banana"`)
	})
}

// F12: settings read and written through the API (the TUI and remote
// mode), usage totals from the transcript, and the status line a session
// posts.
func TestFlowSettingsUsageStatusline(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	code, b := s.do(http.MethodPut, "/api/settings/default_effort", map[string]any{"value": "low"})
	if code/100 != 2 {
		t.Fatalf("PUT setting: %d %s", code, b)
	}
	var set map[string]any
	s.getJSON("/api/settings", &set)
	if !strings.Contains(jsonText(set), `low`) {
		t.Errorf("setting not read back: %v", set)
	}
	if code, _ := s.do(http.MethodPut, "/api/settings/session_setup_command", map[string]any{"value": "touch /tmp/x"}); code/100 == 2 {
		t.Errorf("a local-only setting was writable through the API")
	}
	_, id := s.idleSession("usage\n@say some words for the usage count", nil)
	eventually(t, 20*time.Second, "usage counted", func() bool {
		code, b := s.do(http.MethodGet, "/api/sessions/"+id+"/usage", nil)
		return code == 200 && strings.Contains(string(b), "output")
	})
	sl := map[string]any{"session_id": id, "model": map[string]any{"display_name": "Fake"}, "cost": map[string]any{"total_cost_usd": 0.01}}
	s.postOK("/hooks/statusline", sl)
	eventually(t, 5*time.Second, "status line kept", func() bool {
		code, b := s.do(http.MethodGet, "/api/sessions/"+id+"/statusline", nil)
		return code == 200 && strings.Contains(string(b), "Fake")
	})
}
