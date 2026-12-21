package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/retention"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// handler returns the value to send, or an error.
type handler func(w http.ResponseWriter, r *http.Request) (any, error)

// idHandler also gets the id from the path.
type idHandler func(w http.ResponseWriter, r *http.Request, id int64) (any, error)

// api routes /api/v1. The caller has authenticated the request.
func (s *Server) api() http.Handler {
	mux := http.NewServeMux()
	do := func(pattern string, code int, h handler) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			v, err := h(w, r)
			switch {
			case err != nil:
				s.apiError(w, err)
			case code == http.StatusNoContent:
				w.WriteHeader(code)
			default:
				writeJSON(w, code, v)
			}
		})
	}
	withID := func(pattern string, code int, h idHandler) {
		do(pattern, code, func(w http.ResponseWriter, r *http.Request) (any, error) {
			id, err := pathID(r)
			if err != nil {
				return nil, err
			}
			return h(w, r, id)
		})
	}

	do("GET /databases", 200, func(_ http.ResponseWriter, _ *http.Request) (any, error) { return s.App.DatabaseStatuses() })

	do("GET /plans", 200, func(_ http.ResponseWriter, _ *http.Request) (any, error) { return s.App.Store.Plans() })
	withID("GET /plans/{id}", 200, func(_ http.ResponseWriter, _ *http.Request, id int64) (any, error) { return s.App.Store.Plan(id) })
	do("POST /plans", 201, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.writePlan(w, r, 0) })
	withID("PUT /plans/{id}", 200, func(w http.ResponseWriter, r *http.Request, id int64) (any, error) { return s.writePlan(w, r, id) })
	withID("DELETE /plans/{id}", 204, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) { return nil, s.deletePlan(r, id) })
	withID("POST /plans/{id}/run", 202, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) { return s.runPlan(r, id) })
	withID("POST /plans/{id}/retention-preview", 200, func(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
		var in struct {
			DestinationID int64            `json:"destination_id"`
			Retention     retention.Policy `json:"retention"`
		}
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		rows, err := s.App.PreviewRetention(id, in.DestinationID, in.Retention)
		return map[string]any{"delete_count": len(rows), "backups": rows}, err
	})

	do("POST /backups/run", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Databases    []string `json:"databases"`
			Destinations []int64  `json:"destinations"`
		}
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		return s.runAdHoc(r, in.Databases, in.Destinations)
	})

	do("GET /jobs", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.App.Store.Jobs(store.JobFilter{PlanID: queryInt(r, "plan_id"), Status: r.URL.Query().Get("status"),
			Kind: r.URL.Query().Get("kind"), Limit: int(queryInt(r, "limit"))})
	})
	withID("GET /jobs/{id}", 200, func(_ http.ResponseWriter, _ *http.Request, id int64) (any, error) {
		j, err := s.App.Store.Job(id)
		if err != nil {
			return nil, err
		}
		items, err := s.App.Store.Items(id)
		return struct {
			store.Job
			Items []store.JobItem `json:"items"`
		}{j, items}, err
	})
	mux.HandleFunc("GET /api/v1/jobs/{id}/log", s.jobLog)
	withID("POST /jobs/{id}/cancel", 202, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return map[string]any{"job_id": id}, s.cancelJob(r, id)
	})

	do("GET /backups", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		limit := int(queryInt(r, "limit"))
		if limit <= 0 || limit > 5000 {
			limit = 500
		}
		return s.App.Store.Backups(store.BackupFilter{PlanID: queryInt(r, "plan_id"), Database: r.URL.Query().Get("database"),
			DestinationID: queryInt(r, "destination_id"), Limit: limit})
	})
	mux.HandleFunc("GET /api/v1/backups/{id}/download", s.download)
	withID("PATCH /backups/{id}", 200, func(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
		var in struct {
			KeepForever *bool `json:"keep_forever"`
		}
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		if in.KeepForever == nil {
			return nil, app.ValidationError{Msg: "keep_forever is required"}
		}
		if err := s.keepBackup(r, id, *in.KeepForever); err != nil {
			return nil, err
		}
		return s.App.Store.Backup(id)
	})
	withID("DELETE /backups/{id}", 204, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) { return nil, s.deleteBackup(r, id) })
	withID("POST /backups/{id}/verify", 202, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) { return s.verifyBackup(r, id) })

	do("GET /destinations", 200, func(_ http.ResponseWriter, _ *http.Request) (any, error) {
		rows, err := s.App.Store.Destinations()
		out := make([]destinationView, len(rows))
		for i, d := range rows {
			out[i] = viewDestination(d)
		}
		return out, err
	})
	do("POST /destinations", 201, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.writeDestination(w, r, 0) })
	withID("PUT /destinations/{id}", 200, func(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return s.writeDestination(w, r, id)
	})
	withID("DELETE /destinations/{id}", 204, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return nil, s.deleteDestination(r, id)
	})
	withID("POST /destinations/{id}/test", 200, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return map[string]string{"status": "ok"}, s.testDestination(r, id)
	})

	do("GET /webhooks", 200, func(_ http.ResponseWriter, _ *http.Request) (any, error) {
		rows, err := s.App.Store.Webhooks()
		out := make([]webhookView, len(rows))
		for i, w := range rows {
			out[i] = viewWebhook(w)
		}
		return out, err
	})
	do("POST /webhooks", 201, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.writeWebhook(w, r, 0) })
	withID("PUT /webhooks/{id}", 200, func(w http.ResponseWriter, r *http.Request, id int64) (any, error) { return s.writeWebhook(w, r, id) })
	withID("DELETE /webhooks/{id}", 204, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return nil, s.deleteWebhook(r, id)
	})
	withID("POST /webhooks/{id}/test", 200, func(_ http.ResponseWriter, r *http.Request, id int64) (any, error) {
		return map[string]string{"status": "ok"}, s.App.TestWebhook(r.Context(), id)
	})
	withID("GET /webhooks/{id}/deliveries", 200, func(_ http.ResponseWriter, _ *http.Request, id int64) (any, error) {
		return s.App.Store.Deliveries(id, 100)
	})

	do("GET /settings", 200, func(_ http.ResponseWriter, _ *http.Request) (any, error) { return s.App.Settings(), nil })
	do("PUT /settings", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		in := s.App.Settings()
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		if err := s.saveSettings(r, in); err != nil {
			return nil, err
		}
		return s.App.Settings(), nil
	})

	do("GET /config/export", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		s.audit(r, "config.export", "", "")
		w.Header().Set("Content-Disposition", `attachment; filename="fbbackup-config.json"`)
		return s.App.Export()
	})
	do("POST /config/import", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in app.Export
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		notes, err := s.importConfig(r, in)
		return map[string]any{"notes": notes}, err
	})
	do("POST /import-legacy", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			DestinationID int64 `json:"destination_id"`
			PlanID        int64 `json:"plan_id"`
		}
		if err := decode(w, r, &in); err != nil {
			return nil, err
		}
		if dry, _ := strconv.ParseBool(r.URL.Query().Get("dry_run")); dry {
			loc := s.App.Engine.Location(nil)
			if p, err := s.App.Store.Plan(in.PlanID); err == nil {
				loc = s.App.Engine.Location(&p)
			}
			files, err := s.App.ScanLegacy(r.Context(), in.DestinationID, loc)
			return map[string]any{"files": files}, err
		}
		n, err := s.importLegacy(r, in.DestinationID, in.PlanID)
		return map[string]int{"imported": n}, err
	})

	do("GET /audit", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		limit := int(queryInt(r, "limit"))
		if limit <= 0 || limit > 1000 {
			limit = 100
		}
		return s.App.Store.AuditLog(limit, int(max(queryInt(r, "offset"), 0)))
	})
	return mux
}

type destinationView struct {
	ID        int64            `json:"id"`
	Name      string           `json:"name"`
	Kind      string           `json:"kind"`
	Config    store.DestConfig `json:"config"`
	HasSecret bool             `json:"has_secret"`
}

func viewDestination(d store.Destination) destinationView {
	return destinationView{d.ID, d.Name, d.Kind, d.Config, len(d.Secret) > 0}
}

type webhookView struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	URL       string   `json:"url"`
	Events    []string `json:"events"`
	PlanIDs   []int64  `json:"plan_ids"`
	Language  string   `json:"language"`
	Enabled   bool     `json:"enabled"`
	HasSecret bool     `json:"has_secret"`
}

func viewWebhook(w store.Webhook) webhookView {
	return webhookView{w.ID, w.Name, w.Kind, w.URL, w.Events, w.PlanIDs, w.Language, w.Enabled, len(w.Secret) > 0}
}

func (s *Server) writePlan(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
	plan := app.NewPlan()
	if id > 0 {
		var err error
		if plan, err = s.App.Store.Plan(id); err != nil {
			return nil, err
		}
	}
	// Decode lists from scratch; an omitted list keeps its value.
	databases, destinations := plan.Databases, plan.Destinations
	plan.Databases, plan.Destinations = nil, nil
	if err := decode(w, r, &plan); err != nil {
		return nil, err
	}
	if plan.Databases == nil {
		plan.Databases = databases
	}
	if plan.Destinations == nil {
		plan.Destinations = destinations
	}
	plan.ID = id
	if err := s.savePlan(r, &plan); err != nil {
		return nil, err
	}
	return s.App.Store.Plan(plan.ID)
}

func (s *Server) writeDestination(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
	var in app.DestinationInput
	if err := decode(w, r, &in); err != nil {
		return nil, err
	}
	in.ID = id
	d, err := s.saveDestination(r, in)
	return viewDestination(d), err
}

func (s *Server) writeWebhook(w http.ResponseWriter, r *http.Request, id int64) (any, error) {
	in := app.WebhookInput{Enabled: true}
	if err := decode(w, r, &in); err != nil {
		return nil, err
	}
	in.ID = id
	h, err := s.saveWebhook(r, in)
	return viewWebhook(h), err
}

// The actions below are shared by the API and the UI; each one is audited.

func action(created bool, what string) string {
	if created {
		return what + ".create"
	}
	return what + ".update"
}

func (s *Server) savePlan(r *http.Request, p *store.Plan) error {
	created := p.ID == 0
	if err := s.App.SavePlan(p); err != nil {
		return err
	}
	s.audit(r, action(created, "plan"), p.Name, "")
	return nil
}

func (s *Server) deletePlan(r *http.Request, id int64) error {
	p, err := s.App.Store.Plan(id)
	if err != nil {
		return err
	}
	if err := s.App.Store.DeletePlan(id); err != nil {
		return err
	}
	s.audit(r, "plan.delete", p.Name, "")
	return nil
}

type jobRef struct {
	JobID  int64  `json:"job_id"`
	Status string `json:"status"`
}

func (s *Server) enqueue(r *http.Request, req engine.Request, target string) (jobRef, error) {
	switch {
	case who(r).name == actorCLI:
		req.Trigger = "cli"
	case who(r).session != nil:
		req.Trigger = "manual"
	default:
		req.Trigger = "api"
	}
	j, err := s.App.Engine.Enqueue(req)
	if err != nil {
		return jobRef{}, err
	}
	s.audit(r, "job.run", target, fmt.Sprintf("job %d (%s)", j.ID, j.Kind))
	return jobRef{j.ID, j.Status}, nil
}

func (s *Server) runPlan(r *http.Request, id int64) (jobRef, error) {
	p, err := s.App.Store.Plan(id)
	if err != nil {
		return jobRef{}, err
	}
	return s.enqueue(r, engine.Request{PlanID: id}, p.Name)
}

func (s *Server) runAdHoc(r *http.Request, databases []string, destinations []int64) (jobRef, error) {
	if err := s.App.CheckAdHoc(databases, destinations); err != nil {
		return jobRef{}, err
	}
	return s.enqueue(r, engine.Request{Databases: databases, Destinations: destinations}, strings.Join(databases, ", "))
}

func (s *Server) verifyBackup(r *http.Request, id int64) (jobRef, error) {
	req, err := s.App.VerifyRequest(id)
	if err != nil {
		return jobRef{}, err
	}
	return s.enqueue(r, req, fmt.Sprintf("backup %d", id))
}

func (s *Server) cancelJob(r *http.Request, id int64) error {
	if _, err := s.App.Store.Job(id); err != nil {
		return err
	}
	if err := s.App.Engine.Cancel(id); err != nil {
		return app.ValidationError{Msg: err.Error()}
	}
	s.audit(r, "job.cancel", strconv.FormatInt(id, 10), "")
	return nil
}

func (s *Server) keepBackup(r *http.Request, id int64, keep bool) error {
	if err := s.App.Store.SetKeepForever(id, keep); err != nil {
		return err
	}
	s.audit(r, "backup.keep_forever", strconv.FormatInt(id, 10), strconv.FormatBool(keep))
	return nil
}

func (s *Server) deleteBackup(r *http.Request, id int64) error {
	b, err := s.App.DeleteBackup(r.Context(), id)
	if err != nil {
		return err
	}
	s.audit(r, "backup.delete", b.Key, "")
	return nil
}

func (s *Server) saveDestination(r *http.Request, in app.DestinationInput) (store.Destination, error) {
	d, err := s.App.SaveDestination(r.Context(), in)
	if err != nil {
		return d, err
	}
	s.audit(r, action(in.ID == 0, "destination"), d.Name, "")
	return d, nil
}

func (s *Server) testDestination(r *http.Request, id int64) error {
	d, err := s.App.Store.Destination(id)
	if err != nil {
		return err
	}
	return s.App.TestDestination(r.Context(), app.DestinationInput{ID: d.ID, Name: d.Name, Kind: d.Kind, Config: d.Config})
}

func (s *Server) deleteDestination(r *http.Request, id int64) error {
	d, err := s.App.Store.Destination(id)
	if err != nil {
		return err
	}
	if err := s.App.DeleteDestination(id); err != nil {
		return err
	}
	s.audit(r, "destination.delete", d.Name, "")
	return nil
}

func (s *Server) saveWebhook(r *http.Request, in app.WebhookInput) (store.Webhook, error) {
	h, err := s.App.SaveWebhook(in)
	if err != nil {
		return h, err
	}
	s.audit(r, action(in.ID == 0, "webhook"), h.Name, "")
	return h, nil
}

func (s *Server) deleteWebhook(r *http.Request, id int64) error {
	h, err := s.App.Store.Webhook(id)
	if err != nil {
		return err
	}
	if err := s.App.Store.DeleteWebhook(id); err != nil {
		return err
	}
	s.audit(r, "webhook.delete", h.Name, "")
	return nil
}

func (s *Server) saveSettings(r *http.Request, in app.Settings) error {
	if err := s.App.SaveSettings(in); err != nil {
		return err
	}
	s.audit(r, "settings.update", "", "")
	return nil
}

func (s *Server) importConfig(r *http.Request, in app.Export) ([]string, error) {
	notes, err := s.App.Import(r.Context(), in)
	if err != nil {
		return notes, err
	}
	s.audit(r, "config.import", "", strings.Join(notes, "; "))
	return notes, nil
}

func (s *Server) importLegacy(r *http.Request, destID, planID int64) (int, error) {
	n, err := s.App.ImportLegacy(r.Context(), destID, planID)
	if n > 0 {
		s.audit(r, "legacy.import", strconv.FormatInt(destID, 10), fmt.Sprintf("%d files into plan %d", n, planID))
	}
	return n, err
}
