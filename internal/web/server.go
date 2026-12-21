// Package web serves the JSON API and the web UI.
package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Server holds the HTTP handlers.
type Server struct {
	App *app.App
}

// New returns a Server.
func New(a *app.App) *Server { return &Server{App: a} }

// Local is the handler of the Unix socket. Only root can open the socket, so
// its requests are trusted.
func (s *Server) Local() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/plans/{id}/run", s.runPlan)
	mux.HandleFunc("POST /api/v1/backups/run", s.runAdHoc)
	mux.HandleFunc("POST /api/v1/backups/{id}/verify", s.verifyBackup)
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func statusOf(err error) int {
	var invalid app.ValidationError
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.As(err, &invalid):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (s *Server) apiError(w http.ResponseWriter, err error) {
	code := statusOf(err)
	if code == http.StatusInternalServerError {
		s.App.Engine.Log.Printf("api: %v", err)
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, store.ErrNotFound
	}
	return id, nil
}

// decode reads a JSON body of at most 1 MiB.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return app.ValidationError{Msg: "invalid JSON body: " + err.Error()}
	}
	return nil
}

func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, req engine.Request) {
	req.Trigger = triggerOf(r)
	j, err := s.App.Engine.Enqueue(req)
	if err != nil {
		if statusOf(err) == http.StatusInternalServerError {
			err = app.ValidationError{Msg: err.Error()}
		}
		s.apiError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": j.ID, "status": j.Status})
}

// triggerOf tells the CLI apart from API clients.
func triggerOf(r *http.Request) string {
	if actor(r) == actorCLI {
		return "cli"
	}
	return "api"
}

const actorCLI = "cli"

// actor is who sent the request; the socket has no authentication.
func actor(r *http.Request) string {
	if a, ok := r.Context().Value(actorKey{}).(string); ok {
		return a
	}
	return actorCLI
}

type actorKey struct{}

func (s *Server) runPlan(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err == nil {
		_, err = s.App.Store.Plan(id)
	}
	if err != nil {
		s.apiError(w, err)
		return
	}
	s.enqueue(w, r, engine.Request{PlanID: id})
}

func (s *Server) runAdHoc(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Databases    []string `json:"databases"`
		Destinations []int64  `json:"destinations"`
	}
	if err := decode(w, r, &in); err != nil {
		s.apiError(w, err)
		return
	}
	if err := s.App.CheckAdHoc(in.Databases, in.Destinations); err != nil {
		s.apiError(w, err)
		return
	}
	s.enqueue(w, r, engine.Request{Databases: in.Databases, Destinations: in.Destinations})
}

func (s *Server) verifyBackup(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.apiError(w, err)
		return
	}
	req, err := s.App.VerifyRequest(id)
	if err != nil {
		s.apiError(w, err)
		return
	}
	s.enqueue(w, r, req)
}

// Public is the handler of the TCP port.
func (s *Server) Public() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}
