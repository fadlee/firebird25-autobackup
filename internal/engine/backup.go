package engine

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/dest"
	"github.com/fadlee/firebird25-autobackup/internal/discovery"
	"github.com/fadlee/firebird25-autobackup/internal/fbcred"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// TimestampLayout is the date part of backup file names.
const TimestampLayout = "20060102_150405"

type target struct {
	row  store.Destination
	d    dest.Destination
	err  error // why the destination cannot be used
	plan *store.PlanDestination
}

func (e *Engine) targets(j *store.Job, plan *store.Plan) []target {
	var out []target
	add := func(id int64, pd *store.PlanDestination) {
		row, err := e.Store.Destination(id)
		if err == nil && !row.DeletedAt.IsZero() {
			err = errors.New("destination was deleted")
		}
		if row.Name == "" {
			row.ID, row.Name = id, fmt.Sprintf("#%d", id)
		}
		t := target{row: row, err: err, plan: pd}
		if t.err == nil {
			t.d, t.err = e.OpenDestination(row)
		}
		out = append(out, t)
	}
	if plan != nil {
		for i := range plan.Destinations {
			add(plan.Destinations[i].DestinationID, &plan.Destinations[i])
		}
	} else {
		for _, id := range j.Request.Destinations {
			add(id, nil)
		}
	}
	return out
}

// ObjectKey is where a backup file goes at a destination.
func ObjectKey(d store.Destination, base, filename string) string {
	if d.Config.Flat {
		return path.Join(d.Config.Prefix, filename)
	}
	return path.Join(strings.Trim(d.Config.Prefix, "/"), base, filename)
}

func (e *Engine) runBackup(ctx context.Context, j *store.Job, plan *store.Plan, lg *jobLog) (string, string) {
	databases := j.Request.Databases
	if plan != nil {
		var err error
		if databases, err = e.PlanDatabases(*plan); err != nil {
			return store.Failed, "cannot list databases: " + err.Error()
		}
	}
	if len(databases) == 0 {
		return store.Failed, "no databases found in " + e.Cfg.DataDir
	}
	targets := e.targets(j, plan)
	if len(targets) == 0 {
		return store.Failed, "no destination configured"
	}
	creds, credErr := e.Credentials()

	var succeeded, delivered int
	for _, db := range databases {
		if ctx.Err() != nil {
			break
		}
		item := &store.JobItem{JobID: j.ID, Database: db, Status: store.Running}
		if err := e.Store.SaveItem(item); err != nil {
			return store.Failed, err.Error()
		}
		err := credErr
		if err == nil {
			err = e.backupOne(ctx, j, plan, item, targets, creds, lg)
		}
		ok := 0
		for _, r := range item.Results {
			if r.OK {
				ok++
			}
		}
		delivered += ok
		switch {
		case ok == len(targets):
			item.Status = store.Succeeded
			succeeded++
		case ctx.Err() != nil:
			item.Status, item.Error = store.Cancelled, context.Cause(ctx).Error()
		case ok > 0:
			item.Status = store.Partial
		default:
			item.Status = store.Failed
		}
		if item.Error == "" && err != nil {
			item.Error = err.Error()
		}
		if item.Error == "" {
			for _, r := range item.Results {
				if !r.OK {
					item.Error = r.Destination + ": " + r.Error
					break
				}
			}
		}
		if item.Error != "" {
			lg.Printf("%s: %s: %s", db, item.Status, item.Error)
		} else {
			lg.Printf("%s: %s", db, item.Status)
		}
		if err := e.Store.SaveItem(item); err != nil {
			return store.Failed, err.Error()
		}
	}
	switch {
	case succeeded == len(databases):
		return store.Succeeded, ""
	case delivered > 0:
		return store.Partial, fmt.Sprintf("%d of %d databases reached every destination", succeeded, len(databases))
	}
	return store.Failed, "no backup reached any destination"
}

func (e *Engine) backupOne(ctx context.Context, j *store.Job, plan *store.Plan, item *store.JobItem, targets []target, creds fbcred.Credentials, lg *jobLog) error {
	db := item.Database
	if !discovery.IsDatabase(db) || db != filepath.Base(db) {
		return errors.New("not a database file name")
	}
	src := filepath.Join(e.Cfg.DataDir, db)
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("database file not found")
	}
	if err != nil {
		return err
	}
	dir := e.jobStaging(j.ID)
	if err := e.makeStaging(dir); err != nil {
		return fmt.Errorf("staging folder: %w", err)
	}
	if err := e.checkSpace(dir, info.Size()); err != nil {
		e.Sink.Notify(notify.Event{Type: notify.DiskLow, Time: e.Now(), PlanID: j.PlanID, Plan: j.PlanName, JobID: j.ID, Target: dir, Message: db + ": " + err.Error()})
		return err
	}

	all, err := e.Databases()
	if err != nil {
		return err
	}
	base := discovery.BaseName(db, all)
	loc := e.Location(plan)
	stamp := e.freeTimestamp(ctx, targets, base, e.Now().In(loc))
	filename := base + "_" + stamp.Format(TimestampLayout) + ".fbk.gz"
	raw := filepath.Join(dir, strings.TrimSuffix(filename, ".gz"))
	packed := filepath.Join(dir, filename)
	defer os.Remove(raw)
	defer os.Remove(packed)

	lg.Printf("%s: gbak backup started", db)
	start := e.Now()
	exit, err := e.gbak(ctx, lg, "-b", "-user", creds.User, "-password", creds.Password, "-role", creds.Role,
		"-garbage_collect", "-verbose", src, raw)
	item.GbakExit = exit
	if err != nil {
		return fmt.Errorf("gbak failed: %w (see the job log)", err)
	}
	sum, size, err := compress(ctx, raw, packed)
	if err != nil {
		return fmt.Errorf("compress: %w", err)
	}
	os.Remove(raw)
	item.StagingMS = e.Now().Sub(start).Milliseconds()
	item.SHA256, item.Size = sum, size
	lg.Printf("%s: %s (%d bytes, sha256 %s)", db, filename, size, sum)

	meta := dest.Meta{SHA256: sum, Database: db, Plan: j.PlanName, JobID: j.ID}
	for _, t := range targets {
		res := store.DestResult{DestinationID: t.row.ID, Destination: t.row.Name}
		err := t.err
		if err == nil {
			res.Key = ObjectKey(t.row, base, filename)
			err = e.deliver(ctx, t, res.Key, packed, filename, meta, lg)
		}
		if err == nil {
			b := store.Backup{JobID: j.ID, PlanID: j.PlanID, Database: db, DestinationID: t.row.ID,
				Key: res.Key, Size: size, SHA256: sum, CreatedAt: stamp}
			if err = e.Store.AddBackup(&b); err != nil {
				err = fmt.Errorf("catalog: %w", err)
			}
		}
		if err == nil {
			res.OK = true
			lg.Printf("%s: delivered to %s: %s", db, t.row.Name, res.Key)
			if t.plan != nil {
				e.applyRetention(ctx, j, plan, t, db, lg)
			}
		} else {
			res.Error = err.Error()
			lg.Printf("%s: delivery to %s failed: %v", db, t.row.Name, err)
		}
		item.Results = append(item.Results, res)
		if err := e.Store.SaveItem(item); err != nil {
			return err
		}
	}
	return nil
}

// makeStaging creates the job folder. The staging root stays traversable so
// that the Firebird server can reach a verification folder below it.
func (e *Engine) makeStaging(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o711); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o711); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func (e *Engine) checkSpace(dir string, dbSize int64) error {
	free, _, ok := dest.DiskSpace(dir)
	need := int64(float64(dbSize) * e.settingFloat(SetDiskFactor, 1.2))
	if ok && free < need {
		return fmt.Errorf("not enough free space in the staging folder: %s needed, %s free", Bytes(need), Bytes(free))
	}
	return nil
}

// Bytes formats a size for people.
func Bytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// freeTimestamp moves forward second by second until no destination already
// holds an object of that name.
func (e *Engine) freeTimestamp(ctx context.Context, targets []target, base string, t time.Time) time.Time {
	t = t.Truncate(time.Second)
	for i := 0; i < 60; i++ {
		name := base + "_" + t.Format(TimestampLayout) + ".fbk.gz"
		taken := false
		for _, tg := range targets {
			if tg.err != nil {
				continue
			}
			key := ObjectKey(tg.row, base, name)
			used, err := e.Store.HasObject(tg.row.ID, key)
			if err == nil && !used && tg.row.Kind == "local" {
				used, err = tg.d.Exists(ctx, key)
			}
			if err == nil && used {
				taken = true
				break
			}
		}
		if !taken {
			break
		}
		t = t.Add(time.Second)
	}
	return t
}

// gbak runs the tool directly, never through a shell. Output goes to the job
// log. The password is an argument, so the arguments are never logged.
func (e *Engine) gbak(ctx context.Context, lg *jobLog, args ...string) (int, error) {
	cmd := exec.CommandContext(ctx, e.Cfg.GbakPath, args...)
	cmd.Env = toolEnv(os.Environ())
	cmd.Stdout, cmd.Stderr = lg.f, lg.f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	done := make(chan struct{})
	defer close(done)
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		// SIGKILL follows after 10 s, sooner when the server must exit.
		grace := 10 * time.Second
		if errors.Is(context.Cause(ctx), ErrShutdown) {
			grace = 5 * time.Second
		}
		go func() {
			select {
			case <-done:
			case <-time.After(grace):
				syscall.Kill(-pid, syscall.SIGKILL)
			}
		}()
		return syscall.Kill(-pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 15 * time.Second
	err := cmd.Run()
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	if ctx.Err() != nil {
		return code, context.Cause(ctx)
	}
	return code, err
}

// toolEnv keeps this program's own secrets away from the tools it runs.
func toolEnv(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "BACKUP_SECRET_KEY", "BACKUP_UI_PASSWORD", "BACKUP_API_PASSWORD", "BACKUP_API_TOKEN", "BACKUP_PASSWORD":
			return true
		}
		return false
	})
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if c.ctx.Err() != nil {
		return 0, context.Cause(c.ctx)
	}
	return c.r.Read(p)
}

// compress gzips src into dst and returns the digest and size of dst.
func compress(ctx context.Context, src, dst string) (string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer out.Close()
	h := sha256.New()
	zw := gzip.NewWriter(io.MultiWriter(out, h))
	zw.Name = filepath.Base(src)
	if _, err := io.Copy(zw, ctxReader{ctx, in}); err != nil {
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	if err := out.Sync(); err != nil {
		return "", 0, err
	}
	info, err := out.Stat()
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), out.Close()
}

// deliver uploads the file and its .sha256 sibling. S3 uploads are retried.
func (e *Engine) deliver(ctx context.Context, t target, key, file, filename string, meta dest.Meta, lg *jobLog) error {
	sidecar := meta.SHA256 + "  " + filename + "\n"
	for attempt := 0; ; attempt++ {
		err := func() error {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if err := t.d.Put(ctx, key, f, info.Size(), meta); err != nil {
				return err
			}
			if err := t.d.Put(ctx, key+".sha256", strings.NewReader(sidecar), int64(len(sidecar)), dest.Meta{}); err != nil {
				t.d.Delete(context.WithoutCancel(ctx), key)
				return err
			}
			return nil
		}()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if t.row.Kind != "s3" || attempt >= len(e.S3Delays) {
			return err
		}
		lg.Printf("upload to %s failed (%v), retrying in %s", t.row.Name, err, e.S3Delays[attempt])
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(e.S3Delays[attempt]):
		}
	}
}
