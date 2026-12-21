package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/retention"
)

func TestOpenMigrateAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state dir", "f?b#.db") // URL-special characters
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	d := Destination{Name: "local", Kind: "local", Config: DestConfig{Path: "/b", Flat: true}}
	if err := s.SaveDestination(&d); err != nil {
		t.Fatal(err)
	}
	p := Plan{Name: "default", Enabled: true, Databases: []string{"*"}, Cron: "0 2 * * *", VerifyMode: "weekly",
		VerifyCron: "0 4 * * 0", CatchupHours: 24, TimeoutMinutes: 360,
		Destinations: []PlanDestination{{DestinationID: d.ID, Retention: retention.Simple(7, 3)}}}
	if err := s.SavePlan(&p); err != nil {
		t.Fatal(err)
	}
	got, err := s.Plan(p.ID)
	if err != nil || !got.All() || got.Destinations[0].Retention.Days != 7 {
		t.Fatalf("%+v %v", got, err)
	}
	if names, _ := s.DestinationPlans(d.ID); len(names) != 1 {
		t.Fatal(names)
	}
	b := Backup{PlanID: p.ID, Database: "a.fdb", DestinationID: d.ID, Key: "k", CreatedAt: time.Unix(100, 0)}
	if err := s.AddBackup(&b); err != nil {
		t.Fatal(err)
	}
	dup := b
	if err := s.AddBackup(&dup); err == nil {
		t.Fatal("same object twice")
	}
	j := Job{Kind: KindBackup, Trigger: "cli", Status: Succeeded, QueuedAt: time.Unix(1, 0), FinishedAt: time.Unix(2, 0), LogPath: "x.log"}
	if err := s.CreateJob(&j); err != nil {
		t.Fatal(err)
	}
	logs, err := s.Housekeeping(time.Unix(1000, 0))
	if err != nil || len(logs) != 1 {
		t.Fatal(logs, err)
	}
	if _, err := s.Backup(b.ID); err != nil {
		t.Fatal("housekeeping removed a live backup")
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal("reopen:", err)
	}
	s.Close()
}
