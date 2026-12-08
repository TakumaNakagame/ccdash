package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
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
