package app

import (
	"slices"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// LastBackup is the latest success of a database at one destination.
type LastBackup struct {
	Destination string    `json:"destination"`
	Time        time.Time `json:"time"`
}

// DatabaseStatus is a discovered database with its protection state.
type DatabaseStatus struct {
	Name    string       `json:"name"`
	Size    int64        `json:"size"`
	ModTime time.Time    `json:"mod_time"`
	Plans   []string     `json:"plans"`
	Last    []LastBackup `json:"last_backups"`
	Stale   bool         `json:"stale"`
}

// DatabaseStatuses scans the data folder.
func (a *App) DatabaseStatuses() ([]DatabaseStatus, error) {
	dbs, err := a.Engine.Databases()
	if err != nil {
		return nil, err
	}
	plans, err := a.Store.Plans()
	if err != nil {
		return nil, err
	}
	dests, err := a.Store.Destinations()
	if err != nil {
		return nil, err
	}
	out := []DatabaseStatus{}
	for _, db := range dbs {
		s := DatabaseStatus{Name: db.Name, Size: db.Size, ModTime: db.ModTime, Plans: []string{}, Last: []LastBackup{}}
		for _, p := range plans {
			if !p.All() && !slices.Contains(p.Databases, db.Name) {
				continue
			}
			s.Plans = append(s.Plans, p.Name)
			if p.Enabled {
				if _, stale := a.Engine.Stale(p, db.Name); stale {
					s.Stale = true
				}
			}
		}
		for _, d := range dests {
			rows, err := a.Store.Backups(store.BackupFilter{Database: db.Name, DestinationID: d.ID, Limit: 1})
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				s.Last = append(s.Last, LastBackup{Destination: d.Name, Time: rows[0].CreatedAt})
			}
		}
		out = append(out, s)
	}
	return out, nil
}
