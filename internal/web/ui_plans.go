package web

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/schedule"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// databaseChoice is a checkbox of the plan form.
type databaseChoice struct {
	Name    string
	Checked bool
	Missing bool
}

type destinationChoice struct {
	store.Destination
	Checked   bool
	Retention retention.Policy
}

type preview struct {
	Destination string
	Backups     []store.Backup
}

type planForm struct {
	Plan         store.Plan
	All          bool
	Databases    []databaseChoice
	Destinations []destinationChoice
	Presets      []struct{ Label, Cron string }
	// Confirm lists what a changed retention would delete, before saving.
	Confirm []preview
}

var cronPresets = []struct{ Label, Cron string }{
	{"Every day at 02:00", "0 2 * * *"},
	{"Every 6 hours", "0 */6 * * *"},
	{"Every hour", "0 * * * *"},
	{"Twice a day (01:00, 13:00)", "0 1,13 * * *"},
	{"Sundays at 03:00", "0 3 * * 0"},
}

func (s *Server) planForm(plan store.Plan) (planForm, error) {
	f := planForm{Plan: plan, All: plan.All(), Presets: cronPresets}
	present, err := s.App.Engine.Databases()
	if err != nil {
		return f, err
	}
	seen := map[string]bool{}
	for _, d := range present {
		seen[d.Name] = true
		f.Databases = append(f.Databases, databaseChoice{Name: d.Name, Checked: slices.Contains(plan.Databases, d.Name)})
	}
	for _, n := range plan.Databases {
		if n != "*" && !seen[n] {
			f.Databases = append(f.Databases, databaseChoice{Name: n, Checked: true, Missing: true})
		}
	}
	dests, err := s.App.Store.Destinations()
	if err != nil {
		return f, err
	}
	for _, d := range dests {
		c := destinationChoice{Destination: d, Retention: retention.Default()}
		for _, pd := range plan.Destinations {
			if pd.DestinationID == d.ID {
				c.Checked, c.Retention = true, pd.Retention
			}
		}
		// Switching the rule in the form must not start from all zeros. Only
		// the fields of the chosen mode are read back.
		if d := retention.Default(); c.Retention.Mode == "simple" {
			c.Retention.KeepAllDays, c.Retention.Daily, c.Retention.Weekly, c.Retention.Monthly = d.KeepAllDays, d.Daily, d.Weekly, d.Monthly
		} else {
			c.Retention.Days = 7
		}
		f.Destinations = append(f.Destinations, c)
	}
	return f, nil
}

// planFromForm reads the form over the stored plan (or the defaults).
func (s *Server) planFromForm(r *http.Request, id int64) (store.Plan, error) {
	p := app.NewPlan()
	if id > 0 {
		var err error
		if p, err = s.App.Store.Plan(id); err != nil {
			return p, err
		}
	}
	_ = r.ParseForm()
	p.Name = r.PostFormValue("name")
	p.Enabled = r.PostFormValue("enabled") != ""
	p.Databases = formList(r, "databases")
	if r.PostFormValue("dbmode") == "all" {
		p.Databases = []string{"*"}
	}
	p.Cron = strings.TrimSpace(r.PostFormValue("cron"))
	p.Timezone = strings.TrimSpace(r.PostFormValue("timezone"))
	p.VerifyMode = r.PostFormValue("verify_mode")
	p.VerifyCron = strings.TrimSpace(r.PostFormValue("verify_cron"))
	var firstErr error
	number := func(name string) int {
		n, err := formInt(r, name)
		if err != nil && firstErr == nil {
			firstErr = app.ValidationError{Msg: err.Error()}
		}
		return n
	}
	p.CatchupHours = number("catchup_hours")
	p.TimeoutMinutes = number("timeout_minutes")
	p.StaleHours = number("stale_hours")
	p.Destinations = nil
	for _, d := range formIDs(r, "dest") {
		x := "_" + strconv.FormatInt(d, 10)
		policy := retention.Policy{Mode: r.PostFormValue("mode" + x), KeepLast: number("keep_last" + x)}
		if policy.Mode == "simple" {
			policy.Days = number("days" + x)
		} else {
			policy.KeepAllDays, policy.Daily = number("keep_all_days"+x), number("daily"+x)
			policy.Weekly, policy.Monthly = number("weekly"+x), number("monthly"+x)
		}
		p.Destinations = append(p.Destinations, store.PlanDestination{DestinationID: d, Retention: policy})
	}
	return p, firstErr
}

// previews lists what the next run would delete. With changedOnly, only
// destinations whose rule differs from old are considered.
func (s *Server) previews(plan store.Plan, old []store.PlanDestination, changedOnly bool) ([]preview, error) {
	var out []preview
	for _, d := range plan.Destinations {
		if changedOnly && slices.Contains(old, d) {
			continue
		}
		rows, err := s.App.PreviewFor(plan, d.DestinationID, d.Retention)
		if err != nil {
			return nil, err
		}
		row, err := s.App.Store.Destination(d.DestinationID)
		if err != nil {
			return nil, err
		}
		out = append(out, preview{row.Name, rows})
	}
	return out, nil
}

func (s *Server) showPlanForm(w http.ResponseWriter, r *http.Request, f planForm, err error) {
	title := "New plan"
	if f.Plan.ID > 0 {
		title = "Plan " + f.Plan.Name
	}
	p := s.newPage(r, "plans", title, f)
	if err != nil {
		p.Error = s.message(err)
	}
	s.show(w, r, "plan", p)
}

func (s *Server) uiPlans(handle handleFunc, withID handleIDFunc) {
	handle("GET /plans", func(w http.ResponseWriter, r *http.Request) {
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
		names := map[int64]string{}
		for _, d := range dests {
			names[d.ID] = d.Name
		}
		type row struct {
			store.Plan
			Next    time.Time
			Loc     *time.Location
			Targets []string
		}
		var rows []row
		for _, p := range plans {
			x := row{Plan: p, Loc: s.App.Engine.Location(&p)}
			if sched, err := schedule.Parse(p.Cron, x.Loc); err == nil && p.Enabled {
				x.Next = sched.Next(s.App.Engine.Now())
			}
			for _, d := range p.Destinations {
				x.Targets = append(x.Targets, names[d.DestinationID])
			}
			rows = append(rows, x)
		}
		s.show(w, r, "plans", s.newPage(r, "plans", "Plans", rows))
	})

	handle("GET /plans/new", func(w http.ResponseWriter, r *http.Request) {
		plan := app.NewPlan()
		if dests, err := s.App.Store.Destinations(); err == nil && len(dests) > 0 {
			plan.Destinations = []store.PlanDestination{{DestinationID: dests[0].ID, Retention: retention.Default()}}
		}
		f, err := s.planForm(plan)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.showPlanForm(w, r, f, nil)
	})
	withID("GET /plans/{id}", func(w http.ResponseWriter, r *http.Request, id int64) {
		plan, err := s.App.Store.Plan(id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		f, err := s.planForm(plan)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.showPlanForm(w, r, f, nil)
	})

	save := func(w http.ResponseWriter, r *http.Request, id int64) {
		plan, err := s.planFromForm(r, id)
		var confirm []preview
		if err == nil && id > 0 && r.PostFormValue("confirmed") == "" {
			// Show what a changed retention would delete before saving it.
			var old store.Plan
			if old, err = s.App.Store.Plan(id); err == nil {
				confirm, err = s.previews(plan, old.Destinations, true)
				confirm = slices.DeleteFunc(confirm, func(p preview) bool { return len(p.Backups) == 0 })
			}
		}
		if err == nil && len(confirm) == 0 {
			err = s.savePlan(r, &plan)
			if err == nil {
				s.done(w, r, "/plans", nil, fmt.Sprintf("Plan %s saved.", plan.Name))
				return
			}
		}
		plan.ID = id
		f, ferr := s.planForm(plan)
		if ferr != nil {
			s.fail(w, r, ferr)
			return
		}
		f.Confirm = confirm
		s.showPlanForm(w, r, f, err)
	}
	handle("POST /plans/new", func(w http.ResponseWriter, r *http.Request) { save(w, r, 0) })
	withID("POST /plans/{id}", save)

	withID("POST /plans/{id}/preview", func(w http.ResponseWriter, r *http.Request, id int64) {
		plan, err := s.planFromForm(r, id)
		var list []preview
		if err == nil {
			list, err = s.previews(plan, nil, false)
		}
		p := s.newPage(r, "", "", list)
		if err != nil {
			p.Error = s.message(err)
		}
		s.render(w, 200, "plan", "preview", p)
	})
	withID("POST /plans/{id}/run", func(w http.ResponseWriter, r *http.Request, id int64) {
		ref, err := s.runPlan(r, id)
		if err != nil {
			s.done(w, r, "/plans", err, "")
			return
		}
		note := "Run queued."
		if ref.Status == store.Skipped {
			note = "This plan is already queued or running."
		}
		s.done(w, r, "/jobs/"+strconv.FormatInt(ref.JobID, 10), nil, note)
	})
	withID("POST /plans/{id}/delete", func(w http.ResponseWriter, r *http.Request, id int64) {
		plan, err := s.App.Store.Plan(id)
		if err == nil && r.PostFormValue("confirm") != plan.Name {
			err = app.ValidationError{Msg: "type the plan name to delete it"}
		}
		if err == nil {
			err = s.deletePlan(r, id)
		}
		s.done(w, r, "/plans", err, "Plan deleted. Its backups stay in the catalog.")
	})

	// The next five fire times of the expression being typed.
	handle("GET /ui/cron", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		loc := s.App.Engine.Location(&store.Plan{Timezone: strings.TrimSpace(q.Get("timezone"))})
		var times []string
		var err error
		if tz := strings.TrimSpace(q.Get("timezone")); tz != "" {
			_, err = time.LoadLocation(tz)
		}
		if err == nil {
			expr := q.Get("cron")
			if q.Get("cron") == "" {
				expr = q.Get("verify_cron")
			}
			if sched, perr := schedule.Parse(expr, loc); perr != nil {
				err = perr
			} else {
				for _, t := range schedule.NextN(sched, s.App.Engine.Now(), 5) {
					times = append(times, t.In(loc).Format("Mon 2006-01-02 15:04 MST"))
				}
			}
		}
		p := s.newPage(r, "", "", times)
		if err != nil {
			p.Error = err.Error()
		}
		s.render(w, 200, "plan", "cron", p)
	})
}
