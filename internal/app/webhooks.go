package app

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// WebhookInput is the alert form. An empty secret keeps the saved one.
type WebhookInput struct {
	ID       int64    `json:"-"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	URL      string   `json:"url"`              // generic: URL; telegram: chat id
	Secret   string   `json:"secret,omitempty"` // HMAC secret, bot token or incoming webhook URL
	Events   []string `json:"events"`
	PlanIDs  []int64  `json:"plan_ids"`
	Language string   `json:"language"`
	Enabled  bool     `json:"enabled"`
}

// WebhookKinds are the supported presets.
var WebhookKinds = []string{"telegram", "generic", "slack", "discord", "gchat"}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// SaveWebhook validates and stores a webhook.
func (a *App) SaveWebhook(in WebhookInput) (store.Webhook, error) {
	w := store.Webhook{ID: in.ID, Name: strings.TrimSpace(in.Name), Kind: in.Kind, URL: strings.TrimSpace(in.URL),
		Events: in.Events, PlanIDs: in.PlanIDs, Language: in.Language, Enabled: in.Enabled}
	if w.PlanIDs == nil {
		w.PlanIDs = []int64{}
	}
	if w.Name == "" || len(w.Name) > 100 {
		return w, invalid("the webhook needs a name of at most 100 characters")
	}
	if !slices.Contains(WebhookKinds, w.Kind) {
		return w, invalid("unknown webhook kind %q", w.Kind)
	}
	others, err := a.Store.Webhooks()
	if err != nil {
		return w, err
	}
	for _, o := range others {
		if o.ID != w.ID && strings.EqualFold(o.Name, w.Name) {
			return w, invalid("a webhook named %q already exists", o.Name)
		}
	}
	if w.ID > 0 {
		old, err := a.Store.Webhook(w.ID)
		if err != nil {
			return w, err
		}
		if old.Kind != w.Kind {
			return w, invalid("the kind of a webhook cannot change")
		}
		w.Secret = old.Secret
	}
	if len(w.Events) == 0 {
		return w, invalid("choose at least one event")
	}
	for _, e := range w.Events {
		known := false
		for _, t := range notify.EventTypes {
			known = known || t.Name == e
		}
		if !known {
			return w, invalid("unknown event %q", e)
		}
	}
	if w.Language != "" && !slices.Contains(notify.Languages, w.Language) {
		return w, invalid("unknown language %q", w.Language)
	}
	secret := strings.TrimSpace(in.Secret)
	switch w.Kind {
	case "generic":
		if !isHTTPURL(w.URL) {
			return w, invalid("enter an http(s) URL")
		}
	case "telegram":
		if w.URL == "" {
			return w, invalid("enter the chat id")
		}
		if secret != "" && strings.ContainsAny(secret, "/?# ") {
			return w, invalid("that is not a bot token")
		}
	default:
		w.URL = ""
		if secret != "" && !isHTTPURL(secret) {
			return w, invalid("enter the incoming webhook URL (https://…)")
		}
	}
	if secret != "" {
		if !a.Engine.Box.Ready() {
			return w, invalid("BACKUP_SECRET_KEY is not set, so webhook secrets cannot be saved. Set a 32-byte key (for example: openssl rand -base64 32) and restart the container")
		}
		if w.Secret, err = a.Engine.Box.Seal([]byte(secret)); err != nil {
			return w, err
		}
	}
	if len(w.Secret) == 0 {
		what := map[string]string{"generic": "signing secret", "telegram": "bot token"}[w.Kind]
		if what == "" {
			what = "incoming webhook URL"
		}
		return w, invalid("enter the %s", what)
	}
	return w, a.Store.SaveWebhook(&w)
}

// TestWebhook sends a sample event now.
func (a *App) TestWebhook(ctx context.Context, id int64) error {
	w, err := a.Store.Webhook(id)
	if err != nil {
		return err
	}
	if err := a.Notifier.SendTest(ctx, w); err != nil {
		return invalid("test failed: %v", err)
	}
	return nil
}
