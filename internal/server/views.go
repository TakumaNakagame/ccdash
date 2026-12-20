package server

import (
	"errors"
	"net/http"

	"github.com/TakumaNakagame/ccdash/internal/views"
)

// The Views (docs/decisions/0017-views.md): which projects the operator
// looks at together. GET lists this machine's copy, deleted ones included;
// POST is one edit (the TUI, ccdash mcp); PUT brings in another copy — the
// hub's, which keeps every machine in step. They only change what a screen
// shows.

type viewsBody struct {
	Views []views.View `json:"views"`
}

func (s *Server) handleAPIViews(w http.ResponseWriter, r *http.Request) {
	vs, err := s.db.Views(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, viewsBody{vs})
}

func (s *Server) handleAPIViewPut(w http.ResponseWriter, r *http.Request) {
	var v views.View
	if err := decodeJSONBody(r, &v); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	v, err := s.db.PutView(r.Context(), v)
	if errors.Is(err, views.ErrNoView) {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeOK(w, v)
}

func (s *Server) handleAPIViewsMerge(w http.ResponseWriter, r *http.Request) {
	var body viewsBody
	if err := decodeJSONBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	vs, err := s.db.MergeViews(r.Context(), body.Views)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeOK(w, viewsBody{vs})
}
