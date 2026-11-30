package mcpserver

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/store"
)

// openFile records an open_file call on the calling session's own row
// (docs/decisions/0012-file-viewer.md): the collector of this machine
// checks the file against the session's cwd; the portal opens it in the
// file pane of this session's chat, or of its parent's (target parent —
// the parent's chat reads its children's rows, on any host, so nothing is
// written to the parent's machine).
func (s *Server) openFile(ctx context.Context, req store.FileViewRequest) (any, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, fmt.Errorf("path is required")
	}
	sid, err := s.caller("open_file")
	if err != nil {
		return nil, err
	}
	x, err := s.findSession(ctx, sid)
	if err != nil {
		return nil, fmt.Errorf("ccdash doesn't know session %s yet: %w", sid, err)
	}
	res, err := s.st.OpenFile(ctx, x.SessionID, req)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"path":   res.View.Path,
		"kind":   res.Kind,
		"size":   res.Size,
		"target": res.View.Target,
		"note":   "shown in the file pane of that chat in the ccdash portal (now if it is open, else the next time it is opened)",
	}
	shownIn := x.SessionID
	if res.View.Target == model.ViewParent {
		shownIn = x.Parent
		if p, err := s.findSession(ctx, x.Parent); err == nil {
			out["shown_in"] = refsOf([]model.Session{p})[0]
		} else {
			out["shown_in"] = x.Parent // the parent lives on another host
		}
	} else {
		out["shown_in"] = refsOf([]model.Session{x})[0]
	}
	if s.hubURL != "" {
		out["url"] = s.hubURL + "/s/" + url.PathEscape(shownIn)
	}
	return out, nil
}
