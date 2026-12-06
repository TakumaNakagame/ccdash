package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestStreamKeepsInputSentWithHandshake: a raw-stream client (the hub's
// terminal bridge, the TUI's fullscreen attach) sends its size line and,
// possibly in the same packet, the first keystrokes. Those must reach the
// child. (The handshake was read with a json.Decoder, which read ahead and
// dropped them.)
func TestStreamKeepsInputSentWithHandshake(t *testing.T) {
	old := newPTYCommand
	newPTYCommand = func(args ...string) *exec.Cmd { return exec.Command("sh", "-c", "cat") }
	t.Cleanup(func() { newPTYCommand = old })

	s := &Server{ptyMap: map[string]*ptyEntry{}}
	ts := httptest.NewServer(http.HandlerFunc(s.handlePTY))
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/pty/start", "application/json", strings.NewReader(`{"cols":40,"rows":5}`))
	if err != nil {
		t.Fatal(err)
	}
	var started struct{ PtyKey string }
	_ = json.NewDecoder(resp.Body).Decode(&started)
	resp.Body.Close()
	t.Cleanup(func() {
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/pty/"+started.PtyKey, nil)
		if r, err := http.DefaultClient.Do(req); err == nil {
			r.Body.Close()
		}
	})

	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /pty/%s/stream HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: pty-raw\r\n\r\n", started.PtyKey)
	br := bufio.NewReader(conn)
	r, err := http.ReadResponse(br, nil)
	if err != nil || r.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", err, r)
	}
	// The size line and the first keys in one write.
	if _, err := conn.Write([]byte(`{"cols":40,"rows":5}` + "\nfirstkeys\r")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var got strings.Builder
	buf := make([]byte, 4096)
	for !strings.Contains(got.String(), "firstkeys") {
		n, err := br.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			t.Fatalf("the keys sent with the handshake never reached the child; output: %q (%v)", got.String(), err)
		}
	}
}
