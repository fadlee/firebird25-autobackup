package web

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

type queueData struct {
	Running []store.Job
	Queued  []store.Job
	Recent  []store.Job
}

func (s *Server) queue() (queueData, error) {
	var d queueData
	var err error
	if d.Running, err = s.App.Store.Jobs(store.JobFilter{Status: store.Running}); err != nil {
		return d, err
	}
	if d.Queued, err = s.App.Store.Jobs(store.JobFilter{Status: store.Queued}); err != nil {
		return d, err
	}
	slices.Reverse(d.Queued)
	d.Recent, err = s.App.Store.Jobs(store.JobFilter{Limit: 8})
	return d, err
}

func (s *Server) queueFragment(w http.ResponseWriter, r *http.Request) {
	q, err := s.queue()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, 200, "dashboard", "queue", s.newPage(r, "", "", struct{ Queue queueData }{q}))
}

type nextRun struct {
	Plan store.Plan
	At   time.Time
	Loc  *time.Location
}

type alertView struct {
	Event, Plan, Target string
	At                  time.Time
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	q, err := s.queue()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	databases, err := s.App.DatabaseStatuses()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	plans, err := s.App.Store.Plans()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var next []nextRun
	for _, p := range plans {
		if !p.Enabled {
			continue
		}
		loc := s.App.Engine.Location(&p)
		if sched, err := schedule.Parse(p.Cron, loc); err == nil {
			next = append(next, nextRun{p, sched.Next(s.App.Engine.Now()), loc})
		}
	}
	slices.SortFunc(next, func(a, b nextRun) int { return a.At.Compare(b.At) })

	rows, err := s.App.Store.RecentAlerts(notify.SentPrefix, 10)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var alerts []alertView
	for _, a := range rows {
		// sent|event|planID|target
		parts := strings.SplitN(a.Key, "|", 4)
		if len(parts) == 4 {
			if _, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
				alerts = append(alerts, alertView{Event: parts[1], Plan: a.Plan, Target: parts[3], At: a.At})
			}
		}
	}
	legacy, legacyDest := s.App.PendingLegacy(r.Context())
	s.show(w, r, "dashboard", s.newPage(r, "dashboard", "Dashboard", struct {
		Queue      queueData
		Databases  []app.DatabaseStatus
		Next       []nextRun
		Alerts     []alertView
		Disks      []engine.Disk
		Legacy     int
		LegacyDest int64
	}{q, databases, next, alerts, s.App.Engine.Disks(), legacy, legacyDest}))
}

func (s *Server) uiDatabases(handle handleFunc) {
	handle("GET /databases", func(w http.ResponseWriter, r *http.Request) {
		databases, err := s.App.DatabaseStatuses()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		dests, err := s.App.Store.Destinations()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.show(w, r, "databases", s.newPage(r, "databases", "Databases", struct {
			Databases    []app.DatabaseStatus
			Destinations []store.Destination
			Folder       string
		}{databases, dests, s.App.Engine.Cfg.DataDir}))
	})
	handle("POST /databases/backup", func(w http.ResponseWriter, r *http.Request) {
		ref, err := s.runAdHoc(r, formList(r, "db"), formIDs(r, "dest"))
		if err != nil {
			s.done(w, r, "/databases", err, "")
			return
		}
		s.done(w, r, "/jobs/"+strconv.FormatInt(ref.JobID, 10), nil, "Backup queued.")
	})
}

func (s *Server) auditPage(w http.ResponseWriter, r *http.Request) {
	const size = 100
	n := int(max(queryInt(r, "page"), 0))
	rows, err := s.App.Store.AuditLog(size+1, n*size)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	more := len(rows) > size
	if more {
		rows = rows[:size]
	}
	s.show(w, r, "audit", s.newPage(r, "audit", "Audit log", struct {
		Entries    []store.AuditEntry
		Page       int
		Prev, Next int
		More       bool
	}{rows, n, n - 1, n + 1, more}))
}
