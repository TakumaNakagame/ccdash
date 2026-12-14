package discovery

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConnLostAt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sess-1.jsonl")
	content := `{"type":"user","sessionId":"sess-1","cwd":"/w","timestamp":"2026-12-14T00:06:00Z","message":{"role":"user","content":"copy the files"}}` + "\n" +
		`{"type":"assistant","sessionId":"sess-1","timestamp":"2026-12-14T00:06:01Z","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: Connection lost mid-response. The response above may be incomplete."}]},"error":"server_error","isApiErrorMessage":true,"apiError":"connection_failed"}` + "\n" +
		`{"type":"last-prompt","lastPrompt":"copy the files"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 14, 0, 6, 1, 0, time.UTC)
	if got := ConnLostAt(path); !got.Equal(want) {
		t.Fatalf("ConnLostAt = %v, want %v", got, want)
	}
	if got := AuthFailedAt(path); !got.IsZero() {
		t.Fatalf("AuthFailedAt = %v on a lost connection, want zero", got)
	}

	// Someone (or ccdash) went on: the error is no longer the newest message.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"type":"user","sessionId":"sess-1","timestamp":"2026-12-14T00:08:00Z","message":{"role":"user","content":"go on"}}` + "\n")
	f.Close()
	if got := ConnLostAt(path); !got.IsZero() {
		t.Fatalf("ConnLostAt = %v after a new prompt, want zero", got)
	}
}

func TestConnLostLineOtherErrors(t *testing.T) {
	for _, line := range []string{
		`{"type":"assistant","error":"authentication_failed","isApiErrorMessage":true}`,
		`{"type":"assistant","error":"server_error","isApiErrorMessage":true,"apiError":"overloaded"}`,
		`{"type":"assistant","message":{"content":"apiError connection_failed is just text here"}}`,
	} {
		if ConnLostLine(line) {
			t.Errorf("ConnLostLine(%s) = true", line)
		}
	}
}
