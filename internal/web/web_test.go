package web

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/config"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

type rig struct {
	t   *testing.T
	s   *Server
	h   http.Handler
	dir string
}

func newRig(t *testing.T, extra map[string]string) *rig {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(dir+"/data", 0o755)
	os.MkdirAll(dir+"/prefix/bin", 0o755)
	os.WriteFile(dir+"/prefix/bin/gbak", []byte("#!/bin/sh\nfor a; do in=$out; out=$a; done\ncat \"$in\" > \"$out\"\n"), 0o755)
	os.WriteFile(dir+"/data/a.fdb", []byte("data"), 0o600)
	env := map[string]string{
		"FB_PREFIX": dir + "/prefix", "FB_DATA_DIR": dir + "/data", "FB_BACKUP_DIR": dir + "/backups",
		"BACKUP_STATE_DIR": dir + "/state", "BACKUP_PASSWORD": "pw", "BACKUP_UI_PASSWORD": "hunter2",
		"BACKUP_API_TOKEN": "legacy-token", "BACKUP_SECRET_KEY": strings.Repeat("ab", 32),
	}
	for k, v := range extra {
		env[k] = v
	}
	cfg := config.Load(func(k string) string { return env[k] })
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	box, err := secret.New(cfg.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(cfg, st, box)
	e.Log = log.New(io.Discard, "", 0)
	a := app.New(e)
	a.Notifier.Log = e.Log
	t.Cleanup(func() { a.Notifier.Close(time.Second); st.Close() })
	if _, err := a.Seed(); err != nil {
		t.Fatal(err)
	}
	s := New(a)
	return &rig{t: t, s: s, h: s.Public(), dir: dir}
}

type option func(*http.Request)

func bearer(token string) option {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}
func basic(u, p string) option { return func(r *http.Request) { r.SetBasicAuth(u, p) } }
func header(k, v string) option {
	return func(r *http.Request) { r.Header.Set(k, v) }
}
func from(addr string) option { return func(r *http.Request) { r.RemoteAddr = addr } }

func (g *rig) do(method, path string, body any, opts ...option) *httptest.ResponseRecorder {
	g.t.Helper()
	var payload io.Reader
	switch v := body.(type) {
	case nil:
	case string:
		payload = strings.NewReader(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			g.t.Fatal(err)
		}
		payload = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, payload)
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, r)
	return w
}

// api calls with the legacy token and expects a status.
func (g *rig) api(method, path string, body any, want int) []byte {
	g.t.Helper()
	w := g.do(method, path, body, bearer("legacy-token"))
	if w.Code != want {
		g.t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.Bytes()
}

func TestAuthentication(t *testing.T) {
	g := newRig(t, nil)
	if w := g.do("GET", "/api/v1/health", nil); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"ok"}` {
		t.Fatal(w.Code, w.Body)
	}
	cases := []struct {
		name string
		opts []option
		want int
	}{
		{"nothing", nil, 401},
		{"legacy token", []option{bearer("legacy-token")}, 200},
		{"wrong token", []option{bearer("nope")}, 401},
		{"empty token", []option{bearer("")}, 401},
		{"basic", []option{basic("admin", "hunter2")}, 200},
		{"basic wrong", []option{basic("admin", "x")}, 401},
		{"basic empty", []option{basic("admin", "")}, 401},
	}
	for _, c := range cases {
		if w := g.do("GET", "/api/v1/plans", nil, c.opts...); w.Code != c.want {
			t.Error(c.name, w.Code, w.Body)
		}
	}
	// A token created in the UI works until it is revoked.
	id, _ := g.s.App.Store.AddToken("ci", HashToken("mytoken"))
	if w := g.do("GET", "/api/v1/plans", nil, bearer("mytoken")); w.Code != 200 {
		t.Fatal(w.Code)
	}
	g.s.App.Store.RevokeToken(id)
	if w := g.do("GET", "/api/v1/plans", nil, bearer("mytoken")); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

// With a token-only setup an empty password must not log anyone in.
func TestEmptyPasswordNeverAuthenticates(t *testing.T) {
	g := newRig(t, map[string]string{"BACKUP_UI_PASSWORD": ""})
	if w := g.do("GET", "/api/v1/plans", nil, basic("admin", "")); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestSessionCSRF(t *testing.T) {
	g := newRig(t, nil)
	g.s.App.Store.AddSession(HashToken("sess"), store.Session{Username: "admin", CSRF: "tok", ExpiresAt: time.Now().Add(time.Hour)})
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "sess"}) }
	run := "/api/v1/plans/1/run"
	if w := g.do("GET", "/api/v1/plans", nil, cookie); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := g.do("POST", run, nil, cookie); w.Code != 403 {
		t.Fatal("no csrf token", w.Code)
	}
	if w := g.do("POST", run, nil, cookie, header(csrfHeader, "tok"), header("Origin", "http://evil.example:8080")); w.Code != 403 {
		t.Fatal("cross origin", w.Code)
	}
	if w := g.do("POST", run, nil, cookie, header(csrfHeader, "tok"), header("Origin", "http://example.com")); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	g.s.App.Store.AddSession(HashToken("old"), store.Session{Username: "admin", ExpiresAt: time.Now().Add(-time.Hour)})
	if w := g.do("GET", "/api/v1/plans", nil, func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "old"}) }); w.Code != 401 {
		t.Fatal("expired session", w.Code)
	}
}

func TestRateLimitAndTrustedProxy(t *testing.T) {
	g := newRig(t, map[string]string{"BACKUP_TRUSTED_PROXY": "10.0.0.0/8"})
	forwarded := func(ip string) []option {
		return []option{from("10.0.0.1:1"), header("X-Forwarded-For", "6.6.6.6, "+ip)}
	}
	try := func(pass string, opts ...option) int {
		return g.do("GET", "/api/v1/plans", nil, append(opts, basic("admin", pass))...).Code
	}
	for range 5 {
		if c := try("x", forwarded("1.1.1.1")...); c != 401 {
			t.Fatal(c)
		}
	}
	if c := try("hunter2", forwarded("1.1.1.1")...); c != 429 {
		t.Fatal("locked address", c)
	}
	if c := try("hunter2", forwarded("2.2.2.2")...); c != 200 {
		t.Fatal("other client", c)
	}
	// An untrusted peer cannot choose its address.
	for i := range 5 {
		try("x", from("9.9.9.9:1"), header("X-Forwarded-For", "3.3.3."+string(rune('0'+i))))
	}
	if c := try("hunter2", from("9.9.9.9:2")); c != 429 {
		t.Fatal("spoofed header", c)
	}
	now := time.Now().Add(16 * time.Minute)
	g.s.App.Engine.Now = func() time.Time { return now }
	if c := try("hunter2", from("9.9.9.9:2")); c != 200 {
		t.Fatal("lock expires", c)
	}

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	if g.s.isHTTPS(r) {
		t.Fatal("untrusted proto")
	}
	r.RemoteAddr = "10.1.2.3:5"
	if !g.s.isHTTPS(r) || g.s.clientIP(r) != "10.1.2.3" {
		t.Fatal("trusted proxy")
	}
	if ip := net.ParseIP("10.1.2.3"); !g.s.trusted(ip) {
		t.Fatal("cidr")
	}
}

func TestAPIFlow(t *testing.T) {
	g := newRig(t, nil)
	ctx := t.Context()
	done := make(chan struct{})
	go func() { g.s.App.Engine.Run(ctx); close(done) }()
	t.Cleanup(func() { <-done })

	var plan store.Plan
	json.Unmarshal(g.api("POST", "/api/v1/plans", map[string]any{"name": "api", "destinations": []any{
		map[string]any{"destination_id": 1, "retention": map[string]any{"mode": "gfs", "keep_last": 2}}}}, 201), &plan)
	if plan.Cron != "0 2 * * *" || !plan.All() || plan.ID == 0 {
		t.Fatalf("defaults: %+v", plan)
	}
	g.api("POST", "/api/v1/plans", map[string]any{"name": "api"}, 400)
	g.api("POST", "/api/v1/plans", `{"nope":1}`, 400)
	var updated store.Plan
	json.Unmarshal(g.api("PUT", "/api/v1/plans/2", map[string]any{"cron": "0 5 * * *", "enabled": false}, 200), &updated)
	if updated.Cron != "0 5 * * *" || updated.Enabled || updated.Name != "api" || len(updated.Destinations) != 1 {
		t.Fatalf("partial update: %+v", updated)
	}

	var ref jobRef
	json.Unmarshal(g.api("POST", "/api/v1/plans/2/run", nil, 202), &ref)
	// SSE follows the job until it is done.
	sse := g.do("GET", "/api/v1/jobs/"+itoa(ref.JobID)+"/log", nil, bearer("legacy-token"), header("Accept", "text/event-stream"))
	if !strings.Contains(sse.Body.String(), "data: ") || !strings.Contains(sse.Body.String(), "event: done\ndata: succeeded") {
		t.Fatal(sse.Body)
	}
	job := g.api("GET", "/api/v1/jobs/"+itoa(ref.JobID), nil, 200)
	if !strings.Contains(string(job), `"items":[{`) || !strings.Contains(string(job), `"status":"succeeded"`) || strings.Contains(string(job), "log_path") {
		t.Fatal(string(job))
	}
	if log := g.api("GET", "/api/v1/jobs/"+itoa(ref.JobID)+"/log", nil, 200); !strings.Contains(string(log), "gbak backup started") {
		t.Fatal(string(log))
	}
	g.api("POST", "/api/v1/jobs/"+itoa(ref.JobID)+"/cancel", nil, 400)

	var backups []store.Backup
	json.Unmarshal(g.api("GET", "/api/v1/backups?database=a.fdb", nil, 200), &backups)
	if len(backups) != 1 {
		t.Fatal(backups)
	}
	id := itoa(backups[0].ID)
	dl := g.do("GET", "/api/v1/backups/"+id+"/download", nil, bearer("legacy-token"))
	if dl.Code != 200 || dl.Header().Get("Content-Disposition") != "attachment; filename="+backups[0].Key || int64(dl.Body.Len()) != backups[0].Size {
		t.Fatal(dl.Code, dl.Header(), dl.Body.Len())
	}
	if !strings.Contains(string(g.api("PATCH", "/api/v1/backups/"+id, map[string]any{"keep_forever": true}, 200)), `"keep_forever":true`) {
		t.Fatal("keep forever")
	}
	g.api("DELETE", "/api/v1/backups/"+id, nil, 204)
	g.api("GET", "/api/v1/backups/"+id+"/download", nil, 404)
	g.api("GET", "/api/v1/backups/999/download", nil, 404)

	g.api("DELETE", "/api/v1/destinations/1", nil, 400) // in use
	g.api("POST", "/api/v1/destinations", map[string]any{"name": "nas", "kind": "local", "config": map[string]any{"path": g.dir + "/nas"}}, 201)
	g.api("POST", "/api/v1/destinations/2/test", nil, 200)
	out := g.api("POST", "/api/v1/destinations", map[string]any{"name": "s3", "kind": "s3", "access_key": "AKIA-VALUE", "secret_key": "SECRET-VALUE",
		"config": map[string]any{"endpoint": "http://127.0.0.1:1", "bucket": "b", "region": "us-east-1", "path_style": true}}, 400)
	if !strings.Contains(string(out), "connection test failed") {
		t.Fatal(string(out))
	}
	g.api("POST", "/api/v1/webhooks", map[string]any{"name": "w", "kind": "generic", "url": "http://127.0.0.1:1/h", "secret": "HMAC-VALUE", "events": []string{"job.failed"}}, 201)
	g.api("POST", "/api/v1/webhooks/1/test", nil, 400)
	var everything string
	for _, path := range []string{"/api/v1/destinations", "/api/v1/webhooks", "/api/v1/config/export", "/api/v1/webhooks/1/deliveries", "/api/v1/audit", "/api/v1/settings", "/api/v1/databases"} {
		everything += string(g.api("GET", path, nil, 200))
	}
	for _, s := range []string{"HMAC-VALUE", "SECRET-VALUE", "AKIA-VALUE", "hunter2", "legacy-token\""} {
		if strings.Contains(everything, s) {
			t.Error("leaked:", s)
		}
	}
	for _, action := range []string{"plan.create", "plan.update", "job.run", "backup.download", "backup.delete", "destination.create", "webhook.create", "config.export"} {
		if !strings.Contains(everything, `"`+action+`"`) {
			t.Error("not audited:", action)
		}
	}
	g.api("PUT", "/api/v1/settings", map[string]any{"history_days": 30}, 200)
	g.api("PUT", "/api/v1/settings", map[string]any{"timezone": "Nope/Where"}, 400)
	g.api("POST", "/api/v1/import-legacy?dry_run=true", map[string]any{"destination_id": 1, "plan_id": 1}, 200)
	g.api("DELETE", "/api/v1/plans/2", nil, 204)
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
