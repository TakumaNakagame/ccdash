// Package features is the registry of what an operator can do with ccdash
// and where each client offers it (features.json). Its test keeps the
// registry honest: every collector / hub route belongs to a feature, every
// e2e flow it names exists, and every client claimed to have a feature
// carries the mark that says so. docs/e2e.md shows the same table.
package features

import (
	_ "embed"
	"encoding/json"
)

//go:embed features.json
var raw []byte

// Platforms are the clients a feature is checked on.
var Platforms = []string{"web", "android", "tui", "mcp"}

// States a platform can be in.
const (
	Yes     = "yes"
	Partial = "partial"
	No      = "no"
	NA      = "n/a"
)

// Feature is one entry of features.json.
type Feature struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Routes    []string          `json:"routes"`
	Platforms map[string]string `json:"platforms"`
	Marks     map[string]string `json:"marks"`
	Notes     map[string]string `json:"notes"`
	// E2E: the flows that check it, per driver (Drivers).
	E2E map[string][]string `json:"e2e"`
	// E2ETodo: drivers that should check it and don't yet — the debt.
	E2ETodo []string `json:"e2e_todo"`
	// ClientOnly: the feature lives in the clients alone (no route, no
	// collector behavior), so it needs no core flow.
	ClientOnly bool `json:"client_only"`
}

// Drivers run e2e flows: core = Go flows in internal/e2e (collector, hub,
// MCP plumbing), web = Playwright titles in e2e/web/tests, android = test
// methods in ccdash-android, tui = Go tests driving the TUI, mcp = Go flows
// that call the tool through ccdash mcp.
var Drivers = []string{"core", "web", "android", "tui", "mcp"}

// Infra reports whether no client is meant to offer f (n/a everywhere).
func (f Feature) Infra() bool {
	for _, p := range Platforms {
		if f.Platforms[p] != NA {
			return false
		}
	}
	return true
}

// Needs lists the drivers f must have an e2e flow on: core unless it is
// infrastructure, plus every platform at yes or partial.
func (f Feature) Needs() []string {
	var out []string
	if (!f.Infra() || f.ID == "hooks") && !f.ClientOnly {
		out = append(out, "core")
	}
	for _, p := range Platforms {
		if f.Platforms[p] == Yes || f.Platforms[p] == Partial {
			out = append(out, p)
		}
	}
	return out
}

// All reads the registry.
func All() ([]Feature, error) {
	var f struct {
		Features []Feature `json:"features"`
	}
	err := json.Unmarshal(raw, &f)
	return f.Features, err
}
