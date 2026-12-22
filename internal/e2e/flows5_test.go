package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// F-senders: an outside sender (docs/decisions/0013-external-senders.md)
// registered with `ccdash sender add` types into a session that declared
// it waits for an answer: the text reaches claude as the operator's input
// (no [ccdash 伝言] header), the collector records it with the sender's
// look and finds the transcript entry it became, and a retry with the same
// ref is not typed twice.
func TestFlowOutsideSender(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	tok := senderToken(t, s, "poco", "ポコ", "#f97316")
	ext := func(method, path string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, s.url(path), rd)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	key := s.start(map[string]any{"prompt": "ask me\n@say which one?\n@mcp set_status {\"status\":\"answer\",\"note\":\"pick A or B\"}"})
	sid := s.sessionOfPTY(key)
	var ref string
	eventually(t, 40*time.Second, "the session is listed ready for an answer", func() bool {
		code, b := ext("GET", "/ext/sessions?wait=answer", nil)
		var rows []struct {
			SessionID string `json:"session_id"`
			Ref       string `json:"ref"`
			Ready     bool   `json:"ready"`
		}
		if code != 200 || json.Unmarshal(b, &rows) != nil {
			return false
		}
		for _, r := range rows {
			if r.SessionID == sid && r.Ready {
				ref = r.Ref
				return true
			}
		}
		return false
	})

	body := map[string]any{"text": "A にして\n@say poco answer reached", "require_wait": []string{"answer"}, "ref": "slack:1"}
	code, b := ext("POST", "/ext/sessions/"+url.PathEscape(ref)+"/input", body)
	if code != 200 || !strings.Contains(string(b), `"delivered"`) {
		t.Fatalf("input = %d %s", code, b)
	}
	eventually(t, 30*time.Second, "claude answers the relayed input", func() bool {
		return strings.Contains(s.transcriptText(sid), "poco answer reached")
	})
	if tx := s.transcriptText(sid); strings.Contains(tx, "ccdash 伝言") {
		t.Errorf("the relayed input got a message header:\n%s", tx)
	}
	eventually(t, 30*time.Second, "the input is matched to its transcript entry", func() bool {
		var ins []struct {
			Sender, Label, Color string
			EntryUUID            string `json:"entry_uuid"`
		}
		s.getJSON("/api/sessions/"+sid+"/inputs", &ins)
		return len(ins) == 1 && ins[0].Label == "ポコ" && ins[0].Color == "#f97316" && ins[0].EntryUUID != ""
	})
	// A retry of the same ref answers from the record.
	if code, b := ext("POST", "/ext/sessions/"+sid+"/input", body); code != 200 || !strings.Contains(string(b), `"duplicate"`) {
		t.Errorf("retry = %d %s", code, b)
	}
	// The loopback token is not a sender token.
	if code, _ := s.do("GET", "/ext/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("/ext with the loopback token = %d", code)
	}
}

// F-mcp-sender: `ccdash mcp --sender duet` (docs/decisions/0014) is how a
// front end behind an MCP gateway hands work over: the sessions it starts
// have the sender as their parent, their first prompt is marked as the
// sender's, my_sessions lists them, tell_session reaches them under the
// sender's [ccdash 伝言] line, and nothing beyond its seven tools is offered.
func TestFlowMCPSender(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	tok := senderToken(t, s, "duet", "Duet", "#2563eb")
	cmd := exec.Command(s.bin, "mcp", "--sender", "duet", "--remote-url", s.url(""))
	cmd.Env = append(append([]string{}, s.env...), "CCDASH_SENDER_TOKEN="+tok)
	in, _ := cmd.StdinPipe()
	outPipe, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := bufio.NewScanner(outPipe)
	lines.Buffer(make([]byte, 1<<20), 8<<20)
	id := 0
	rpc := func(method string, params any) map[string]any {
		t.Helper()
		id++
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if _, err := in.Write(append(b, '\n')); err != nil {
			t.Fatalf("write: %v (%s)", err, stderr.String())
		}
		if !lines.Scan() {
			t.Fatalf("%s: no answer (%s)", method, stderr.String())
		}
		var resp struct {
			Result map[string]any
		}
		if err := json.Unmarshal(lines.Bytes(), &resp); err != nil {
			t.Fatalf("%s: %v %s", method, err, lines.Bytes())
		}
		return resp.Result
	}
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		r := rpc("tools/call", map[string]any{"name": tool, "arguments": args})
		text := ""
		if c, _ := r["content"].([]any); len(c) > 0 {
			text, _ = c[0].(map[string]any)["text"].(string)
		}
		isErr, _ := r["isError"].(bool)
		return text, isErr
	}

	if ins, _ := rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})["instructions"].(string); !strings.Contains(ins, `outside sender "duet"`) || strings.Contains(ins, "set_status") {
		t.Errorf("instructions = %q", ins)
	}
	var names []string
	for _, x := range rpc("tools/list", map[string]any{})["tools"].([]any) {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "overview,list_projects,list_sessions,get_session,my_sessions,start_session,tell_session" {
		t.Errorf("tools = %v", names)
	}
	if text, isErr := call("stop_session", map[string]any{"session": "1"}); !isErr || !strings.Contains(text, "not available") {
		t.Errorf("stop_session = %v %s", isErr, text)
	}

	text, isErr := call("start_session", map[string]any{"cwd": s.work(), "in_place": "e2e", "prompt": "job from duet\n@say duet job done"})
	if isErr {
		t.Fatalf("start_session: %s", text)
	}
	var started struct {
		SessionID string `json:"session_id"`
		Started   string `json:"started"`
	}
	_ = json.Unmarshal([]byte(text), &started)
	sid := started.SessionID
	if sid == "" {
		sid = s.sessionOfPTY(started.Started)
	}
	eventually(t, 40*time.Second, "the child's row names the sender as its parent", func() bool {
		x, ok := s.sessionByID(sid)
		return ok && x.Parent == "sender:duet"
	})
	eventually(t, 30*time.Second, "the child does the job", func() bool {
		return strings.Contains(s.transcriptText(sid), "duet job done")
	})
	eventually(t, 30*time.Second, "the first prompt is marked as Duet's", func() bool {
		var ins []struct {
			Label     string
			Ref       string
			EntryUUID string `json:"entry_uuid"`
		}
		s.getJSON("/api/sessions/"+sid+"/inputs", &ins)
		return len(ins) == 1 && ins[0].Label == "Duet" && strings.HasPrefix(ins[0].Ref, "start:") && ins[0].EntryUUID != ""
	})
	if text, isErr := call("my_sessions", map[string]any{}); isErr || !strings.Contains(text, sid) {
		t.Errorf("my_sessions = %v %s", isErr, text)
	}
	if text, isErr := call("tell_session", map[string]any{"session": sid, "text": "one more fact\n@say told ok"}); isErr {
		t.Fatalf("tell_session: %s", text)
	}
	eventually(t, 40*time.Second, "the child gets the message under Duet's line", func() bool {
		tx := s.transcriptText(sid)
		return strings.Contains(tx, "送り手 Duet から") && strings.Contains(tx, "told ok")
	})
	// A session it didn't start is out of reach.
	other := s.sessionOfPTY(s.start(map[string]any{"prompt": "mine\n@say ok"}))
	if text, isErr := call("tell_session", map[string]any{"session": other, "text": "hi"}); !isErr {
		t.Errorf("tell_session to the operator's own session = %s", text)
	}
	// The loopback token doesn't open the sender's routes.
	if code, _ := s.do("POST", "/ext/start", map[string]any{"cwd": s.work()}); code != http.StatusUnauthorized {
		t.Errorf("/ext/start with the loopback token = %d", code)
	}
}
