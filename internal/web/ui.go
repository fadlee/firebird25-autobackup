package web

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

//go:embed static templates
var assets embed.FS

const flashCookie = "fbbackup_flash"

var funcs = template.FuncMap{
	"navItems": func() [][3]string {
		return [][3]string{{"dashboard", "/", "Dashboard"}, {"databases", "/databases", "Databases"}, {"plans", "/plans", "Plans"},
			{"jobs", "/jobs", "Jobs"}, {"backups", "/backups", "Backups"}, {"destinations", "/destinations", "Destinations"},
			{"alerts", "/alerts", "Alerts"}, {"settings", "/settings", "Settings"}, {"audit", "/audit", "Audit log"}}
	},
	"bytes": engine.Bytes,
	"join":  strings.Join,
	"time": func(loc *time.Location, t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.In(loc).Format("2006-01-02 15:04")
	},
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return fmt.Sprintf("%d min ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%d h ago", int(d.Hours()))
		}
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	},
	"has":   func(list []string, v string) bool { return slices.Contains(list, v) },
	"hasID": func(list []int64, v int64) bool { return slices.Contains(list, v) },
	"base":  func(key string) string { return key[strings.LastIndexByte(key, '/')+1:] },
	"duration": func(a, b time.Time) string {
		if a.IsZero() || b.IsZero() {
			return "—"
		}
		return b.Sub(a).Round(time.Second).String()
	},
}

var templates = func() map[string]*template.Template {
	layout := template.Must(template.New("layout").Funcs(funcs).ParseFS(assets, "templates/layout.html"))
	pages, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		panic(err)
	}
	out := map[string]*template.Template{}
	for _, p := range pages {
		name := strings.TrimSuffix(strings.TrimPrefix(p, "templates/"), ".html")
		if name != "layout" {
			out[name] = template.Must(template.Must(layout.Clone()).ParseFS(assets, p))
		}
	}
	return out
}()

// Flash is a one-time message after a redirect.
type Flash struct {
	Error bool   `json:"e,omitempty"`
	Text  string `json:"t"`
}

// page is what every template receives.
type page struct {
	Title string
	Nav   string
	User  string
	CSRF  string
	Loc   *time.Location
	Flash *Flash
	Error string
	Data  any
}

func (s *Server) newPage(r *http.Request, nav, title string, data any) page {
	p := page{Title: title, Nav: nav, Loc: s.App.Engine.Location(nil), Data: data}
	if v := who(r).session; v != nil {
		p.User, p.CSRF = v.Username, v.CSRF
	}
	return p
}

// render executes a whole page, or one named block of it.
func (s *Server) render(w http.ResponseWriter, code int, name, block string, p page) {
	if p.Loc == nil {
		p.Loc = time.UTC
	}
	var buf bytes.Buffer
	if err := templates[name].ExecuteTemplate(&buf, block, p); err != nil {
		s.App.Engine.Log.Printf("ui: %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) show(w http.ResponseWriter, r *http.Request, name string, p page) {
	if c, err := r.Cookie(flashCookie); err == nil {
		if raw, err := base64.RawURLEncoding.DecodeString(c.Value); err == nil {
			var f Flash
			if json.Unmarshal(raw, &f) == nil {
				p.Flash = &f
			}
		}
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1})
	}
	code := http.StatusOK
	if p.Error != "" {
		code = http.StatusUnprocessableEntity
	}
	s.render(w, code, name, "layout", p)
}

// done redirects with a message: success, or err when it is not nil.
func (s *Server) done(w http.ResponseWriter, r *http.Request, to string, err error, success string) {
	f := Flash{Text: success}
	if err != nil {
		f = Flash{Error: true, Text: s.message(err)}
	}
	if len(f.Text) > 1500 {
		f.Text = strings.ToValidUTF8(f.Text[:1500], "") + "…"
	}
	if f.Text != "" {
		raw, _ := json.Marshal(f)
		http.SetCookie(w, &http.Cookie{Name: flashCookie, Value: base64.RawURLEncoding.EncodeToString(raw), Path: "/",
			MaxAge: 60, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.isHTTPS(r)})
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// message logs unexpected errors and returns what to show.
func (s *Server) message(err error) string {
	switch statusOf(err) {
	case http.StatusNotFound:
		return "not found"
	case http.StatusInternalServerError:
		s.App.Engine.Log.Printf("ui: %v", err)
	}
	return err.Error()
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	code := statusOf(err)
	p := s.newPage(r, "", "Error", nil)
	p.Error = s.message(err)
	s.render(w, code, "error", "layout", p)
}

// ui registers the pages on the public mux.
func (s *Server) ui(mux *http.ServeMux) {
	static, err := fs.Sub(assets, "static")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/static/", http.FileServerFS(static))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		files.ServeHTTP(w, r)
	})

	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, 200, "login", "login", page{})
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, errCSRF.Error(), http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		if err := s.login(w, r, r.PostFormValue("username"), r.PostFormValue("password")); err != nil {
			code := http.StatusUnauthorized
			if errors.Is(err, errLocked) {
				code = http.StatusTooManyRequests
			}
			s.render(w, code, "login", "login", page{Error: err.Error()})
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})

	// Pages need a browser session; every POST is checked for CSRF.
	handle := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
			if _, ok := s.session(r); !ok {
				if r.Header.Get("HX-Request") != "" {
					w.Header().Set("HX-Redirect", "/login")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			r.Header.Del("Authorization")
			id, err := s.authenticate(r)
			if err != nil {
				http.Error(w, err.Error(), authStatus(err))
				return
			}
			h(w, withIdentity(r, id))
		})
	}
	withID := func(pattern string, h func(http.ResponseWriter, *http.Request, int64)) {
		handle(pattern, func(w http.ResponseWriter, r *http.Request) {
			id, err := pathID(r)
			if err != nil {
				s.fail(w, r, store.ErrNotFound)
				return
			}
			h(w, r, id)
		})
	}

	handle("POST /logout", func(w http.ResponseWriter, r *http.Request) {
		s.audit(r, "logout", "", "")
		s.logout(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
	handle("GET /{$}", s.dashboard)
	handle("GET /ui/queue", s.queueFragment)
	s.uiDatabases(handle)
	s.uiPlans(handle, withID)
	s.uiJobs(handle, withID)
	s.uiBackups(handle, withID)
	s.uiDestinations(handle, withID)
	s.uiAlerts(handle, withID)
	s.uiSettings(handle, withID)
	handle("GET /audit", s.auditPage)
}

type handleFunc = func(string, http.HandlerFunc)
type handleIDFunc = func(string, func(http.ResponseWriter, *http.Request, int64))

func formInt(r *http.Request, name string) (int, error) {
	v := strings.TrimSpace(r.PostFormValue(name))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", name, v)
	}
	return n, nil
}

func formIDs(r *http.Request, name string) []int64 {
	_ = r.ParseForm()
	out := []int64{}
	for _, v := range r.PostForm[name] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func formList(r *http.Request, name string) []string {
	_ = r.ParseForm()
	return append([]string{}, r.PostForm[name]...)
}
