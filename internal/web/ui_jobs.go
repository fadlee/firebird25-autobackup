package web

import (
	"net/http"
	"os"
	"strconv"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

func (s *Server) uiJobs(handle handleFunc, withID handleIDFunc) {
	handle("GET /jobs", func(w http.ResponseWriter, r *http.Request) {
		f := store.JobFilter{PlanID: queryInt(r, "plan"), Status: r.URL.Query().Get("status"), Kind: r.URL.Query().Get("kind"), Limit: 200}
		jobs, err := s.App.Store.Jobs(f)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		plans, err := s.App.Store.Plans()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.show(w, r, "jobs", s.newPage(r, "jobs", "Jobs", struct {
			Jobs     []store.Job
			Plans    []store.Plan
			Filter   store.JobFilter
			Statuses []string
		}{jobs, plans, f, []string{store.Queued, store.Running, store.Succeeded, store.Partial, store.Failed, store.Skipped, store.Cancelled, store.Timeout}}))
	})

	withID("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request, id int64) {
		j, err := s.App.Store.Job(id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		items, err := s.App.Store.Items(id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		var log string
		live := !store.Finished(j.Status)
		if !live && j.LogPath != "" {
			// The page shows the end of long logs; the API has all of it.
			if b, err := os.ReadFile(j.LogPath); err == nil {
				const limit = 200 << 10
				if len(b) > limit {
					b = b[len(b)-limit:]
				}
				log = string(b)
			}
		}
		s.show(w, r, "job", s.newPage(r, "jobs", "Job "+strconv.FormatInt(id, 10), struct {
			Job   store.Job
			Items []store.JobItem
			Log   string
			Live  bool
		}{j, items, log, live}))
	})
	withID("POST /jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request, id int64) {
		s.done(w, r, "/jobs/"+strconv.FormatInt(id, 10), s.cancelJob(r, id), "Cancel requested.")
	})
}

type backupRow struct {
	store.Backup
	Destination string
	Gone        bool // the destination was deleted
	Plan        string
	Restore     string
}

func (s *Server) uiBackups(handle handleFunc, withID handleIDFunc) {
	handle("GET /backups", func(w http.ResponseWriter, r *http.Request) {
		const limit = 500
		f := store.BackupFilter{Database: r.URL.Query().Get("database"), PlanID: queryInt(r, "plan"), DestinationID: queryInt(r, "destination"), Limit: limit}
		backups, err := s.App.Store.Backups(f)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		plans, err := s.App.Store.Plans()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		dests, err := s.App.Store.Destinations()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		all, err := s.App.DatabaseStatuses()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		planName := map[int64]string{}
		for _, p := range plans {
			planName[p.ID] = p.Name
		}
		cache := map[int64]store.Destination{}
		rows := make([]backupRow, 0, len(backups))
		for _, b := range backups {
			d, ok := cache[b.DestinationID]
			if !ok {
				if d, err = s.App.Store.Destination(b.DestinationID); err != nil {
					s.fail(w, r, err)
					return
				}
				cache[b.DestinationID] = d
			}
			rows = append(rows, backupRow{Backup: b, Destination: d.Name, Gone: !d.DeletedAt.IsZero(), Plan: planName[b.PlanID], Restore: s.App.RestoreCommand(b)})
		}
		s.show(w, r, "backups", s.newPage(r, "backups", "Backups", struct {
			Rows         []backupRow
			Plans        []store.Plan
			Destinations []store.Destination
			Databases    []app.DatabaseStatus
			Filter       store.BackupFilter
			Truncated    bool
		}{rows, plans, dests, all, f, len(rows) == limit}))
	})

	// back returns to the list with the filter the form was sent from.
	back := func(r *http.Request) string {
		if q := r.PostFormValue("back"); q != "" {
			return "/backups?" + q
		}
		return "/backups"
	}
	withID("POST /backups/{id}/keep", func(w http.ResponseWriter, r *http.Request, id int64) {
		s.done(w, r, back(r), s.keepBackup(r, id, r.PostFormValue("keep") == "1"), "Saved.")
	})
	withID("POST /backups/{id}/verify", func(w http.ResponseWriter, r *http.Request, id int64) {
		ref, err := s.verifyBackup(r, id)
		if err != nil {
			s.done(w, r, back(r), err, "")
			return
		}
		s.done(w, r, "/jobs/"+strconv.FormatInt(ref.JobID, 10), nil, "Verification queued.")
	})
	withID("POST /backups/{id}/delete", func(w http.ResponseWriter, r *http.Request, id int64) {
		b, err := s.App.Store.Backup(id)
		if err == nil && r.PostFormValue("confirm") != b.Database {
			err = app.ValidationError{Msg: "type the database name to delete this backup"}
		}
		if err == nil {
			err = s.deleteBackup(r, id)
		}
		s.done(w, r, back(r), err, "Backup deleted.")
	})
}
