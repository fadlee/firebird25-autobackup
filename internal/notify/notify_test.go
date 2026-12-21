package notify

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

type received struct {
	path, event, signature, body string
}

type receiver struct {
	mu   sync.Mutex
	got  []received
	fail int
	*httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, received{req.URL.Path, req.Header.Get("X-Fbbackup-Event"), req.Header.Get("X-Fbbackup-Signature"), string(body)})
		if r.fail > 0 {
			r.fail--
			http.Error(w, "nope", http.StatusBadGateway)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) take() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.got
	r.got = nil
	return out
}

func setup(t *testing.T) (*Notifier, *store.Store, *secret.Box) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	box, _ := secret.New(strings.Repeat("ab", 32))
	n := New(st, box)
	n.Log = log.New(io.Discard, "", 0)
	n.Delays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { n.Close(time.Second); st.Close() })
	return n, st, box
}

func hook(t *testing.T, st *store.Store, box *secret.Box, w store.Webhook, key string) store.Webhook {
	sealed, _ := box.Seal([]byte(key))
	w.Secret, w.Enabled = sealed, true
	if w.Events == nil {
		for _, e := range EventTypes {
			w.Events = append(w.Events, e.Name)
		}
	}
	if err := st.SaveWebhook(&w); err != nil {
		t.Fatal(err)
	}
	return w
}

func (n *Notifier) flush() { n.wg.Wait() }

func TestSignedGenericPayloadAndRetry(t *testing.T) {
	n, st, box := setup(t)
	r := newReceiver(t)
	r.fail = 2
	w := hook(t, st, box, store.Webhook{Name: "g", Kind: "generic", URL: r.URL + "/hook"}, "k3y")
	st.SetSetting("server_name", "srv")
	st.SetSetting("base_url", "https://backup.example/")
	n.Notify(Event{Type: JobFailed, Plan: "daily", PlanID: 1, JobID: 7, Databases: []Database{{Name: "a.fdb", Status: "failed", Error: "boom"}}})
	n.flush()
	got := r.take()
	if len(got) != 3 {
		t.Fatal("attempts", len(got))
	}
	if got[0].signature != Sign([]byte("k3y"), []byte(got[0].body)) || got[0].event != JobFailed {
		t.Fatal(got[0])
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(got[0].body), &body); err != nil {
		t.Fatal(err)
	}
	if body["server"] != "srv" || body["job_id"] != "7" || body["url"] != "https://backup.example/jobs/7" || body["plan"] != "daily" {
		t.Fatal(got[0].body)
	}
	d, _ := st.Deliveries(w.ID, 10)
	if len(d) != 3 || d[0].StatusCode != 200 || d[2].StatusCode != 502 || d[2].Attempt != 1 {
		t.Fatal(d)
	}
}

// The signature format is what a receiver computes: HMAC-SHA256 in hex.
func TestSign(t *testing.T) {
	const want = "sha256=f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8"
	if got := Sign([]byte("key"), []byte("The quick brown fox jumps over the lazy dog")); got != want {
		t.Fatal(got)
	}
}

func TestChatPresetsAndLanguage(t *testing.T) {
	n, st, box := setup(t)
	r := newReceiver(t)
	n.TelegramAPI = r.URL
	st.SetSetting("alert_language", "id")
	hook(t, st, box, store.Webhook{Name: "t", Kind: "telegram", URL: "-100"}, "123:abc")
	hook(t, st, box, store.Webhook{Name: "s", Kind: "slack", Language: "en"}, r.URL+"/slack")
	hook(t, st, box, store.Webhook{Name: "d", Kind: "discord"}, r.URL+"/discord")
	n.Notify(Event{Type: JobFailed, Plan: "a<b", PlanID: 1, Databases: []Database{{Name: "a.fdb", Status: "failed"}}})
	n.flush()
	byPath := map[string]string{}
	for _, g := range r.take() {
		byPath[g.path] = g.body
	}
	var tg, slack, discord map[string]any
	json.Unmarshal([]byte(byPath["/bot123:abc/sendMessage"]), &tg)
	json.Unmarshal([]byte(byPath["/slack"]), &slack)
	json.Unmarshal([]byte(byPath["/discord"]), &discord)
	if tg["chat_id"] != "-100" || tg["parse_mode"] != "HTML" || !strings.Contains(tg["text"].(string), "<b>❌ Backup gagal</b>") ||
		!strings.Contains(tg["text"].(string), "a&lt;b") {
		t.Fatal(byPath)
	}
	if !strings.HasPrefix(slack["text"].(string), "❌ Backup failed\n") || !strings.Contains(discord["content"].(string), "Backup gagal") {
		t.Fatal(slack, discord)
	}
}

func TestDeliveryErrorsHideSecrets(t *testing.T) {
	n, st, box := setup(t)
	n.TelegramAPI = "http://127.0.0.1:1"
	w := hook(t, st, box, store.Webhook{Name: "t", Kind: "telegram", URL: "1"}, "SECRETTOKEN")
	err := n.SendTest(context.Background(), w)
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatal(err)
	}
	d, _ := st.Deliveries(0, 10)
	if len(d) != 1 || strings.Contains(d[0].Error, "SECRETTOKEN") {
		t.Fatal(d)
	}
}

func TestFiltersDedupAndRecovered(t *testing.T) {
	n, st, box := setup(t)
	r := newReceiver(t)
	hook(t, st, box, store.Webhook{Name: "all", Kind: "generic", URL: r.URL + "/all"}, "k")
	hook(t, st, box, store.Webhook{Name: "other-plan", Kind: "generic", URL: r.URL + "/other", PlanIDs: []int64{2}}, "k")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n.Now = func() time.Time { return now }
	events := func() (out []string) {
		n.flush()
		for _, g := range r.take() {
			out = append(out, g.path+" "+g.event)
		}
		return out
	}
	job := func(status, item string) {
		n.JobFinished(store.Job{ID: 1, PlanID: 1, PlanName: "p", Kind: store.KindBackup, Status: status},
			[]store.JobItem{{Database: "a.fdb", Status: item}})
	}
	want := func(step string, expected ...string) {
		t.Helper()
		got := events()
		if strings.Join(got, ",") != strings.Join(expected, ",") {
			t.Fatalf("%s: got %v, want %v", step, got, expected)
		}
	}
	job(store.Failed, store.Failed)
	want("first failure", "/all job.failed")
	now = now.Add(30 * time.Minute)
	job(store.Failed, store.Failed)
	want("within cooldown")
	now = now.Add(31 * time.Minute)
	job(store.Failed, store.Failed)
	want("after cooldown", "/all job.failed")
	job(store.Succeeded, store.Succeeded)
	got := events()
	if len(got) != 2 {
		t.Fatal("succeeded and recovered", got)
	}
	job(store.Failed, store.Failed)
	want("failure right after recovery", "/all job.failed")
	job(store.Cancelled, store.Cancelled)
	want("cancel is not an alert")

	// A plan failing before any database recovers too.
	n.JobFinished(store.Job{PlanID: 3, Kind: store.KindBackup, Status: store.Failed, Error: "no databases"}, nil)
	want("empty failure", "/all job.failed")
	n.JobFinished(store.Job{PlanID: 3, Kind: store.KindBackup, Status: store.Succeeded}, []store.JobItem{{Database: "n.fdb", Status: store.Succeeded}})
	if got = events(); len(got) != 2 {
		t.Fatal(got)
	}
}
