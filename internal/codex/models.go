package codex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
)

// Efforts are the reasoning levels ccdash offers and accepts for Codex.
// "persistent" is left out: it is a mode that works on for hours by itself
// and spends the plan while nobody looks; it is started in Codex (/goal).
var Efforts = []string{"low", "medium", "high", "xhigh", "max", "ultra"}

// ValidEffort reports whether e is "" or one of Efforts.
func ValidEffort(e string) bool { return e == "" || slices.Contains(Efforts, e) }

// Model is one entry of the models this machine's Codex may use.
type Model struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort,omitempty"`
}

// Models is what Codex last learned about the signed-in account's models
// (its models_cache.json), newest first as Codex lists them; nil when it
// hasn't been used yet.
func Models() []Model {
	home, err := Home()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	if err != nil {
		return nil
	}
	var c struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Default    string `json:"default_reasoning_level"`
			Levels     []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	var out []Model
	for _, m := range c.Models {
		if m.Slug == "" || m.Visibility != "list" {
			continue
		}
		x := Model{ID: m.Slug, Name: m.Name, DefaultEffort: m.Default, Efforts: []string{}}
		if x.Name == "" {
			x.Name = m.Slug
		}
		for _, l := range m.Levels {
			if slices.Contains(Efforts, l.Effort) {
				x.Efforts = append(x.Efforts, l.Effort)
			}
		}
		out = append(out, x)
	}
	return out
}

// Status is what a session's record last said about its model and limits.
type Status struct {
	Model, Effort string
	// ContextUsed of ContextWindow tokens went into the last request.
	ContextUsed, ContextWindow int64
	// Limits are the plan's usage windows, e.g. 300 and 10080 minutes.
	Limits []Limit
}

// Limit is one usage window of the plan.
type Limit struct {
	Minutes     int     `json:"window_minutes"`
	UsedPercent float64 `json:"used_percent"`
	ResetsAt    int64   `json:"resets_at"`
}

// StatusOf reads the record at path (incrementally, like Scan).
func StatusOf(path string) (Status, bool) {
	if !IsRollout(path) {
		return Status{}, false
	}
	if _, ok := read(path); !ok {
		return Status{}, false
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	st := cache[path].st
	return st, st.Model != ""
}

// StatusLine is the status in the shape of Claude Code's statusLine JSON
// (code.claude.com/docs/en/statusline), which every client already draws.
// There is no cost in it: a ChatGPT plan has none per session.
func (st Status) StatusLine() map[string]any {
	name := st.Model
	for _, m := range Models() {
		if m.ID == st.Model {
			name = m.Name
		}
	}
	if st.Effort != "" {
		name += " " + st.Effort
	}
	out := map[string]any{"model": map[string]any{"id": st.Model, "display_name": name, "effort": st.Effort}}
	if st.ContextWindow > 0 {
		out["context_window"] = map[string]any{
			"context_window_size": st.ContextWindow, "total_input_tokens": st.ContextUsed,
			"used_percentage": float64(st.ContextUsed) * 100 / float64(st.ContextWindow),
		}
	}
	limits := map[string]any{}
	for _, l := range st.Limits {
		key := map[int]string{300: "five_hour", 10080: "seven_day"}[l.Minutes]
		if key != "" {
			limits[key] = map[string]any{"used_percentage": l.UsedPercent, "resets_at": l.ResetsAt}
		}
	}
	if len(limits) > 0 {
		out["rate_limits"] = limits
	}
	return out
}
