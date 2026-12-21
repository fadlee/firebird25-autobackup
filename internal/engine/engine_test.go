package engine

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/fadlee/firebird25-autobackup/internal/config"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// The last two arguments are input and output. Names containing "bad" fail
// with half-written output, names containing "slow" hang.
const fakeGbak = `#!/bin/bash
echo "$*" >> "$(dirname "$0")/calls.txt"
in="${@: -2:1}"; out="${@: -1}"
case "$in" in
  *bad*) echo partial > "$out"; echo "gbak: simulated error"; exit 1;;
  *slow*) echo partial > "$out"; sleep 30;;
esac
if [ "$1" = "-c" ]; then cp "$in" "$out"; else cat "$in" > "$out"; fi
`

type sink struct {
	mu     sync.Mutex
	events []notify.Event
	jobs   []store.Job
}

func (s *sink) Notify(e notify.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *sink) JobFinished(j store.Job, _ []store.JobItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, j)
}

func (s *sink) types() (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		out = append(out, e.Type)
	}
	return out
}

type fixture struct {
	t     *testing.T
	e     *Engine
	sink  *sink
	dir   string
	local store.Destination
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"data", "backups", "prefix/bin", "state"} {
		must(os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	must(os.WriteFile(filepath.Join(dir, "prefix/bin/gbak"), []byte(fakeGbak), 0o755))
	must(os.WriteFile(filepath.Join(dir, "SYSDBA.password"), []byte("ISC_USER=SYSDBA\nISC_PASSWD=p@ss\\ word\\$1\n"), 0o600))
	env := map[string]string{
		"FB_PREFIX": dir + "/prefix", "FB_DATA_DIR": dir + "/data", "FB_BACKUP_DIR": dir + "/backups",
		"FB_PASSWORD_FILE": dir + "/SYSDBA.password", "BACKUP_STATE_DIR": dir + "/state",
	}
	cfg := config.Load(func(k string) string { return env[k] })
	st, err := store.Open(cfg.DBPath())
	must(err)
	t.Cleanup(func() { st.Close() })
	// Keep disk.low out of the results on a nearly full developer machine.
	must(st.SetSetting(SetDiskLowPercent, "0.000001"))
	box, err := secret.New(strings.Repeat("ab", 32))
	must(err)
	e := New(cfg, st, box)
	e.Log = log.New(io.Discard, "", 0)
	e.S3Delays = []time.Duration{time.Millisecond}
	sk := &sink{}
	e.Sink = sk
	local := store.Destination{Name: "local", Kind: "local", Config: store.DestConfig{Path: cfg.BackupDir, Flat: true}}
	must(st.SaveDestination(&local))
	return &fixture{t: t, e: e, sink: sk, dir: dir, local: local}
}

func (f *fixture) db(names ...string) {
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(f.dir, "data", n), []byte("content of "+n), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) plan(name string, p retention.Policy, databases ...string) store.Plan {
	if len(databases) == 0 {
		databases = []string{"*"}
	}
	plan := store.Plan{Name: name, Enabled: true, Databases: databases, Cron: "0 2 * * *", VerifyMode: "off",
		VerifyCron: "0 4 * * 0", CatchupHours: 24, TimeoutMinutes: 5,
		Destinations: []store.PlanDestination{{DestinationID: f.local.ID, Retention: p}}}
	if err := f.e.Store.SavePlan(&plan); err != nil {
		f.t.Fatal(err)
	}
	return plan
}

func (f *fixture) run(r Request) store.Job {
	f.t.Helper()
	if r.Trigger == "" {
		r.Trigger = "cli"
	}
	j, err := f.e.RunNow(context.Background(), r)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *fixture) files(pattern string) []string {
	m, _ := filepath.Glob(filepath.Join(f.dir, "backups", pattern))
	return m
}

func (f *fixture) log(j store.Job) string {
	b, _ := os.ReadFile(j.LogPath)
	return string(b)
}

func (f *fixture) noStaging() {
	f.t.Helper()
	m, _ := filepath.Glob(filepath.Join(f.e.StagingDir(), "*"))
	if len(m) != 0 {
		f.t.Error("staging leftovers:", m)
	}
}

func keepOne() retention.Policy { return retention.Policy{Mode: "gfs", KeepLast: 1} }

func TestBackupAllDatabases(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb", "two.BJDB")
	p := f.plan("default", retention.Default())
	j := f.run(Request{PlanID: p.ID})
	if j.Status != store.Succeeded {
		t.Fatal(j.Status, j.Error, f.log(j))
	}
	files := f.files("*.fbk.gz")
	if len(files) != 2 {
		t.Fatal("flat layout expected:", files)
	}
	// Archive content, checksum sidecar and catalog agree.
	raw, _ := os.ReadFile(files[0])
	sum := sha256.Sum256(raw)
	side, _ := os.ReadFile(files[0] + ".sha256")
	if string(side) != hex.EncodeToString(sum[:])+"  "+filepath.Base(files[0])+"\n" {
		t.Fatalf("sidecar %q", side)
	}
	r, _ := os.Open(files[0])
	defer r.Close()
	zr, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(zr); string(body) != "content of one.fdb" {
		t.Fatal(string(body))
	}
	rows, _ := f.e.Store.Backups(store.BackupFilter{Database: "one.fdb"})
	if len(rows) != 1 || rows[0].SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal(rows)
	}
	calls, _ := os.ReadFile(f.dir + "/prefix/bin/calls.txt")
	if !strings.Contains(string(calls), `-password p@ss word$1 -role RDB$ADMIN -garbage_collect -verbose `) {
		t.Fatal(string(calls))
	}
	if strings.Contains(f.log(j), "p@ss word") {
		t.Fatal("password in the job log")
	}
	f.noStaging()
}

func TestFailureKeepsOldBackups(t *testing.T) {
	f := newFixture(t)
	f.db("bad.fdb")
	p := f.plan("default", keepOne())
	old := store.Backup{PlanID: p.ID, Database: "bad.fdb", DestinationID: f.local.ID, Key: "bad_20200101_000000.fbk.gz", CreatedAt: time.Unix(1, 0)}
	f.e.Store.AddBackup(&old)
	os.WriteFile(f.dir+"/backups/"+old.Key, []byte("old"), 0o644)
	j := f.run(Request{PlanID: p.ID})
	if j.Status != store.Failed {
		t.Fatal(j.Status)
	}
	if got := f.files("*"); len(got) != 1 {
		t.Fatal(got)
	}
	items, _ := f.e.Store.Items(j.ID)
	if items[0].GbakExit != 1 || !strings.Contains(f.log(j), "simulated error") {
		t.Fatal(items[0], f.log(j))
	}
	f.noStaging()
}

func TestRetentionPerDatabaseAfterSuccess(t *testing.T) {
	f := newFixture(t)
	f.db("db.fdb", "db_x.fdb")
	p := f.plan("default", keepOne(), "db.fdb")
	for _, n := range []string{"db_20200101_000000.fbk.gz", "db_x_20200101_000000.fbk.gz", "db_19990101_000000.fbk.gz"} {
		os.WriteFile(f.dir+"/backups/"+n, []byte("old"), 0o644)
	}
	add := func(db, key string) {
		f.e.Store.AddBackup(&store.Backup{PlanID: p.ID, Database: db, DestinationID: f.local.ID, Key: key, CreatedAt: time.Unix(1577836800, 0)})
	}
	add("db.fdb", "db_20200101_000000.fbk.gz")
	add("db_x.fdb", "db_x_20200101_000000.fbk.gz")
	j := f.run(Request{PlanID: p.ID})
	if j.Status != store.Succeeded {
		t.Fatal(j.Status, f.log(j))
	}
	if _, err := os.Stat(f.dir + "/backups/db_20200101_000000.fbk.gz"); !os.IsNotExist(err) {
		t.Error("expired backup not deleted")
	}
	for _, keep := range []string{"db_x_20200101_000000.fbk.gz", "db_19990101_000000.fbk.gz"} {
		if _, err := os.Stat(f.dir + "/backups/" + keep); err != nil {
			t.Error("must not be touched:", keep)
		}
	}
	if got := f.sink.types(); len(got) != 1 || got[0] != notify.RetentionDeleted {
		t.Error(got)
	}
}

func TestMissingDatabaseIsPartial(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	p := f.plan("default", keepOne(), "one.fdb", "gone.fdb")
	j := f.run(Request{PlanID: p.ID})
	items, _ := f.e.Store.Items(j.ID)
	if j.Status != store.Partial || items[1].Error != "database file not found" {
		t.Fatal(j.Status, items)
	}
}

func TestUnreachableS3IsPartial(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	sealed, _ := f.e.Box.Seal([]byte(`{"access_key":"a","secret_key":"b"}`))
	s3 := store.Destination{Name: "s3", Kind: "s3", Secret: sealed,
		Config: store.DestConfig{Endpoint: "127.0.0.1:1", Bucket: "b", Region: "us-east-1", PathStyle: true}}
	f.e.Store.SaveDestination(&s3)
	p := f.plan("default", keepOne())
	p.Destinations = append([]store.PlanDestination{{DestinationID: s3.ID, Retention: keepOne()}}, p.Destinations...)
	f.e.Store.SavePlan(&p)
	j := f.run(Request{PlanID: p.ID})
	if j.Status != store.Partial {
		t.Fatal(j.Status, f.log(j))
	}
	if len(f.files("*.fbk.gz")) != 1 {
		t.Fatal("the local copy must exist")
	}
	if !strings.Contains(f.log(j), "retrying in") {
		t.Fatal("no retry:", f.log(j))
	}
}

func TestSameBaseNameNeverOverwrites(t *testing.T) {
	f := newFixture(t)
	f.db("x.fdb", "x.BJDB")
	p := f.plan("default", retention.Default())
	f.e.Now = func() time.Time { return time.Date(2026, 5, 1, 2, 0, 0, 0, time.UTC) }
	for range 2 {
		if j := f.run(Request{PlanID: p.ID}); j.Status != store.Succeeded {
			t.Fatal(j.Status, f.log(j))
		}
	}
	for _, want := range []string{"x_20260501_020000", "x_20260501_020001", "x_BJDB_20260501_020000", "x_BJDB_20260501_020001"} {
		if len(f.files(want+".fbk.gz")) != 1 {
			t.Error("missing", want, f.files("*.gz"))
		}
	}
}

func TestLockHeld(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	p := f.plan("default", keepOne())
	unlock, err := f.e.tryLock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := f.e.RunNow(context.Background(), Request{PlanID: p.ID, Trigger: "cli"}); !errors.Is(err, ErrLocked) {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.dir + "/prefix/bin/calls.txt"); err == nil {
		t.Fatal("gbak must not run")
	}
}

func (f *fixture) wait(id int64, status string) store.Job {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		j, err := f.e.Store.Job(id)
		if err != nil {
			f.t.Fatal(err)
		}
		if j.Status == status {
			return j
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("job %d is %s, want %s: %s", id, j.Status, status, f.log(j))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) waitGbak() {
	f.t.Helper()
	for range 500 {
		if _, err := os.Stat(f.dir + "/prefix/bin/calls.txt"); err == nil {
			time.Sleep(100 * time.Millisecond)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Fatal("gbak never started")
}

func TestQueueSkipAndCancel(t *testing.T) {
	f := newFixture(t)
	f.db("slow.fdb")
	p := f.plan("default", keepOne())
	other := f.plan("other", keepOne())
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.e.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()

	first, _ := f.e.Enqueue(Request{PlanID: p.ID, Trigger: "manual"})
	f.wait(first.ID, store.Running)
	f.waitGbak()
	again, _ := f.e.Enqueue(Request{PlanID: p.ID, Trigger: "schedule"})
	if again.Status != store.Skipped || again.Error != "already queued" {
		t.Fatal(again)
	}
	second, _ := f.e.Enqueue(Request{PlanID: other.ID, Trigger: "manual"})
	if second.Status != store.Queued {
		t.Fatal(second.Status)
	}
	if err := f.e.Cancel(second.ID); err != nil {
		t.Fatal(err)
	}
	f.wait(second.ID, store.Cancelled)
	if err := f.e.Cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	f.wait(first.ID, store.Cancelled)
	f.noStaging()
	if err := f.e.Cancel(first.ID); err == nil {
		t.Fatal("cancelling a finished job")
	}
}

func TestShutdownAndTimeout(t *testing.T) {
	f := newFixture(t)
	f.db("slow.fdb")
	p := f.plan("default", keepOne())

	ctx, stop := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() { f.e.Run(ctx); close(done) }()
	j, _ := f.e.Enqueue(Request{PlanID: p.ID, Trigger: "manual"})
	f.wait(j.ID, store.Running)
	f.waitGbak()
	begin := time.Now()
	stop(ErrShutdown)
	<-done
	if time.Since(begin) > 8*time.Second {
		t.Fatal("shutdown too slow")
	}
	got, _ := f.e.Store.Job(j.ID)
	if got.Status != store.Cancelled || got.Error != ErrShutdown.Error() {
		t.Fatal(got.Status, got.Error)
	}
	f.noStaging()

	ctx2, stop2 := context.WithTimeoutCause(context.Background(), 500*time.Millisecond, errTimeout)
	defer stop2()
	jt, err := f.e.RunNow(ctx2, Request{PlanID: p.ID, Trigger: "cli"})
	if err != nil || jt.Status != store.Timeout {
		t.Fatal(jt.Status, err)
	}
	f.noStaging()
}

func TestVerify(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	p := f.plan("default", retention.Default())
	p.VerifyMode = "every"
	f.e.Store.SavePlan(&p)
	f.run(Request{PlanID: p.ID})
	queued, err := f.e.Store.NextQueued()
	if err != nil || queued.Kind != store.KindVerify {
		t.Fatal(queued, err)
	}
	if err := f.e.runNext(context.Background()); err != nil {
		t.Fatal(err)
	}
	j, _ := f.e.Store.Job(queued.ID)
	rows, _ := f.e.Store.Backups(store.BackupFilter{})
	if j.Status != store.Succeeded || rows[0].VerifyStatus != "ok" || rows[0].VerifiedAt.IsZero() {
		t.Fatal(j.Status, j.Error, rows[0], f.log(j))
	}
	f.noStaging()

	// A damaged file fails and raises verify.failed.
	os.WriteFile(f.files("*.fbk.gz")[0], []byte("garbage"), 0o644)
	ids, _ := f.e.NewestBackups(p)
	bad := f.run(Request{Kind: store.KindVerify, PlanID: p.ID, Backups: ids})
	rows, _ = f.e.Store.Backups(store.BackupFilter{})
	if bad.Status != store.Failed || rows[0].VerifyStatus != "failed" {
		t.Fatal(bad.Status, rows[0].VerifyStatus)
	}
	if got := f.sink.types(); got[len(got)-1] != notify.VerifyFailed {
		t.Fatal(got)
	}
}

func TestSchedulerCatchUp(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	f.e.Store.SetSetting(SetTimezone, "Asia/Jakarta")
	p := f.plan("default", keepOne())
	loc, _ := time.LoadLocation("Asia/Jakarta")
	at := func(day, hour int) { f.e.Now = func() time.Time { return time.Date(2026, 3, day, hour, 0, 0, 0, loc) } }
	jobs := func() []store.Job {
		j, _ := f.e.Store.Jobs(store.JobFilter{PlanID: p.ID})
		return j
	}
	at(1, 23)
	f.e.Tick() // first pass only records the state
	if len(jobs()) != 0 {
		t.Fatal(jobs())
	}
	at(2, 5) // stopped across 02:00
	f.e.Tick()
	f.e.Tick()
	if j := jobs(); len(j) != 1 || j[0].Trigger != "catchup" {
		t.Fatal(j)
	}
	f.e.Store.CancelQueued(jobs()[0].ID, "test")
	p.CatchupHours = 2
	f.e.Store.SavePlan(&p)
	at(5, 5) // days later, outside the window
	f.e.Tick()
	if len(jobs()) != 1 {
		t.Fatal(jobs())
	}
	if got := f.sink.types(); len(got) != 1 || got[0] != notify.ScheduleMissed {
		t.Fatal(got)
	}
	// Editing the plan never fires immediately.
	p.Cron = "0 4 * * *"
	f.e.Store.SavePlan(&p)
	if err := f.e.ResetSchedule(p.ID); err != nil {
		t.Fatal(err)
	}
	f.e.Tick()
	if len(jobs()) != 1 {
		t.Fatal("edit triggered a run")
	}
}

func TestRecoverInterrupted(t *testing.T) {
	f := newFixture(t)
	stale := store.Job{Kind: store.KindBackup, Trigger: "schedule", Status: store.Running, QueuedAt: time.Now()}
	f.e.Store.CreateJob(&stale)
	os.MkdirAll(f.e.jobStaging(stale.ID), 0o700)
	if err := f.e.Recover(); err != nil {
		t.Fatal(err)
	}
	got, _ := f.e.Store.Job(stale.ID)
	if got.Status != store.Cancelled {
		t.Fatal(got.Status)
	}
	f.noStaging()
}

func TestRemovedDatabaseBecomesStale(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb", "two.fdb")
	p := f.plan("default", keepOne(), "one.fdb", "two.fdb")
	f.run(Request{PlanID: p.ID})
	os.Remove(f.dir + "/data/two.fdb")

	now := time.Now()
	f.e.Now = func() time.Time { return now.Add(47 * time.Hour) }
	f.e.CheckStale()
	if got := f.sink.types(); len(got) != 0 {
		t.Fatal("stale before the threshold", got)
	}
	f.e.Now = func() time.Time { return now.Add(49 * time.Hour) }
	if _, stale := f.e.Stale(p, "two.fdb"); !stale {
		t.Fatal("not stale")
	}
	j := f.run(Request{PlanID: p.ID})
	if j.Status != store.Partial {
		t.Fatal(j.Status)
	}
	f.e.CheckStale()
	stale := 0
	for _, e := range f.sink.events {
		if e.Type == notify.BackupStale {
			stale++
			if e.Databases[0].Name != "two.fdb" {
				t.Fatal(e.Databases)
			}
		}
	}
	if stale != 1 {
		t.Fatal(f.sink.types())
	}
}

func TestSchedulerWeeklyVerify(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	f.e.Store.SetSetting(SetTimezone, "UTC")
	p := f.plan("default", retention.Default())
	p.VerifyMode = "weekly"
	f.e.Store.SavePlan(&p)
	f.run(Request{PlanID: p.ID})
	// 2026-03-01 is a Sunday; verification runs at 04:00.
	at := func(hour, min int) {
		f.e.Now = func() time.Time { return time.Date(2026, 3, 1, hour, min, 0, 0, time.UTC) }
	}
	at(3, 59)
	f.e.Tick()
	at(4, 0)
	f.e.Tick()
	if err := f.e.runNext(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, _ := f.e.Store.Backups(store.BackupFilter{})
	jobs, _ := f.e.Store.Jobs(store.JobFilter{Kind: store.KindVerify})
	if len(jobs) != 1 || jobs[0].Trigger != "schedule" || jobs[0].Status != store.Succeeded || rows[0].VerifyStatus != "ok" {
		t.Fatal(jobs, rows)
	}
	f.noStaging()
}

// cancelOnFinish tries to cancel a job from the moment its result is recorded,
// while the engine is still wrapping it up.
type cancelOnFinish struct {
	*sink
	e   *Engine
	err error
}

func (c *cancelOnFinish) JobFinished(j store.Job, _ []store.JobItem) { c.err = c.e.Cancel(j.ID) }

func TestCancelAfterTheResultIsRecorded(t *testing.T) {
	f := newFixture(t)
	f.db("one.fdb")
	p := f.plan("default", keepOne())
	c := &cancelOnFinish{sink: f.sink, e: f.e}
	f.e.Sink = c
	// Through the queue, as the server does; RunNow cannot be cancelled at all.
	queued, err := f.e.Enqueue(Request{PlanID: p.ID, Trigger: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.runNext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j, _ := f.e.Store.Job(queued.ID); j.Status != store.Succeeded {
		t.Fatal(j.Status, j.Error)
	}
	if c.err == nil {
		t.Fatal("cancelling a finished job")
	}
}
