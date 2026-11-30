package fileview

import (
	"errors"
	"strings"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/redact"
)

var (
	ErrOff      = errors.New("the file viewer is OFF on this machine (setting file_view)")
	ErrTarget   = errors.New(`target must be "self" or "parent"`)
	ErrNoParent = errors.New(`this session has no parent (no session started or adopted it through ccdash): use target "self"`)
)

// CheckView validates one open_file call: the session's cwd and parent,
// this machine's file_view setting, and what the agent asked for. It
// returns the record to keep (At left zero) and the file's metadata. The
// one rule shared by the collector's POST /api/sessions/{id}/view and
// store.Local.
func CheckView(cwd, parent, mode, p string, line int, heading, target string) (model.FileView, File, error) {
	if mode == "off" {
		return model.FileView{}, File{}, ErrOff
	}
	if target == "" {
		target = model.ViewSelf
	}
	if target != model.ViewSelf && target != model.ViewParent {
		return model.FileView{}, File{}, ErrTarget
	}
	if target == model.ViewParent && parent == "" {
		return model.FileView{}, File{}, ErrNoParent
	}
	if line < 0 {
		line = 0
	}
	root, err := Open(cwd)
	if err != nil {
		return model.FileView{}, File{}, err
	}
	rel, err := root.Rel(p)
	if err != nil {
		return model.FileView{}, File{}, err
	}
	// A home-directory cwd still lets the agent show one file: the pane
	// reads it because it is the session's View.
	f, err := root.Stat(rel, true)
	if err != nil {
		return model.FileView{}, f, err
	}
	heading = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(heading), "#"))
	if r := []rune(heading); len(r) > 200 {
		heading = string(r[:200])
	}
	return model.FileView{Path: rel, Line: line, Heading: redact.String(heading), Target: target}, f, nil
}
