package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if m := Models(); m != nil {
		t.Errorf("before Codex ran: %+v", m)
	}
	cache := `{"models":[
	 {"slug":"gpt-6.3-astra","display_name":"GPT-6.3-Astra","visibility":"list","default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"},{"effort":"ultra"},{"effort":"persistent"}]},
	 {"slug":"gpt-reserve","display_name":"GPT-Reserve","visibility":"hide","supported_reasoning_levels":[{"effort":"low"}]}]}`
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []Model{{ID: "gpt-6.3-astra", Name: "GPT-6.3-Astra", Efforts: []string{"low", "ultra"}, DefaultEffort: "low"}}
	if got := Models(); !reflect.DeepEqual(got, want) {
		t.Errorf("models = %+v", got)
	}

	// The status line: the record's own numbers (a real one's shape), a
	// /model between turns included.
	dir := filepath.Join(home, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-12-19T21-00-00-01a28e30-f7d1-7ab3-94d7-97926a49c0d4.jsonl")
	rec := `{"timestamp":"2026-12-19T12:00:00Z","type":"turn_context","payload":{"model":"gpt-6.2-sol","effort":"high"}}
{"timestamp":"2026-12-19T12:00:01Z","type":"event_msg","payload":{"type":"token_count","info":null,"rate_limits":null}}
{"timestamp":"2026-12-19T12:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":90243},"last_token_usage":{"total_tokens":25840},"model_context_window":258400},"rate_limits":{"primary":{"used_percent":4.0,"window_minutes":300,"resets_at":1797682454},"secondary":{"used_percent":1.5,"window_minutes":10080,"resets_at":1798279200}}}}
{"timestamp":"2026-12-19T12:00:03Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6.3-astra","reasoning_effort":"low"}}}
`
	if err := os.WriteFile(path, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	st, ok := StatusOf(path)
	if !ok {
		t.Fatal("no status")
	}
	b, _ := json.Marshal(st.StatusLine())
	const line = `{"context_window":{"context_window_size":258400,"total_input_tokens":25840,"used_percentage":10},"model":{"display_name":"GPT-6.3-Astra low","effort":"low","id":"gpt-6.3-astra"},"rate_limits":{"five_hour":{"resets_at":1797682454,"used_percentage":4},"seven_day":{"resets_at":1798279200,"used_percentage":1.5}}}`
	if string(b) != line {
		t.Errorf("status line\n got %s\nwant %s", b, line)
	}
	if _, ok := StatusOf("/x/0b34e8e5-8467-47ae-82a1-b6c40df29d57.jsonl"); ok {
		t.Error("a Claude transcript has no Codex status")
	}
}
