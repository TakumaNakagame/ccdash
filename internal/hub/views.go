package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/TakumaNakagame/ccdash/internal/model"
	"github.com/TakumaNakagame/ccdash/internal/views"
)

// The Views (internal/views, docs/decisions/0017-views.md) on the hub: one
// list for the whole hub, like the projects they name, in the kv row
// "views". syncViews keeps every device's copy in step with it.

const viewsKey = "views"

type viewsBody struct {
	Views []views.View `json:"views"`
}

func decodeViews(s string) []views.View {
	var vs []views.View
	_ = json.Unmarshal([]byte(s), &vs)
	return vs
}

func (h *Hub) views(ctx context.Context) []views.View {
	s, err := h.st.secret(ctx, viewsKey, func() string { return "[]" })
	if err != nil {
		log.Printf("hub: views: %v", err)
	}
	return decodeViews(s)
}

func (h *Hub) handleViewsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, viewsBody{views.Live(h.views(r.Context()))})
}

// handleViewPut is one edit: no id = a new View, deleted = take it away.
func (h *Hub) handleViewPut(w http.ResponseWriter, r *http.Request) {
	var v views.View
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&v); err != nil {
		http.Error(w, "want {id, name, color, projects, rest, ord, deleted}", http.StatusBadRequest)
		return
	}
	var editErr error
	var saved views.View
	err := h.st.updateKV(r.Context(), viewsKey, func(old string) (string, bool) {
		var next []views.View
		next, saved, editErr = views.Put(decodeViews(old), v, time.Now())
		if editErr != nil {
			return "", false
		}
		b, _ := json.Marshal(next)
		return string(b), true
	})
	switch {
	case errors.Is(editErr, views.ErrNoView):
		http.Error(w, editErr.Error(), http.StatusNotFound)
	case editErr != nil:
		http.Error(w, editErr.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, saved)
	}
}

// syncViews brings a device's copy and the hub's together: what is newer on
// the device comes in, then the device gets what it lacks. A collector from
// before Views has no such route and is left alone.
func (h *Hub) syncViews(ctx context.Context, c *http.Client) error {
	var theirs viewsBody
	if getJSON(ctx, c, "/api/views", &theirs) != nil {
		return nil
	}
	ours := h.views(ctx)
	if _, changed := views.Merge(ours, theirs.Views); changed {
		err := h.st.updateKV(ctx, viewsKey, func(old string) (string, bool) {
			next, changed := views.Merge(decodeViews(old), theirs.Views)
			ours = next
			b, _ := json.Marshal(next)
			return string(b), changed
		})
		if err != nil {
			return err
		}
	}
	if _, behind := views.Merge(theirs.Views, ours); !behind {
		return nil
	}
	b, _ := json.Marshal(viewsBody{ours})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://device/api/views", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return errors.New("sending the views: " + resp.Status)
	}
	return nil
}

// allSessions is every session the hub knows, from the watchers.
func (h *Hub) allSessions() []model.Session {
	var out []model.Session
	for _, snap := range h.allSnapshots() {
		out = append(out, snap.Sessions...)
	}
	return out
}

// pushScope is what a push needs to fit each subscription's View.
type pushScope struct {
	ix   *views.Index
	rows []model.Session
}

func (h *Hub) pushScope(ctx context.Context) pushScope {
	rows := h.allSessions()
	return pushScope{views.NewIndex(h.views(ctx), rows), rows}
}

// wants reports whether subscription s is to ring for n: always for what is
// about a machine (n.session nil), for "everything", or with notify_all.
func (p pushScope) wants(s pushSub, n notification) bool {
	return n.session == nil || s.All || p.ix.Has(s.View, *n.session)
}

// badge is the app-icon count for a View: its sessions that need the
// operator or finished unread, plus the hidden ones that need the operator
// — so the number never hides a wait. The portal's updateBadge adds up the
// same.
func (p pushScope) badge(view string) int {
	n := 0
	for _, s := range p.rows {
		if k := boardColumn(s); k == "needs_you" || k == "done" && p.ix.Has(view, s) {
			n++
		}
	}
	return n
}
