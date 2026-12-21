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
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/fadlee/firebird25-autobackup/internal/fbcred"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// NewestBackups picks, for each database of a plan, one copy of its newest
// backup.
func (e *Engine) NewestBackups(plan store.Plan) ([]int64, error) {
	databases, err := e.PlanDatabases(plan)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, db := range databases {
		rows, err := e.Store.Backups(store.BackupFilter{PlanID: plan.ID, Database: db, Limit: 1})
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			ids = append(ids, rows[0].ID)
		}
	}
	return ids, nil
}

// verifyAfter queues the verification of what a job just delivered.
func (e *Engine) verifyAfter(j store.Job, lg *jobLog) {
	rows, err := e.Store.Backups(store.BackupFilter{JobID: j.ID})
	if err != nil {
		lg.Printf("cannot queue verification: %v", err)
		return
	}
	seen := map[string]bool{}
	var ids []int64
	for _, b := range rows {
		if !seen[b.Database] {
			seen[b.Database] = true
			ids = append(ids, b.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if _, err := e.Enqueue(Request{Kind: store.KindVerify, Trigger: j.Trigger, PlanID: j.PlanID, Backups: ids}); err != nil {
		lg.Printf("cannot queue verification: %v", err)
	}
}

// copies returns b and the other copies of the same file, local ones first.
func (e *Engine) copies(b store.Backup) ([]store.Backup, error) {
	list := []store.Backup{b}
	if b.JobID > 0 {
		rows, err := e.Store.Backups(store.BackupFilter{JobID: b.JobID, Database: b.Database})
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.ID != b.ID && r.SHA256 == b.SHA256 {
				list = append(list, r)
			}
		}
	}
	var local, remote []store.Backup
	for _, c := range list {
		if d, err := e.Store.Destination(c.DestinationID); err == nil && d.Kind == "local" {
			local = append(local, c)
		} else {
			remote = append(remote, c)
		}
	}
	return append(local, remote...), nil
}

func (e *Engine) runVerify(ctx context.Context, j *store.Job, plan *store.Plan, lg *jobLog) (string, string) {
	creds, credErr := e.Credentials()
	var ok, failed int
	var failures []notify.Database
	for _, id := range j.Request.Backups {
		if ctx.Err() != nil {
			break
		}
		b, err := e.Store.Backup(id)
		if err != nil || !b.DeletedAt.IsZero() {
			lg.Printf("backup %d no longer exists, not verified", id)
			continue
		}
		item := &store.JobItem{JobID: j.ID, Database: b.Database, Status: store.Running, Size: b.Size, SHA256: b.SHA256}
		if err := e.Store.SaveItem(item); err != nil {
			return store.Failed, err.Error()
		}
		err = credErr
		if err == nil {
			err = e.verifyOne(ctx, j, item, b, creds, lg)
		}
		switch {
		case ctx.Err() != nil:
			item.Status, item.Error = store.Cancelled, context.Cause(ctx).Error()
		case err != nil:
			item.Status, item.Error = store.Failed, err.Error()
			failed++
			failures = append(failures, notify.Database{Name: b.Database, Status: store.Failed, Error: err.Error()})
			lg.Printf("%s: verification failed: %v", b.Database, err)
			if serr := e.Store.SetVerified(b, "failed", err.Error()); serr != nil {
				return store.Failed, serr.Error()
			}
		default:
			item.Status = store.Succeeded
			ok++
			lg.Printf("%s: %s restores correctly", b.Database, filepath.Base(b.Key))
			if serr := e.Store.SetVerified(b, "ok", ""); serr != nil {
				return store.Failed, serr.Error()
			}
		}
		if err := e.Store.SaveItem(item); err != nil {
			return store.Failed, err.Error()
		}
	}
	if len(failures) > 0 {
		e.Sink.Notify(notify.Event{Type: notify.VerifyFailed, Time: e.Now(), PlanID: j.PlanID, Plan: j.PlanName, JobID: j.ID, Databases: failures})
	}
	switch {
	case failed == 0 && ok > 0:
		return store.Succeeded, ""
	case failed > 0 && ok > 0:
		return store.Partial, fmt.Sprintf("%d of %d verifications failed", failed, failed+ok)
	case failed > 0:
		return store.Failed, "verification failed"
	}
	return store.Failed, "nothing to verify"
}

func (e *Engine) verifyOne(ctx context.Context, j *store.Job, item *store.JobItem, b store.Backup, creds fbcred.Credentials, lg *jobLog) error {
	dir := filepath.Join(e.jobStaging(j.ID), fmt.Sprintf("verify-%d", b.ID))
	if err := e.makeStaging(e.jobStaging(j.ID)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// gbak -c creates the database through the server, which runs as "firebird".
	if u, err := user.Lookup("firebird"); err == nil && os.Geteuid() == 0 {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		if err := os.Chown(dir, uid, gid); err != nil {
			return err
		}
	}
	if info, err := os.Stat(filepath.Join(e.Cfg.DataDir, b.Database)); err == nil {
		if err := e.checkSpace(dir, info.Size()); err != nil {
			return err
		}
	}
	fbk := filepath.Join(dir, fmt.Sprintf("verify_%d.fbk", b.ID))
	fdb := filepath.Join(dir, fmt.Sprintf("verify_%d.fdb", b.ID))
	candidates, err := e.copies(b)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if err = e.fetch(ctx, c, fbk); err == nil {
			break
		}
		lg.Printf("%s: cannot read %s: %v", b.Database, c.Key, err)
	}
	if err != nil {
		return err
	}
	lg.Printf("%s: restoring %s for verification", b.Database, filepath.Base(b.Key))
	exit, err := e.gbak(ctx, lg, "-c", "-user", creds.User, "-password", creds.Password, fbk, fdb)
	item.GbakExit = exit
	if err != nil {
		return fmt.Errorf("gbak restore failed: %w (see the job log)", err)
	}
	return nil
}

// fetch downloads and unpacks a backup, checking its digest.
func (e *Engine) fetch(ctx context.Context, b store.Backup, out string) error {
	row, err := e.Store.Destination(b.DestinationID)
	if err != nil {
		return err
	}
	d, err := e.OpenDestination(row)
	if err != nil {
		return err
	}
	in, err := d.Open(ctx, b.Key)
	if err != nil {
		return err
	}
	defer in.Close()
	h := sha256.New()
	tee := io.TeeReader(ctxReader{ctx, in}, h)
	zr, err := gzip.NewReader(tee)
	if err != nil {
		return fmt.Errorf("not a gzip file: %w", err)
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, zr); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return err
	}
	if b.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		return errors.New("checksum differs from the catalog: the stored file is damaged")
	}
	return f.Close()
}
