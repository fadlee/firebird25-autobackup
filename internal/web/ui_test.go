package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

type browser struct {
	*rig
	cookies map[string]string
	csrf    string
}

func (b *browser) request(method, path string, body string, opts ...option) *httptest.ResponseRecorder {
	b.t.Helper()
	all := []option{func(r *http.Request) {
		for k, v := range b.cookies {
			r.AddCookie(&http.Cookie{Name: k, Value: v})
		}
		if method == "POST" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}}
	var payload any
	if body != "" {
		payload = body
	}
	w := b.do(method, path, payload, append(all, opts...)...)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	return w
}

// get expects a complete page and returns it.
func (b *browser) get(path string, contains ...string) string {
	b.t.Helper()
	w := b.request("GET", path, "")
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "</html>") {
		b.t.Fatalf("GET %s: %d %s", path, w.Code, body)
	}
	for _, c := range contains {
		if !strings.Contains(body, c) {
			b.t.Fatalf("GET %s: missing %q in\n%s", path, c, body)
		}
	}
	return body
}

// post sends a form with the CSRF token and follows one redirect.
func (b *browser) post(path string, form url.Values) (int, string) {
	b.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", b.csrf)
	w := b.request("POST", path, form.Encode())
	if w.Code == http.StatusSeeOther {
		return w.Code, b.get(w.Header().Get("Location"))
	}
	return w.Code, w.Body.String()
}

func login(t *testing.T, g *rig) *browser {
	t.Helper()
	b := &browser{rig: g, cookies: map[string]string{}}
	w := b.request("POST", "/login", url.Values{"username": {"admin"}, "password": {"hunter2"}}.Encode())
	if w.Code != http.StatusSeeOther || b.cookies[sessionCookie] == "" {
		t.Fatal(w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure {
		t.Fatalf("cookie flags: %+v", c)
	}
	m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(b.get("/"))
	if m == nil {
		t.Fatal("no csrf token")
	}
	b.csrf = m[1]
	return b
}

func TestLoginRequired(t *testing.T) {
	g := newRig(t, nil)
	for _, path := range []string{"/", "/plans", "/settings", "/jobs/1"} {
		w := g.do("GET", path, nil)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
			t.Error(path, w.Code)
		}
		// Basic auth and tokens do not open pages.
		if w := g.do("GET", path, nil, basic("admin", "hunter2")); w.Code != http.StatusSeeOther {
			t.Error(path, w.Code)
		}
	}
	form := header("Content-Type", "application/x-www-form-urlencoded")
	if w := g.do("POST", "/login", "username=admin&password=wrong", form); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := g.do("POST", "/login", "username=admin&password=hunter2", form, header("Origin", "http://evil.example")); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := g.do("GET", "/static/htmx.min.js", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestEveryPageAndTheMainFlows(t *testing.T) {
	g := newRig(t, map[string]string{"BACKUP_PASSWORD": "firebird-pw"})
	os.WriteFile(g.dir+"/backups/a_20200101_000000.fbk.gz", []byte("old"), 0o644)
	b := login(t, g)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { g.s.App.Engine.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()

	b.get("/", "a.fdb", "Next runs", "legacy backups found", "/plans/1")
	b.get("/databases", "a.fdb", "Back up selected")
	b.get("/plans", "default", "Run now")
	b.get("/plans/new", "New plan", "Every 6 hours")
	b.get("/plans/1", "Plan default", "keep_last_1", "Preview what would be deleted")
	b.get("/jobs")
	b.get("/backups")
	b.get("/destinations", "local")
	b.get("/destinations/new", "Test connection")
	b.get("/destinations/1", "Destination local")
	b.get("/alerts")
	b.get("/alerts/new", "job.failed", "Bot token")
	b.get("/settings", "API tokens", "password from BACKUP_PASSWORD")
	b.get("/audit", "login")
	if body := b.get("/settings"); strings.Contains(body, "firebird-pw") {
		t.Fatal("password on the page")
	}
	if w := b.request("GET", "/ui/queue", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `id="queue"`) || strings.Contains(w.Body.String(), "</html>") {
		t.Fatal(w.Code, w.Body)
	}
	if w := b.request("GET", "/ui/cron?cron=0+2+*+*+*&timezone=Asia/Jakarta", ""); strings.Count(w.Body.String(), "<li>") != 5 || !strings.Contains(w.Body.String(), "02:00 WIB") {
		t.Fatal(w.Body)
	}
	if w := b.request("GET", "/ui/cron?cron=bad", ""); !strings.Contains(w.Body.String(), `class="bad"`) {
		t.Fatal(w.Body)
	}

	// Every POST needs the CSRF token.
	if w := b.request("POST", "/plans/1/run", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}

	// Run now, then download from the catalog.
	if code, body := b.post("/plans/1/run", nil); code != 303 || !strings.Contains(body, "Run queued.") {
		t.Fatal(code, body)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, _ := g.s.App.Store.Job(1)
		if store.Finished(j.Status) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.get("/jobs/1", "succeeded", "gbak backup started", "a.fdb")
	b.get("/backups?database=a.fdb", "Download", "gunzip -c", "Keep forever")

	// Import the legacy file, shown first.
	b.get("/settings/legacy?destination=1", "a_20200101_000000.fbk.gz", "Import these backups")
	if _, body := b.post("/settings/legacy", url.Values{"destination": {"1"}, "plan": {"1"}}); !strings.Contains(body, "1 backups imported") {
		t.Fatal(body)
	}

	// Saving a tighter retention shows the files before saving.
	edit := url.Values{"name": {"default"}, "enabled": {"1"}, "dbmode": {"all"}, "cron": {"0 2 * * *"}, "verify_mode": {"off"},
		"verify_cron": {"0 4 * * 0"}, "catchup_hours": {"24"}, "timeout_minutes": {"360"}, "stale_hours": {"0"},
		"dest": {"1"}, "mode_1": {"gfs"}, "keep_last_1": {"1"}}
	code, body := b.post("/plans/1", edit)
	if code != 200 || !strings.Contains(body, "Save anyway") || !strings.Contains(body, "a_20200101_000000.fbk.gz") || !strings.Contains(body, "2 backup(s) will be deleted") {
		t.Fatal(code, body)
	}
	if p, _ := g.s.App.Store.Plan(1); p.Destinations[0].Retention.KeepLast != 3 {
		t.Fatal("saved without confirmation")
	}
	if w := b.request("POST", "/plans/1/preview", func() string { edit.Set("csrf", b.csrf); return edit.Encode() }()); !strings.Contains(w.Body.String(), "a_20200101_000000.fbk.gz") {
		t.Fatal(w.Body)
	}
	edit.Set("confirmed", "1")
	if _, body := b.post("/plans/1", edit); !strings.Contains(body, "Plan default saved.") {
		t.Fatal(body)
	}
	if _, err := os.Stat(g.dir + "/backups/a_20200101_000000.fbk.gz"); err != nil {
		t.Fatal("saving must not delete")
	}
	edit.Set("name", "")
	if code, body := b.post("/plans/new", edit); code != 422 || !strings.Contains(body, "needs a name") {
		t.Fatal(code, body)
	}

	// Type-to-confirm.
	if _, body := b.post("/backups/1/delete", url.Values{"confirm": {"wrong"}}); !strings.Contains(body, "type the database name") {
		t.Fatal(body)
	}
	if _, body := b.post("/backups/1/delete", url.Values{"confirm": {"a.fdb"}}); !strings.Contains(body, "Backup deleted.") {
		t.Fatal(body)
	}
	if _, body := b.post("/plans/1/delete", url.Values{"confirm": {"nope"}}); !strings.Contains(body, "type the plan name") {
		t.Fatal(body)
	}

	// Destinations, alerts, tokens, settings.
	nas := url.Values{"name": {"nas"}, "kind": {"local"}, "path": {g.dir + "/nas"}}
	if w := b.request("POST", "/destinations/test", func() string { nas.Set("csrf", b.csrf); return nas.Encode() }()); !strings.Contains(w.Body.String(), "Connection works") {
		t.Fatal(w.Body)
	}
	if _, body := b.post("/destinations/new", nas); !strings.Contains(body, "Destination nas saved") {
		t.Fatal(body)
	}
	if _, body := b.post("/destinations/2/delete", url.Values{"confirm": {"nas"}}); !strings.Contains(body, "Destination deleted") {
		t.Fatal(body)
	}
	hook := url.Values{"name": {"tg"}, "kind": {"telegram"}, "url": {"-1"}, "secret": {"BOT-SECRET"}, "events": {"job.failed"}, "enabled": {"1"}}
	if _, body := b.post("/alerts/new", hook); !strings.Contains(body, "Alert tg saved") {
		t.Fatal(body)
	}
	if page := b.get("/alerts/1", "Alert tg", "leave empty to keep"); strings.Contains(page, "BOT-SECRET") {
		t.Fatal("secret on the page")
	}
	hook.Set("name", "")
	hook.Set("secret", "OTHER-SECRET")
	if _, body := b.post("/alerts/new", hook); strings.Contains(body, "OTHER-SECRET") {
		t.Fatal("secret echoed back")
	}
	_, body = b.post("/settings/tokens", url.Values{"name": {"ci"}})
	token := regexp.MustCompile(`fbb_[0-9a-f]{64}`).FindString(body)
	if token == "" {
		t.Fatal(body)
	}
	if w := g.do("GET", "/api/v1/plans", nil, bearer(token)); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if strings.Contains(b.get("/settings"), token) {
		t.Fatal("token shown twice")
	}
	settings := url.Values{"timezone": {"Asia/Jakarta"}, "alert_language": {"id"}, "history_days": {"30"}, "disk_factor": {"1.5"},
		"disk_low_percent": {"5"}, "server_name": {"srv"}, "staging_dir": {g.s.App.Engine.StagingDir()}}
	if _, body := b.post("/settings", settings); !strings.Contains(body, "Settings saved") {
		t.Fatal(body)
	}
	if g.s.App.Store.Setting(engine.SetTimezone, "") != "Asia/Jakarta" {
		t.Fatal("not saved")
	}
	settings.Set("history_days", "x")
	if code, _ := b.post("/settings", settings); code != 422 {
		t.Fatal(code)
	}

	// Export, then import it again.
	export := b.request("GET", "/settings/export", "")
	if export.Code != 200 || strings.Contains(export.Body.String(), "BOT-SECRET") {
		t.Fatal(export.Body)
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	mw.WriteField("csrf", b.csrf)
	mw.WriteField("confirm", "import")
	part, _ := mw.CreateFormFile("file", "c.json")
	part.Write(export.Body.Bytes())
	mw.Close()
	w := b.request("POST", "/settings/import", form.String(), header("Content-Type", mw.FormDataContentType()))
	if w.Code != 303 || !strings.Contains(b.get("/settings"), "Configuration imported.") {
		t.Fatal(w.Code, w.Body)
	}

	b.get("/audit", "plan.update", "backup.delete", "token.create", "config.import", "legacy.import")
	if w := b.request("GET", "/jobs/999", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	b.post("/logout", nil)
	if w := b.request("GET", "/", ""); w.Code != http.StatusSeeOther {
		t.Fatal("still logged in")
	}
}
