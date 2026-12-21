package web

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

type destinationRow struct {
	store.Destination
	Count int
	Size  int64
	Plans []string
}

type destinationForm struct {
	ID        int64
	Name      string
	Kind      string
	Config    store.DestConfig
	HasSecret bool
	KeyReady  bool
	Plans     []string
}

func destinationFromForm(r *http.Request, id int64) app.DestinationInput {
	v := r.PostFormValue
	return app.DestinationInput{ID: id, Name: v("name"), Kind: v("kind"), AccessKey: v("access_key"), SecretKey: v("secret_key"),
		Config: store.DestConfig{Path: v("path"), Endpoint: v("endpoint"), Region: v("region"), Bucket: v("bucket"),
			Prefix: v("prefix"), PathStyle: v("path_style") != "", TLS: v("tls") != ""}}
}

func (s *Server) showDestination(w http.ResponseWriter, r *http.Request, f destinationForm, err error) {
	f.KeyReady = s.App.Engine.Box.Ready()
	title := "New destination"
	if f.ID > 0 {
		title = "Destination " + f.Name
		f.Plans, _ = s.App.Store.DestinationPlans(f.ID)
	}
	p := s.newPage(r, "destinations", title, f)
	if err != nil {
		p.Error = s.message(err)
	}
	s.show(w, r, "destination", p)
}

func (s *Server) uiDestinations(handle handleFunc, withID handleIDFunc) {
	handle("GET /destinations", func(w http.ResponseWriter, r *http.Request) {
		dests, err := s.App.Store.Destinations()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		var rows []destinationRow
		for _, d := range dests {
			x := destinationRow{Destination: d}
			backups, err := s.App.Store.Backups(store.BackupFilter{DestinationID: d.ID})
			if err != nil {
				s.fail(w, r, err)
				return
			}
			for _, b := range backups {
				x.Count++
				x.Size += b.Size
			}
			if x.Plans, err = s.App.Store.DestinationPlans(d.ID); err != nil {
				s.fail(w, r, err)
				return
			}
			rows = append(rows, x)
		}
		s.show(w, r, "destinations", s.newPage(r, "destinations", "Destinations", rows))
	})
	handle("GET /destinations/new", func(w http.ResponseWriter, r *http.Request) {
		s.showDestination(w, r, destinationForm{Kind: "s3", Config: store.DestConfig{TLS: true}}, nil)
	})
	existing := func(d store.Destination) destinationForm {
		return destinationForm{ID: d.ID, Name: d.Name, Kind: d.Kind, Config: d.Config, HasSecret: len(d.Secret) > 0}
	}
	withID("GET /destinations/{id}", func(w http.ResponseWriter, r *http.Request, id int64) {
		d, err := s.App.Store.Destination(id)
		if err == nil && !d.DeletedAt.IsZero() {
			err = store.ErrNotFound
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.showDestination(w, r, existing(d), nil)
	})
	save := func(w http.ResponseWriter, r *http.Request, id int64) {
		in := destinationFromForm(r, id)
		f := destinationForm{ID: id, Name: in.Name, Kind: in.Kind, Config: in.Config}
		if id > 0 {
			old, err := s.App.Store.Destination(id)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			in.Kind, f.Kind, f.HasSecret = old.Kind, old.Kind, len(old.Secret) > 0
		}
		d, err := s.saveDestination(r, in)
		if err != nil {
			s.showDestination(w, r, f, err)
			return
		}
		s.done(w, r, "/destinations", nil, "Destination "+d.Name+" saved.")
	}
	handle("POST /destinations/new", func(w http.ResponseWriter, r *http.Request) { save(w, r, 0) })
	withID("POST /destinations/{id}", save)

	handle("POST /destinations/test", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
		in := destinationFromForm(r, id)
		if id > 0 {
			if old, err := s.App.Store.Destination(id); err == nil {
				in.Kind = old.Kind
			}
		}
		p := s.newPage(r, "", "", nil)
		if err := s.App.TestDestination(r.Context(), in); err != nil {
			p.Error = s.message(err)
		}
		s.render(w, 200, "destination", "test", p)
	})
	withID("POST /destinations/{id}/delete", func(w http.ResponseWriter, r *http.Request, id int64) {
		d, err := s.App.Store.Destination(id)
		if err == nil && r.PostFormValue("confirm") != d.Name {
			err = app.ValidationError{Msg: "type the destination name to delete it"}
		}
		if err == nil {
			err = s.deleteDestination(r, id)
		}
		s.done(w, r, "/destinations", err, "Destination deleted. Its files were left in place.")
	})
}

type webhookForm struct {
	ID        int64
	Input     app.WebhookInput
	HasSecret bool
	KeyReady  bool
	Kinds     []string
	Events    []string
	Languages []string
	Plans     []store.Plan
}

func webhookFromForm(r *http.Request, id int64) app.WebhookInput {
	v := r.PostFormValue
	return app.WebhookInput{ID: id, Name: v("name"), Kind: v("kind"), URL: v("url"), Secret: v("secret"),
		Events: formList(r, "events"), PlanIDs: formIDs(r, "plan_ids"), Language: v("language"), Enabled: v("enabled") != ""}
}

func (s *Server) showWebhook(w http.ResponseWriter, r *http.Request, f webhookForm, err error) {
	f.KeyReady, f.Kinds, f.Languages = s.App.Engine.Box.Ready(), app.WebhookKinds, notify.Languages
	for _, e := range notify.EventTypes {
		f.Events = append(f.Events, e.Name)
	}
	var perr error
	if f.Plans, perr = s.App.Store.Plans(); perr != nil {
		s.fail(w, r, perr)
		return
	}
	title := "New alert"
	if f.ID > 0 {
		title = "Alert " + f.Input.Name
	}
	p := s.newPage(r, "alerts", title, f)
	if err != nil {
		p.Error = s.message(err)
	}
	s.show(w, r, "alert", p)
}

func (s *Server) uiAlerts(handle handleFunc, withID handleIDFunc) {
	handle("GET /alerts", func(w http.ResponseWriter, r *http.Request) {
		hooks, err := s.App.Store.Webhooks()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		deliveries, err := s.App.Store.Deliveries(queryInt(r, "webhook"), 100)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		names := map[int64]string{}
		for _, h := range hooks {
			names[h.ID] = h.Name
		}
		s.show(w, r, "alerts", s.newPage(r, "alerts", "Alerts", struct {
			Hooks      []store.Webhook
			Deliveries []store.Delivery
			Names      map[int64]string
		}{hooks, deliveries, names}))
	})
	handle("GET /alerts/new", func(w http.ResponseWriter, r *http.Request) {
		in := app.WebhookInput{Kind: "telegram", Enabled: true}
		for _, e := range notify.EventTypes {
			if e.Default {
				in.Events = append(in.Events, e.Name)
			}
		}
		s.showWebhook(w, r, webhookForm{Input: in}, nil)
	})
	withID("GET /alerts/{id}", func(w http.ResponseWriter, r *http.Request, id int64) {
		h, err := s.App.Store.Webhook(id)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.showWebhook(w, r, webhookForm{ID: id, HasSecret: len(h.Secret) > 0, Input: app.WebhookInput{ID: id, Name: h.Name,
			Kind: h.Kind, URL: h.URL, Events: h.Events, PlanIDs: h.PlanIDs, Language: h.Language, Enabled: h.Enabled}}, nil)
	})
	save := func(w http.ResponseWriter, r *http.Request, id int64) {
		in := webhookFromForm(r, id)
		var hasSecret bool
		if id > 0 {
			old, err := s.App.Store.Webhook(id)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			in.Kind, hasSecret = old.Kind, len(old.Secret) > 0
		}
		h, err := s.saveWebhook(r, in)
		if err != nil {
			in.Secret = "" // never send it back
			s.showWebhook(w, r, webhookForm{ID: id, Input: in, HasSecret: hasSecret}, err)
			return
		}
		s.done(w, r, "/alerts", nil, "Alert "+h.Name+" saved.")
	}
	handle("POST /alerts/new", func(w http.ResponseWriter, r *http.Request) { save(w, r, 0) })
	withID("POST /alerts/{id}", save)
	withID("POST /alerts/{id}/test", func(w http.ResponseWriter, r *http.Request, id int64) {
		s.done(w, r, "/alerts", s.App.TestWebhook(r.Context(), id), "Test message sent.")
	})
	withID("POST /alerts/{id}/delete", func(w http.ResponseWriter, r *http.Request, id int64) {
		s.done(w, r, "/alerts", s.deleteWebhook(r, id), "Alert deleted.")
	})
}

type settingsData struct {
	Settings     app.Settings
	Tokens       []store.APIToken
	NewToken     string
	Destinations []store.Destination
	Plans        []store.Plan
	Firebird     string
	FirebirdErr  string
	KeyReady     bool
}

func (s *Server) showSettings(w http.ResponseWriter, r *http.Request, d settingsData, err error) {
	var lerr error
	if d.Tokens, lerr = s.App.Store.Tokens(); lerr != nil {
		s.fail(w, r, lerr)
		return
	}
	dests, lerr := s.App.Store.Destinations()
	if lerr != nil {
		s.fail(w, r, lerr)
		return
	}
	d.Destinations = slices.DeleteFunc(dests, func(x store.Destination) bool { return x.Kind != "local" })
	if d.Plans, lerr = s.App.Store.Plans(); lerr != nil {
		s.fail(w, r, lerr)
		return
	}
	// Where the Firebird login comes from; never the password.
	if creds, cerr := s.App.Engine.Credentials(); cerr != nil {
		d.FirebirdErr = cerr.Error()
	} else {
		d.Firebird = creds.User + " (role " + creds.Role + "), password from " + creds.Source
	}
	d.KeyReady = s.App.Engine.Box.Ready()
	p := s.newPage(r, "settings", "Settings", d)
	if err != nil {
		p.Error = s.message(err)
	}
	s.show(w, r, "settings", p)
}

func (s *Server) uiSettings(handle handleFunc, withID handleIDFunc) {
	handle("GET /settings", func(w http.ResponseWriter, r *http.Request) {
		s.showSettings(w, r, settingsData{Settings: s.App.Settings()}, nil)
	})
	handle("POST /settings", func(w http.ResponseWriter, r *http.Request) {
		v := func(n string) string { return strings.TrimSpace(r.PostFormValue(n)) }
		in := app.Settings{Timezone: v("timezone"), StagingDir: v("staging_dir"), AlertLanguage: v("alert_language"),
			ServerName: v("server_name"), BaseURL: v("base_url")}
		// Unreadable numbers become -1, which validation rejects.
		number := func(n string) float64 {
			f, err := strconv.ParseFloat(v(n), 64)
			if err != nil {
				return -1
			}
			return f
		}
		in.HistoryDays = int(number("history_days"))
		in.DiskFactor, in.DiskLowPercent = number("disk_factor"), number("disk_low_percent")
		if err := s.saveSettings(r, in); err != nil {
			s.showSettings(w, r, settingsData{Settings: in}, err)
			return
		}
		s.done(w, r, "/settings", nil, "Settings saved.")
	})
	handle("POST /settings/tokens", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.PostFormValue("name"))
		if name == "" || len(name) > 80 {
			s.done(w, r, "/settings", app.ValidationError{Msg: "give the token a name"}, "")
			return
		}
		token, err := NewToken()
		if err == nil {
			token = "fbb_" + token
			_, err = s.App.Store.AddToken(name, HashToken(token))
		}
		if err != nil {
			s.done(w, r, "/settings", err, "")
			return
		}
		s.audit(r, "token.create", name, "")
		// Rendered directly, so the token is never stored or put in a cookie.
		s.showSettings(w, r, settingsData{Settings: s.App.Settings(), NewToken: token}, nil)
	})
	withID("POST /settings/tokens/{id}/revoke", func(w http.ResponseWriter, r *http.Request, id int64) {
		err := s.App.Store.RevokeToken(id)
		if err == nil {
			s.audit(r, "token.revoke", strconv.FormatInt(id, 10), "")
		}
		s.done(w, r, "/settings", err, "Token revoked.")
	})
	handle("GET /settings/export", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := s.App.Export()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.audit(r, "config.export", "", "")
		w.Header().Set("Content-Disposition", `attachment; filename="fbbackup-config.json"`)
		writeJSON(w, http.StatusOK, cfg)
	})
	handle("POST /settings/import", func(w http.ResponseWriter, r *http.Request) {
		var cfg app.Export
		err := func() error {
			if r.PostFormValue("confirm") != "import" {
				return app.ValidationError{Msg: `type "import" to confirm`}
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				return app.ValidationError{Msg: "choose a configuration file"}
			}
			defer f.Close()
			if err := json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&cfg); err != nil {
				return app.ValidationError{Msg: "not a configuration file: " + err.Error()}
			}
			return nil
		}()
		var notes []string
		if err == nil {
			notes, err = s.importConfig(r, cfg)
		}
		message := "Configuration imported."
		if len(notes) > 0 {
			message += " Check: " + strings.Join(notes, "; ")
		}
		s.done(w, r, "/settings", err, message)
	})

	handle("GET /settings/legacy", func(w http.ResponseWriter, r *http.Request) {
		destID := queryInt(r, "destination")
		plans, err := s.App.Store.Plans()
		if err != nil {
			s.fail(w, r, err)
			return
		}
		plans = slices.DeleteFunc(plans, func(p store.Plan) bool {
			return !slices.ContainsFunc(p.Destinations, func(d store.PlanDestination) bool { return d.DestinationID == destID })
		})
		var plan int64 = queryInt(r, "plan")
		loc := s.App.Engine.Location(nil)
		for _, p := range plans {
			if p.ID == plan || plan == 0 {
				plan, loc = p.ID, s.App.Engine.Location(&p)
				break
			}
		}
		files, err := s.App.ScanLegacy(r.Context(), destID, loc)
		if err != nil {
			s.done(w, r, "/settings", err, "")
			return
		}
		s.show(w, r, "legacy", s.newPage(r, "settings", "Import legacy backups", struct {
			Files       []app.LegacyFile
			Plans       []store.Plan
			Destination int64
			Plan        int64
		}{files, plans, destID, plan}))
	})
	handle("POST /settings/legacy", func(w http.ResponseWriter, r *http.Request) {
		dest, _ := strconv.ParseInt(r.PostFormValue("destination"), 10, 64)
		plan, _ := strconv.ParseInt(r.PostFormValue("plan"), 10, 64)
		n, err := s.importLegacy(r, dest, plan)
		s.done(w, r, "/backups", err, strconv.Itoa(n)+" backups imported.")
	})
	handle("POST /settings/legacy/dismiss", func(w http.ResponseWriter, r *http.Request) {
		err := s.App.DismissLegacy()
		if err == nil {
			s.audit(r, "legacy.dismiss", "", "")
		}
		s.done(w, r, "/", err, "")
	})
}
