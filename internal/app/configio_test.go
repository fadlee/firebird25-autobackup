package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

var key = map[string]string{"BACKUP_SECRET_KEY": strings.Repeat("ab", 32)}

func TestExportHasNoSecretsAndImports(t *testing.T) {
	ctx := context.Background()
	a, _ := newApp(t, key)
	a.Seed()
	sealed, _ := a.Engine.Box.Seal([]byte(`{"access_key":"AKIASECRET","secret_key":"TOPSECRET"}`))
	s3 := store.Destination{Name: "s3", Kind: "s3", Secret: sealed, Config: store.DestConfig{Endpoint: "s3.example.com", Bucket: "b", TLS: true}}
	a.Store.SaveDestination(&s3)
	plans, _ := a.Store.Plans()
	p := plans[0]
	p.Destinations = append(p.Destinations, store.PlanDestination{DestinationID: s3.ID, Retention: retention.Default()})
	if err := a.SavePlan(&p); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveWebhook(WebhookInput{Name: "tg", Kind: "telegram", URL: "-1", Secret: "BOTTOKEN", Events: []string{"job.failed"}, PlanIDs: []int64{p.ID}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SaveWebhook(WebhookInput{Name: "sl", Kind: "slack", Secret: "https://hooks.slack.example/SLACKSECRET", Events: []string{"job.failed"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	exp, err := a.Export()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(exp)
	for _, s := range []string{"AKIASECRET", "TOPSECRET", "BOTTOKEN", "SLACKSECRET"} {
		if strings.Contains(string(raw), s) {
			t.Fatal("secret in export:", s)
		}
	}

	// Into the same server: secrets stay.
	notes, err := a.Import(ctx, exp)
	if err != nil || len(notes) != 0 {
		t.Fatal(notes, err)
	}
	d, _ := a.Store.Destination(s3.ID)
	if len(d.Secret) == 0 {
		t.Fatal("secret lost on import")
	}

	// Into a fresh server: everything appears, secrets must be entered again.
	b, _ := newApp(t, key)
	b.Seed()
	exp.Destinations[0].Config.Path = b.Engine.Cfg.BackupDir
	exp.Settings.ServerName = "copied"
	notes, err = b.Import(ctx, exp)
	if err != nil || len(notes) != 3 {
		t.Fatal(notes, err)
	}
	hooks, _ := b.Store.Webhooks()
	if len(hooks) != 2 || hooks[0].Enabled || hooks[0].Secret != nil || len(hooks[1].PlanIDs) != 1 {
		t.Fatalf("%+v", hooks)
	}
	bp, _ := b.Store.Plans()
	if len(bp) != 1 || len(bp[0].Destinations) != 2 || b.Settings().ServerName != "copied" {
		t.Fatalf("%+v", bp)
	}
}

func TestWebhookNeedsKey(t *testing.T) {
	a, _ := newApp(t, nil)
	_, err := a.SaveWebhook(WebhookInput{Name: "tg", Kind: "telegram", URL: "-1", Secret: "x", Events: []string{"job.failed"}})
	if err == nil || !strings.Contains(err.Error(), "BACKUP_SECRET_KEY") {
		t.Fatal(err)
	}
}

func TestS3DestinationNeedsKey(t *testing.T) {
	a, _ := newApp(t, nil)
	_, err := a.SaveDestination(context.Background(), DestinationInput{Name: "s3", Kind: "s3", AccessKey: "a", SecretKey: "b",
		Config: store.DestConfig{Endpoint: "127.0.0.1:1", Bucket: "x"}})
	if err == nil || !strings.Contains(err.Error(), "BACKUP_SECRET_KEY") {
		t.Fatal(err)
	}
}
