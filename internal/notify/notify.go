package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Setting keys shared with the engine.
const (
	setServerName = "server_name"
	setBaseURL    = "base_url"
	setLanguage   = "alert_language"
)

// Notifier sends events to the configured webhooks.
type Notifier struct {
	Store *store.Store
	Box   *secret.Box
	Log   *log.Logger
	Now   func() time.Time
	// Delays are the waits before the retries of a failed delivery.
	Delays []time.Duration
	// Cooldown suppresses repeats of the same failure.
	Cooldown time.Duration
	// TelegramAPI is the base URL of the Bot API.
	TelegramAPI string

	client *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex // serialises dedup decisions
}

// New returns a Notifier with production defaults.
func New(st *store.Store, box *secret.Box) *Notifier {
	ctx, cancel := context.WithCancel(context.Background())
	return &Notifier{
		Store: st, Box: box, Log: log.Default(), Now: time.Now,
		Delays:      []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute},
		Cooldown:    time.Hour,
		TelegramAPI: "https://api.telegram.org",
		client: &http.Client{
			Timeout: 15 * time.Second,
			// Secrets may be in the URL or headers; never follow them elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		ctx: ctx, cancel: cancel,
	}
}

// Close waits up to limit for deliveries in flight, then abandons retries.
func (n *Notifier) Close(limit time.Duration) {
	done := make(chan struct{})
	go func() { n.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
	}
	n.cancel()
	<-done
}

// deduplicated lists the events whose repeats are suppressed.
var deduplicated = []string{JobFailed, JobPartial, ScheduleMissed, BackupStale, DiskLow, VerifyFailed}

// SentPrefix marks the alert_state keys that record when an alert went out.
const SentPrefix = "sent|"

func sentKey(event string, planID int64, target string) string {
	return SentPrefix + event + "|" + strconv.FormatInt(planID, 10) + "|" + target
}

// targets are what an event is about, for deduplication.
func (e Event) targets() []string {
	if len(e.Databases) == 0 {
		return []string{e.Target}
	}
	out := make([]string, len(e.Databases))
	for i, d := range e.Databases {
		out[i] = d.Name
	}
	return out
}

// Notify sends e to every webhook that subscribes to it.
func (n *Notifier) Notify(e Event) {
	if e.Time.IsZero() {
		e.Time = n.Now()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.Now()
	targets := e.targets()
	if slices.Contains(deduplicated, e.Type) {
		recent := func(t string) bool {
			_, at, ok := n.Store.AlertState(sentKey(e.Type, e.PlanID, t))
			return ok && now.Sub(at) < n.Cooldown
		}
		if !slices.ContainsFunc(targets, func(t string) bool { return !recent(t) }) {
			return
		}
	}
	// These records also feed the recent alerts of the dashboard, so routine
	// successes are left out.
	if slices.Contains(deduplicated, e.Type) || e.Type == JobRecovered {
		for _, t := range targets {
			if err := n.Store.SetAlertState(sentKey(e.Type, e.PlanID, t), e.Plan, now); err != nil {
				n.Log.Printf("alerts: %v", err)
			}
		}
	}
	hooks, err := n.Store.Webhooks()
	if err != nil {
		n.Log.Printf("alerts: %v", err)
		return
	}
	for _, w := range hooks {
		if !w.Enabled || !slices.Contains(w.Events, e.Type) {
			continue
		}
		if len(w.PlanIDs) > 0 && e.PlanID > 0 && !slices.Contains(w.PlanIDs, e.PlanID) {
			continue
		}
		m := n.envelope(e)
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			n.deliver(w, m)
		}()
	}
}

func (n *Notifier) envelope(e Event) envelope {
	m := envelope{Event: e, Server: n.Store.Setting(setServerName, "")}
	if base := strings.TrimRight(n.Store.Setting(setBaseURL, ""), "/"); base != "" && e.JobID > 0 {
		m.URL = base + "/jobs/" + strconv.FormatInt(e.JobID, 10)
	}
	return m
}

// JobFinished raises job.failed, job.partial, job.succeeded and job.recovered.
func (n *Notifier) JobFinished(j store.Job, items []store.JobItem) {
	if j.Kind != store.KindBackup || j.Status == store.Cancelled || j.Status == store.Skipped {
		return
	}
	stateKey := func(db string) string { return "state|" + strconv.FormatInt(j.PlanID, 10) + "|" + db }
	var all, failing, recovered []Database
	delivered := false
	for _, it := range items {
		d := Database{Name: it.Database, Status: it.Status, Error: it.Error}
		all = append(all, d)
		delivered = delivered || slices.ContainsFunc(it.Results, func(r store.DestResult) bool { return r.OK })
		switch it.Status {
		case store.Succeeded:
			if state, _, _ := n.Store.AlertState(stateKey(it.Database)); state == "failed" {
				recovered = append(recovered, d)
			}
			n.setState(stateKey(it.Database), "ok")
		case store.Failed, store.Partial:
			failing = append(failing, d)
			n.setState(stateKey(it.Database), "failed")
		}
	}
	// A plan can fail before it reaches any database.
	planKey := stateKey("")
	switch {
	case len(items) == 0 && j.Status != store.Succeeded:
		n.setState(planKey, "failed")
	case j.Status == store.Succeeded:
		if state, _, _ := n.Store.AlertState(planKey); state == "failed" {
			if len(recovered) == 0 {
				recovered = all
			}
			n.setState(planKey, "ok")
			n.forget(j.PlanID, []string{""})
		}
	}

	e := Event{Time: n.Now(), PlanID: j.PlanID, Plan: j.PlanName, JobID: j.ID, Message: j.Error}
	switch {
	case j.Status == store.Succeeded:
		e.Type, e.Databases = JobSucceeded, all
	case j.Status == store.Partial || j.Status == store.Timeout && delivered:
		e.Type, e.Databases = JobPartial, failing
	default:
		e.Type, e.Databases = JobFailed, failing
	}
	n.Notify(e)

	if len(recovered) > 0 {
		names := make([]string, len(recovered))
		for i, d := range recovered {
			names[i] = d.Name
		}
		// A state change: the next failure must be sent at once.
		n.forget(j.PlanID, names)
		n.Notify(Event{Type: JobRecovered, Time: n.Now(), PlanID: j.PlanID, Plan: j.PlanName, JobID: j.ID, Databases: recovered})
	}
}

func (n *Notifier) setState(key, state string) {
	if err := n.Store.SetAlertState(key, state, n.Now()); err != nil {
		n.Log.Printf("alerts: %v", err)
	}
}

func (n *Notifier) forget(planID int64, targets []string) {
	for _, event := range []string{JobFailed, JobPartial, BackupStale, VerifyFailed} {
		for _, t := range targets {
			if err := n.Store.DeleteAlertState(sentKey(event, planID, t)); err != nil {
				n.Log.Printf("alerts: %v", err)
			}
		}
	}
}

func (n *Notifier) deliver(w store.Webhook, m envelope) {
	for attempt := 1; ; attempt++ {
		err := n.attempt(n.ctx, w, m, attempt)
		if err == nil {
			return
		}
		n.Log.Printf("alerts: webhook %q, attempt %d: %v", w.Name, attempt, err)
		if attempt > len(n.Delays) {
			return
		}
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(n.Delays[attempt-1]):
		}
	}
}

// SendTest sends a sample event once, whatever the webhook subscribes to.
func (n *Notifier) SendTest(ctx context.Context, w store.Webhook) error {
	e := Event{Type: Test, Time: n.Now(), Plan: "example", Databases: []Database{{Name: "example.fdb", Status: "succeeded"}}}
	return n.attempt(ctx, w, n.envelope(e), 1)
}

// attempt sends once and records the outcome. Errors never contain the URL, a
// token or a signature.
func (n *Notifier) attempt(ctx context.Context, w store.Webhook, m envelope, attempt int) error {
	code, err := n.send(ctx, w, m)
	d := store.Delivery{WebhookID: w.ID, Event: m.Event.Type, StatusCode: code, Attempt: attempt, SentAt: n.Now()}
	if err != nil {
		d.Error = err.Error()
	}
	if aerr := n.Store.AddDelivery(d); aerr != nil {
		n.Log.Printf("alerts: %v", aerr)
	}
	return err
}

func (n *Notifier) send(ctx context.Context, w store.Webhook, m envelope) (int, error) {
	var key []byte
	if len(w.Secret) > 0 {
		var err error
		if key, err = n.Box.Open(w.Secret); err != nil {
			return 0, err
		}
	}
	lang := w.Language
	if lang == "" {
		lang = n.Store.Setting(setLanguage, "en")
	}
	headers := map[string]string{"Content-Type": "application/json", "User-Agent": "fbbackup"}
	var target string
	var body []byte
	var err error
	switch w.Kind {
	case "generic":
		target = w.URL
		if body, err = m.genericBody(); err == nil && len(key) > 0 {
			headers["X-Fbbackup-Signature"] = Sign(key, body)
		}
		headers["X-Fbbackup-Event"] = m.Event.Type
	case "telegram":
		target = n.TelegramAPI + "/bot" + string(key) + "/sendMessage"
		body, err = json.Marshal(map[string]any{
			"chat_id": w.URL, "text": truncate(m.telegramText(lang), 4000), "parse_mode": "HTML", "disable_web_page_preview": true,
		})
	case "slack", "gchat":
		target = string(key)
		body, err = json.Marshal(map[string]string{"text": truncate(m.text(lang, plain, plain), 4000)})
	case "discord":
		target = string(key)
		body, err = json.Marshal(map[string]string{"content": truncate(m.text(lang, plain, plain), 2000)})
	default:
		return 0, fmt.Errorf("unknown webhook kind %q", w.Kind)
	}
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("the webhook URL or token is not valid")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := n.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, fmt.Errorf("request failed: %v", err)
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 200))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		msg := strings.TrimSpace(string(answer))
		if len(key) > 0 {
			msg = strings.ReplaceAll(msg, string(key), "***")
		}
		return res.StatusCode, fmt.Errorf("HTTP %d: %s", res.StatusCode, msg)
	}
	return res.StatusCode, nil
}

// Sign is the value of X-Fbbackup-Signature.
func Sign(key, body []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write(body)
	return "sha256=" + hex.EncodeToString(h.Sum(nil))
}
