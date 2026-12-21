package app

import (
	"errors"
	"path/filepath"

	"github.com/fadlee/firebird25-autobackup/internal/discovery"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// CheckAdHoc validates an ad hoc backup request.
func (a *App) CheckAdHoc(databases []string, destinations []int64) error {
	if len(databases) == 0 || len(destinations) == 0 {
		return invalid("choose at least one database and one destination")
	}
	for _, db := range databases {
		if db != filepath.Base(db) || !discovery.IsDatabase(db) {
			return invalid("%q is not a database file name (*.fdb or *.BJDB)", db)
		}
	}
	for _, id := range destinations {
		d, err := a.Store.Destination(id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !d.DeletedAt.IsZero()) {
			return invalid("destination %d does not exist", id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// VerifyRequest is the job that verifies one backup.
func (a *App) VerifyRequest(backupID int64) (engine.Request, error) {
	b, err := a.Store.Backup(backupID)
	if err != nil {
		return engine.Request{}, err
	}
	if !b.DeletedAt.IsZero() {
		return engine.Request{}, store.ErrNotFound
	}
	req := engine.Request{Kind: store.KindVerify, Backups: []int64{b.ID}}
	// The plan of an old backup may be gone.
	if b.PlanID > 0 {
		if _, err := a.Store.Plan(b.PlanID); err == nil {
			req.PlanID = b.PlanID
		} else if !errors.Is(err, store.ErrNotFound) {
			return req, err
		}
	}
	return req, nil
}
