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
	E2E       []string          `json:"e2e"`
}

// All reads the registry.
func All() ([]Feature, error) {
	var f struct {
		Features []Feature `json:"features"`
	}
	err := json.Unmarshal(raw, &f)
	return f.Features, err
}
