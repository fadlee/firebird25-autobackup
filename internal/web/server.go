// Package web serves the JSON API and the web UI.
package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Server holds the HTTP handlers.
type Server struct {
	App   *app.App
	limit limiter
}

// New returns a Server.
func New(a *app.App) *Server { return &Server{App: a} }

// Local is the handler of the Unix socket. Only root can open the socket, so
// its requests are trusted.
func (s *Server) Local() http.Handler {
	api := s.api()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, withIdentity(r, identity{name: actorCLI}))
	})
}

// Public is the handler of the TCP port.
func (s *Server) Public() http.Handler {
	api := s.api()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		id, err := s.authenticate(r)
		if err != nil {
			writeJSON(w, authStatus(err), map[string]string{"error": err.Error()})
			return
		}
		api.ServeHTTP(w, withIdentity(r, id))
	})
	s.ui(mux)
	return secure(mux)
}

func authStatus(err error) int {
	switch {
	case errors.Is(err, errCSRF):
		return http.StatusForbidden
	case errors.Is(err, errLocked):
		return http.StatusTooManyRequests
	case errors.Is(err, errNoAuth):
		return http.StatusUnauthorized
	}
	return http.StatusInternalServerError
}

func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

const actorCLI = "cli"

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

func queryInt(r *http.Request, name string) int64 {
	v, _ := strconv.ParseInt(r.URL.Query().Get(name), 10, 64)
	return v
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
