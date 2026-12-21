package app

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/fadlee/firebird25-autobackup/internal/config"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

func newApp(t *testing.T, extra map[string]string) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{"FB_DATA_DIR": dir + "/data", "FB_BACKUP_DIR": dir + "/backups", "BACKUP_STATE_DIR": dir + "/state"}
	for k, v := range extra {
		env[k] = v
	}
	os.MkdirAll(dir+"/data", 0o755)
	cfg := config.Load(func(k string) string { return env[k] })
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secret.New(cfg.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(cfg, st, box)
	e.Log = log.New(io.Discard, "", 0)
	return New(e), dir
}

func TestSeedFromLegacyEnv(t *testing.T) {
	a, dir := newApp(t, map[string]string{
		"BACKUP_CRON": "30 1 * * 7", "BACKUP_DATABASES": " a.fdb, b.fdb ,", "BACKUP_RETENTION_DAYS": "14", "TZ": "Asia/Jakarta",
	})
	warnings, err := a.Seed()
	if err != nil || len(warnings) != 4 {
		t.Fatal(warnings, err)
	}
	plans, _ := a.Store.Plans()
	p := plans[0]
	if p.Name != "default" || p.Cron != "30 1 * * 0" || strings.Join(p.Databases, ",") != "a.fdb,b.fdb" ||
		p.VerifyMode != "weekly" || p.Destinations[0].Retention != retention.Simple(14, 3) {
		t.Fatalf("%+v", p)
	}
	d, _ := a.Store.Destinations()
	if d[0].Name != "local" || d[0].Config.Path != dir+"/backups" || !d[0].Config.Flat {
		t.Fatalf("%+v", d)
	}
	if a.Store.Setting(engine.SetTimezone, "") != "Asia/Jakarta" {
		t.Fatal("timezone")
	}
	// Second start seeds nothing again.
	if _, err := a.Seed(); err != nil {
		t.Fatal(err)
	}
	if plans, _ = a.Store.Plans(); len(plans) != 1 {
		t.Fatal(plans)
	}
}

func TestSeedDefaults(t *testing.T) {
	a, _ := newApp(t, map[string]string{"BACKUP_CRON": "nonsense"})
	warnings, err := a.Seed()
	if err != nil || len(warnings) != 2 {
		t.Fatal(warnings, err)
	}
	plans, _ := a.Store.Plans()
	if plans[0].Cron != "0 2 * * *" || !plans[0].All() || plans[0].Destinations[0].Retention.Days != 7 {
		t.Fatalf("%+v", plans[0])
	}
}

func TestValidation(t *testing.T) {
	ctx := context.Background()
	a, dir := newApp(t, nil)
	a.Seed()
	p, _ := a.Store.Plans()
	for name, change := range map[string]func(*store.Plan){
		"empty name":  func(p *store.Plan) { p.Name = " " },
		"no database": func(p *store.Plan) { p.Databases = nil },
		"path":        func(p *store.Plan) { p.Databases = []string{"../etc/x.fdb"} },
		"cron":        func(p *store.Plan) { p.Cron = "x" },
		"tz":          func(p *store.Plan) { p.Timezone = "Mars/Base" },
		"verify":      func(p *store.Plan) { p.VerifyMode = "daily" },
		"timeout":     func(p *store.Plan) { p.TimeoutMinutes = 0 },
		"no dest":     func(p *store.Plan) { p.Destinations = nil },
		"bad dest":    func(p *store.Plan) { p.Destinations = []store.PlanDestination{{DestinationID: 99}} },
	} {
		plan := p[0]
		change(&plan)
		if err := a.SavePlan(&plan); err == nil {
			t.Error(name, "accepted")
		}
	}
	for name, path := range map[string]string{
		"relative": "backups", "root": "/", "data": dir + "/data", "below data": dir + "/data/x/y",
		"staging": dir + "/state/staging/z", "dotdot": dir + "/other/../data",
	} {
		if _, err := a.SaveDestination(ctx, DestinationInput{Name: "n", Kind: "local", Config: store.DestConfig{Path: path}}); err == nil {
			t.Error(name, "accepted")
		}
	}
	os.Symlink(dir+"/data", dir+"/link")
	if _, err := a.SaveDestination(ctx, DestinationInput{Name: "n", Kind: "local", Config: store.DestConfig{Path: dir + "/link/sub"}}); err == nil {
		t.Error("symlink into data accepted")
	}
	// Without a key, S3 cannot be saved and the message says why.
	_, err := a.SaveDestination(ctx, DestinationInput{Name: "s3", Kind: "s3", AccessKey: "a", SecretKey: "b",
		Config: store.DestConfig{Endpoint: "https://s3.example.com", Bucket: "b"}})
	if err == nil || !strings.Contains(err.Error(), "BACKUP_SECRET_KEY") {
		t.Fatal(err)
	}
	d, err := a.SaveDestination(ctx, DestinationInput{Name: "nas", Kind: "local", Config: store.DestConfig{Path: dir + "/nas", Flat: true}})
	if err != nil || d.Config.Flat {
		t.Fatal(d, err)
	}
	if err := a.DeleteDestination(p[0].Destinations[0].DestinationID); err == nil {
		t.Fatal("destination in use deleted")
	}
	if err := a.DeleteDestination(d.ID); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewMatchesNextRun(t *testing.T) {
	a, dir := newApp(t, nil)
	a.Seed()
	os.WriteFile(dir+"/data/a.fdb", []byte("x"), 0o600)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	a.Engine.Now = func() time.Time { return now }
	plans, _ := a.Store.Plans()
	p := plans[0]
	dest := p.Destinations[0].DestinationID
	for i, key := range []string{"a_1", "a_2", "a_3"} {
		a.Store.AddBackup(&store.Backup{PlanID: p.ID, Database: "a.fdb", DestinationID: dest, Key: key, CreatedAt: now.AddDate(0, 0, -i-1)})
	}
	// keep_last 2 counts the backup the next run adds.
	del, err := a.PreviewRetention(p.ID, dest, retention.Policy{Mode: "gfs", KeepLast: 2})
	if err != nil || len(del) != 2 || del[0].Key != "a_2" || del[1].Key != "a_3" {
		t.Fatal(del, err)
	}
	if rows, _ := a.Store.Backups(store.BackupFilter{}); len(rows) != 3 {
		t.Fatal("preview deleted something")
	}
}

func TestLegacyImport(t *testing.T) {
	ctx := context.Background()
	a, dir := newApp(t, map[string]string{"TZ": "Asia/Jakarta"})
	a.Seed()
	os.WriteFile(dir+"/data/db.fdb", nil, 0o600)
	os.MkdirAll(dir+"/backups/sub", 0o755)
	for _, n := range []string{"db_20260101_020000.fbk.gz", "db_x_20260102_020000.fbk.gz", "notes.txt", "db_20260101.fbk.gz", "sub/db_20260101_020000.fbk.gz"} {
		os.WriteFile(filepath.Join(dir, "backups", n), []byte("data"), 0o644)
	}
	n, dest := a.PendingLegacy(ctx)
	if n != 2 {
		t.Fatal(n)
	}
	plans, _ := a.Store.Plans()
	got, err := a.ImportLegacy(ctx, dest, plans[0].ID)
	if err != nil || got != 2 {
		t.Fatal(got, err)
	}
	rows, _ := a.Store.Backups(store.BackupFilter{Database: "db_x.fdb"})
	if len(rows) != 1 || !rows[0].Imported || rows[0].SHA256 == "" {
		t.Fatal(rows)
	}
	if h := rows[0].CreatedAt.UTC().Format("2006-01-02 15:04"); h != "2026-01-01 19:00" {
		t.Fatal(h)
	}
	if n, _ = a.PendingLegacy(ctx); n != 0 {
		t.Fatal(n)
	}
}

func TestRestoreCommand(t *testing.T) {
	a, _ := newApp(t, nil)
	got := a.RestoreCommand(store.Backup{Database: "my db.fdb", Key: "p/my db/my db_20261222_020000.fbk.gz"})
	want := "gunzip -c 'my db_20261222_020000.fbk.gz' > '/tmp/my db_20261222_020000.fbk'\ngbak -c -user SYSDBA -password '<password>' '/tmp/my db_20261222_020000.fbk' '"
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "/my db_restored.fdb'") {
		t.Fatal(got)
	}
}
