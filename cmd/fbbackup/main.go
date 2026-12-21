// Command fbbackup backs up the Firebird databases of one server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/config"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Exit codes.
const (
	exitOK      = 0
	exitFailed  = 1
	exitPartial = 2
	exitSkipped = 75 // skipped or locked (EX_TEMPFAIL)
)

const usage = `usage:
  fbbackup serve
  fbbackup run --plan <name|id>
  fbbackup run --db <file.fdb> [--db ...] [--dest <name> ...]
  fbbackup verify --backup <id>
  fbbackup list [--db <file.fdb>]
  fbbackup jobs [--limit 20]
  fbbackup export > config.json
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// open builds the service layer from the environment.
func open() (*app.App, []string, func(), error) {
	cfg := config.FromEnv()
	box, err := secret.New(cfg.SecretKey)
	if err != nil {
		cfg.Warnings = append(cfg.Warnings, err.Error()+"; treating it as unset")
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return nil, nil, nil, err
	}
	a := app.New(engine.New(cfg, st, box))
	warnings, err := a.Seed()
	if err != nil {
		st.Close()
		return nil, nil, nil, fmt.Errorf("first-boot setup: %w", err)
	}
	return a, append(cfg.Warnings, warnings...), func() {
		// Give alerts in flight a moment before the database closes.
		a.Notifier.Close(2 * time.Second)
		st.Close()
	}, nil
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitFailed
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "fbbackup:", err)
		if errors.Is(err, engine.ErrLocked) {
			return exitSkipped
		}
		return exitFailed
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	planRef := fs.String("plan", "", "plan name or id")
	var dbs, dests list
	fs.Var(&dbs, "db", "database file name")
	fs.Var(&dests, "dest", "destination name")
	backupID := fs.Int64("backup", 0, "backup id")
	limit := fs.Int("limit", 20, "number of jobs")

	switch cmd {
	case "serve", "run", "verify", "list", "jobs", "export":
	default:
		fmt.Fprint(stderr, usage)
		return exitFailed
	}
	if err := fs.Parse(rest); err != nil {
		return exitFailed
	}
	if fs.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cmd == "serve" {
		if err := serve(ctx); err != nil {
			return fail(err)
		}
		return exitOK
	}
	a, _, closeApp, err := open()
	if err != nil {
		return fail(err)
	}
	defer closeApp()
	a.Engine.Log = log.New(stderr, "", log.LstdFlags)
	// A one-off command sends each alert once instead of waiting to retry.
	a.Notifier.Log, a.Notifier.Delays = a.Engine.Log, nil

	switch cmd {
	case "export":
		cfg, err := a.Export()
		if err != nil {
			return fail(err)
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(cfg); err != nil {
			return fail(err)
		}
		return exitOK
	case "list":
		return listBackups(a, dbs, stdout, fail)
	case "jobs":
		return listJobs(a, *limit, stdout, fail)
	case "verify":
		if *backupID <= 0 {
			return fail(errors.New("--backup <id> is required"))
		}
		req, err := a.VerifyRequest(*backupID)
		if err != nil {
			return fail(fmt.Errorf("backup %d: %w", *backupID, err))
		}
		req.Trigger = "cli"
		return runJob(ctx, a, req, stdout, fail)
	}

	req := engine.Request{Trigger: "cli"}
	switch {
	case *planRef != "" && len(dbs) == 0 && len(dests) == 0:
		p, err := findPlan(a, *planRef)
		if err != nil {
			return fail(err)
		}
		req.PlanID = p.ID
	case *planRef == "" && len(dbs) > 0:
		req.Databases = dbs
		if req.Destinations, err = findDestinations(a, dests); err != nil {
			return fail(err)
		}
	default:
		return fail(errors.New("use either --plan, or --db with optional --dest"))
	}
	return runJob(ctx, a, req, stdout, fail)
}

func findPlan(a *app.App, ref string) (store.Plan, error) {
	plans, err := a.Store.Plans()
	if err != nil {
		return store.Plan{}, err
	}
	for _, p := range plans {
		if p.Name == ref {
			return p, nil
		}
	}
	for _, p := range plans {
		if strconv.FormatInt(p.ID, 10) == ref {
			return p, nil
		}
	}
	return store.Plan{}, fmt.Errorf("no plan %q", ref)
}

// findDestinations resolves names; without names it picks "local", or the only
// destination there is.
func findDestinations(a *app.App, names []string) ([]int64, error) {
	rows, err := a.Store.Destinations()
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		if len(rows) == 1 {
			return []int64{rows[0].ID}, nil
		}
		names = []string{"local"}
	}
	var ids []int64
	for _, n := range names {
		i := 0
		for ; i < len(rows) && rows[i].Name != n; i++ {
		}
		if i == len(rows) {
			return nil, fmt.Errorf("no destination %q (use --dest)", n)
		}
		ids = append(ids, rows[i].ID)
	}
	return ids, nil
}

// report prints the outcome of a finished job and maps it to an exit code.
func report(a *app.App, j store.Job, stdout io.Writer) int {
	items, err := a.Store.Items(j.ID)
	if err == nil {
		for _, it := range items {
			fmt.Fprintf(stdout, "%-30s %-10s %s\n", it.Database, it.Status, it.Error)
		}
	}
	fmt.Fprintf(stdout, "job %d: %s %s\n", j.ID, j.Status, j.Error)
	switch j.Status {
	case store.Succeeded:
		return exitOK
	case store.Partial:
		return exitPartial
	case store.Skipped:
		return exitSkipped
	}
	return exitFailed
}

func listBackups(a *app.App, dbs list, stdout io.Writer, fail func(error) int) int {
	f := store.BackupFilter{}
	if len(dbs) > 0 {
		f.Database = dbs[0]
	}
	rows, err := a.Store.Backups(f)
	if err != nil {
		return fail(err)
	}
	names := map[int64]string{}
	loc := a.Engine.Location(nil)
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tCREATED\tDATABASE\tDESTINATION\tSIZE\tVERIFIED\tKEY")
	for _, b := range rows {
		name, ok := names[b.DestinationID]
		if !ok {
			d, err := a.Store.Destination(b.DestinationID)
			if err != nil {
				return fail(err)
			}
			name = d.Name
			names[b.DestinationID] = name
		}
		verified := b.VerifyStatus
		if verified == "" {
			verified = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", b.ID, b.CreatedAt.In(loc).Format("2006-01-02 15:04"), b.Database, name, engine.Bytes(b.Size), verified, b.Key)
	}
	w.Flush()
	return exitOK
}

func listJobs(a *app.App, limit int, stdout io.Writer, fail func(error) int) int {
	jobs, err := a.Store.Jobs(store.JobFilter{Limit: limit})
	if err != nil {
		return fail(err)
	}
	loc := a.Engine.Location(nil)
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tQUEUED\tKIND\tPLAN\tTRIGGER\tSTATUS\tERROR")
	for _, j := range jobs {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.QueuedAt.In(loc).Format("2006-01-02 15:04:05"), j.Kind, j.PlanName, j.Trigger, j.Status, j.Error)
	}
	w.Flush()
	return exitOK
}
