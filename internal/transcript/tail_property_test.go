package transcript

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/quick"
	"time"
)

// TestLoadTailIsASuffix: the right pane reads only the end of a transcript
// (LoadTail, for the 30 MB ones); whatever the budget, what it returns is
// exactly the end of what a full Load returns — no message cut in half,
// none invented, none reordered. (A budget shorter than the last record
// returns nothing rather than half of it.)
func TestLoadTailIsASuffix(t *testing.T) {
	dir := t.TempDir()
	f := func(seed int64) bool {
		r := rand.New(rand.NewSource(seed))
		p := filepath.Join(dir, fmt.Sprintf("t-%d.jsonl", seed))
		var b strings.Builder
		ts := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i < r.Intn(60); i++ {
			ts = ts.Add(time.Second)
			text := strings.Repeat("あいう word ", 1+r.Intn(40)) + fmt.Sprint(i)
			var e map[string]any
			if r.Intn(2) == 0 {
				e = map[string]any{"type": "user", "timestamp": ts.Format(time.RFC3339), "message": map[string]any{"role": "user", "content": text}}
			} else {
				e = map[string]any{"type": "assistant", "timestamp": ts.Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}}
			}
			line, _ := json.Marshal(e)
			b.Write(line)
			b.WriteByte('\n')
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		all, err := Load(p)
		if err != nil {
			return false
		}
		tail, err := LoadTail(p, int64(1+r.Intn(b.Len()+10)))
		if err != nil || len(tail) > len(all) {
			return false
		}
		if len(tail) == 0 {
			return true // a budget shorter than the last record gives nothing, by design
		}
		return reflect.DeepEqual(tail, all[len(all)-len(tail):])
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 3000}); err != nil {
		t.Fatal(err)
	}
}
