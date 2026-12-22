package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

// A project is made by naming it, and models named them freely: one
// project per topic, and the same thing again under another spelling
// ("ka-nabell" / "カーナベル"). So a tool call that names a project no host
// has is sent back with the existing ones; the caller picks one, or says
// new_project: true when none covers the work. Only the MCP tools ask:
// people naming a project on a screen see the list anyway.

// newProjectArg is the argument of every tool that can make a project.
var newProjectArg = map[string]any{"type": "boolean", "description": "make project when it doesn't exist yet. Only when no existing project (list_projects) covers this, under any spelling or language"}

// pickProject resolves a project name a tool was given: an existing name as
// it is, one that differs only in case, width, spaces or punctuation as the
// existing name, and an unknown one only with allowNew.
func (s *Server) pickProject(ctx context.Context, name string, allowNew bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	hs, _, err := s.hostsFor(ctx, "")
	if err != nil {
		return "", err
	}
	// A host that can't be read is left out, but with this machine's own
	// list missing there is nothing to judge by: the call itself then says
	// what is wrong.
	lists := make([][]model.Project, len(hs))
	errs := make([]error, len(hs))
	var wg sync.WaitGroup
	for i, h := range hs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lists[i], errs[i] = h.st.ListProjects(ctx)
		}()
	}
	wg.Wait()
	if errs[0] != nil {
		return name, nil
	}
	var names []string
	seen := map[string]bool{}
	for _, ps := range lists {
		for _, p := range ps {
			if p.Name == name {
				return name, nil
			}
			if !seen[p.Name] {
				seen[p.Name] = true
				names = append(names, p.Name)
			}
		}
	}
	if key := projectKey(name); key != "" {
		for _, n := range names {
			if projectKey(n) == key {
				return n, nil
			}
		}
	}
	if allowNew || len(names) == 0 {
		return name, nil
	}
	return "", fmt.Errorf("no project %q yet, so nothing was done. Existing projects: %s. "+
		"Use the one that covers this work, also when it is the same thing under another spelling or language, or a broader topic; "+
		"only when none fits, call again with new_project: true", name, strings.Join(names, ", "))
}

// projectKey is a project name without what people spell differently: case,
// full / half width, spaces and punctuation. The long-vowel mark is a
// letter, so it stays.
func projectKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || unicode.IsSymbol(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, norm.NFKC.String(name))
}
