package engine

import (
	"context"
	"fmt"

	"github.com/fadlee/firebird25-autobackup/internal/dest"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Expired returns the backups of one database that the policy would delete for
// a plan at a destination.
func (e *Engine) Expired(plan store.Plan, destID int64, database string, p retention.Policy) ([]store.Backup, error) {
	rows, err := e.Store.Backups(store.BackupFilter{PlanID: plan.ID, Database: database, DestinationID: destID})
	if err != nil {
		return nil, err
	}
	items := make([]retention.Item, len(rows))
	byID := map[int64]store.Backup{}
	for i, b := range rows {
		items[i] = retention.Item{ID: b.ID, Time: b.CreatedAt, KeepForever: b.KeepForever}
		byID[b.ID] = b
	}
	_, del := retention.Apply(items, p, e.Location(&plan), e.Now())
	out := make([]store.Backup, len(del))
	for i, d := range del {
		out[i] = byID[d.ID]
	}
	return out, nil
}

// RemoveBackup deletes the object and its checksum file, then marks the
// catalog row. The row stays when the destination cannot delete.
func (e *Engine) RemoveBackup(ctx context.Context, d dest.Destination, b store.Backup) error {
	if err := d.Delete(ctx, b.Key); err != nil {
		return err
	}
	if err := d.Delete(ctx, b.Key+".sha256"); err != nil {
		return err
	}
	return e.Store.MarkDeleted(b.ID)
}

// applyRetention runs only right after a successful delivery to t.
func (e *Engine) applyRetention(ctx context.Context, j *store.Job, plan *store.Plan, t target, database string, lg *jobLog) {
	expired, err := e.Expired(*plan, t.row.ID, database, t.plan.Retention)
	if err != nil {
		lg.Printf("retention: %v", err)
		return
	}
	var deleted int
	var freed int64
	for _, b := range expired {
		if ctx.Err() != nil {
			break
		}
		if err := e.RemoveBackup(ctx, t.d, b); err != nil {
			lg.Printf("retention: cannot delete %s from %s: %v", b.Key, t.row.Name, err)
			continue
		}
		lg.Printf("retention: deleted %s from %s", b.Key, t.row.Name)
		deleted++
		freed += b.Size
	}
	if deleted > 0 {
		e.Sink.Notify(notify.Event{Type: notify.RetentionDeleted, Time: e.Now(), PlanID: j.PlanID, Plan: j.PlanName, JobID: j.ID,
			Databases: []notify.Database{{Name: database, Status: "deleted"}},
			Target:    t.row.Name,
			Message:   fmt.Sprintf("%d old backups (%s) deleted from %s", deleted, Bytes(freed), t.row.Name)})
	}
}
