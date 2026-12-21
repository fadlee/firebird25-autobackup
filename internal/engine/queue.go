package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/store"
)

var (
	// ErrLocked means another process is running a job.
	ErrLocked = errors.New("another backup is running")
	// ErrShutdown cancels the running job when the server stops.
	ErrShutdown = errors.New("server is shutting down")
	errCanceled = errors.New("cancelled by the admin")
	errTimeout  = errors.New("job exceeded its timeout")
)

// DefaultTimeout applies to ad hoc jobs and plans without one.
const DefaultTimeout = 6 * time.Hour

// Request asks for a job.
type Request struct {
	Kind    string // store.KindBackup (default) or store.KindVerify
	Trigger string // schedule, catchup, manual, cli, api
	PlanID  int64
	// For ad hoc backups.
	Databases    []string
	Destinations []int64
	// For verification.
	Backups []int64
}

func (e *Engine) newJob(r Request) (store.Job, error) {
	if r.Kind == "" {
		r.Kind = store.KindBackup
	}
	j := store.Job{
		PlanID: r.PlanID, Kind: r.Kind, Trigger: r.Trigger, Status: store.Queued, QueuedAt: e.Now(),
		Request: store.JobRequest{Databases: r.Databases, Destinations: r.Destinations, Backups: r.Backups},
	}
	if r.PlanID > 0 {
		p, err := e.Store.Plan(r.PlanID)
		if err != nil {
			return j, fmt.Errorf("plan %d: %w", r.PlanID, err)
		}
		j.PlanName = p.Name
	} else if r.Kind == store.KindBackup && (len(r.Databases) == 0 || len(r.Destinations) == 0) {
		return j, errors.New("choose at least one database and one destination")
	}
	if r.Kind == store.KindVerify && len(r.Backups) == 0 {
		return j, errors.New("nothing to verify")
	}
	return j, nil
}

// Enqueue adds a job. A plan that is already queued or running is recorded as
// skipped, not stacked.
func (e *Engine) Enqueue(r Request) (store.Job, error) {
	j, err := e.newJob(r)
	if err != nil {
		return j, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	explicit := j.Kind == store.KindVerify && (r.Trigger == "cli" || r.Trigger == "api" || r.Trigger == "manual")
	if j.PlanID > 0 && !explicit {
		pending, err := e.Store.PlanPending(j.PlanID, j.Kind)
		if err != nil {
			return j, err
		}
		if pending {
			j.Status, j.Error, j.FinishedAt = store.Skipped, "already queued", j.QueuedAt
		}
	}
	if err := e.Store.CreateJob(&j); err != nil {
		return j, err
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return j, nil
}

// Cancel removes a queued job or stops the running one.
func (e *Engine) Cancel(id int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running != nil && e.running.id == id {
		// execute records the final status before running is cleared, so a
		// job that already finished is no longer cancellable.
		if j, err := e.Store.Job(id); err != nil || j.Status == store.Running {
			e.running.cancel(errCanceled)
			return nil
		}
	}
	err := e.Store.CancelQueued(id, errCanceled.Error())
	if errors.Is(err, store.ErrNotFound) {
		return errors.New("job is not queued or running")
	}
	return err
}

// tryLock takes run.lock, which is held while any process runs a job.
func (e *Engine) tryLock() (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(e.Cfg.LockPath()), 0o711); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(e.Cfg.LockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

func (e *Engine) lock(ctx context.Context) (func(), error) {
	for {
		unlock, err := e.tryLock()
		if !errors.Is(err, ErrLocked) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

// Recover closes jobs that a previous process left running and removes their
// staging folders. It does nothing while another process runs a job.
func (e *Engine) Recover() error {
	unlock, err := e.tryLock()
	if errors.Is(err, ErrLocked) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unlock()
	if err := e.Store.FailInterrupted(); err != nil {
		return err
	}
	e.cleanStaging()
	return nil
}

// Run executes queued jobs one at a time until ctx is done. Cancel ctx with
// cause ErrShutdown to stop quickly.
func (e *Engine) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if _, err := e.Store.NextQueued(); err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				e.Log.Printf("queue: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-e.wake:
			case <-time.After(time.Second):
			}
			continue
		}
		if e.Ready != nil {
			e.Ready(ctx)
			if ctx.Err() != nil {
				return
			}
		}
		if err := e.runNext(ctx); err != nil && ctx.Err() == nil {
			e.Log.Printf("queue: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// runNext runs the oldest queued job under the run lock.
func (e *Engine) runNext(ctx context.Context) error {
	unlock, err := e.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	// Holding the lock, anything still "running" belongs to a dead process.
	if err := e.Store.FailInterrupted(); err != nil {
		return err
	}
	e.mu.Lock()
	j, err := e.Store.NextQueued()
	if err != nil {
		e.mu.Unlock()
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	jobCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	j.Status, j.StartedAt, j.LogPath = store.Running, e.Now(), e.JobLogPath(j.ID)
	if err := e.Store.UpdateJob(j); err != nil {
		e.mu.Unlock()
		return err
	}
	e.running = &runningJob{id: j.ID, cancel: cancel}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.running = nil
		e.mu.Unlock()
	}()
	return e.execute(jobCtx, &j)
}

// RunNow runs a job in this process, for the CLI when no server is up. It
// returns ErrLocked when another process is running a job.
func (e *Engine) RunNow(ctx context.Context, r Request) (store.Job, error) {
	j, err := e.newJob(r)
	if err != nil {
		return j, err
	}
	unlock, err := e.tryLock()
	if err != nil {
		return j, err
	}
	defer unlock()
	if err := e.Store.FailInterrupted(); err != nil {
		return j, err
	}
	j.Status, j.StartedAt = store.Running, e.Now()
	if err := e.Store.CreateJob(&j); err != nil {
		return j, err
	}
	j.LogPath = e.JobLogPath(j.ID)
	if err := e.Store.UpdateJob(j); err != nil {
		return j, err
	}
	err = e.execute(ctx, &j)
	return j, err
}

// execute runs a job already marked running and records its result.
func (e *Engine) execute(ctx context.Context, j *store.Job) error {
	finish := func(status, msg string) error {
		j.Status, j.Error, j.FinishedAt = status, msg, e.Now()
		return e.Store.UpdateJob(*j)
	}
	if err := os.MkdirAll(e.Cfg.LogsDir(), 0o700); err != nil {
		return finish(store.Failed, err.Error())
	}
	f, err := os.OpenFile(j.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return finish(store.Failed, err.Error())
	}
	defer f.Close()
	lg := &jobLog{f: f, now: e.Now}

	var plan *store.Plan
	timeout := DefaultTimeout
	if j.PlanID > 0 {
		p, err := e.Store.Plan(j.PlanID)
		if err != nil {
			lg.Printf("plan no longer exists")
			return finish(store.Failed, "plan no longer exists")
		}
		plan = &p
		if p.TimeoutMinutes > 0 {
			timeout = time.Duration(p.TimeoutMinutes) * time.Minute
		}
	}
	ctx, stop := context.WithTimeoutCause(ctx, timeout, errTimeout)
	defer stop()

	lg.Printf("job %d (%s, %s) started", j.ID, j.Kind, j.Trigger)
	var status, msg string
	if j.Kind == store.KindVerify {
		status, msg = e.runVerify(ctx, j, plan, lg)
	} else {
		status, msg = e.runBackup(ctx, j, plan, lg)
	}
	if ctx.Err() != nil {
		cause := context.Cause(ctx)
		status, msg = store.Cancelled, cause.Error()
		if errors.Is(cause, errTimeout) {
			status = store.Timeout
		}
	}
	os.RemoveAll(e.jobStaging(j.ID))
	lg.Printf("job %d finished: %s %s", j.ID, status, msg)
	if err := finish(status, msg); err != nil {
		return err
	}
	e.Log.Printf("job %d %s %s: %s %s", j.ID, j.Kind, j.PlanName, status, msg)

	items, err := e.Store.Items(j.ID)
	if err != nil {
		return err
	}
	e.Sink.JobFinished(*j, items)
	if j.Kind == store.KindBackup {
		if plan != nil && plan.VerifyMode == "every" && ctx.Err() == nil {
			e.verifyAfter(*j, lg)
		}
		e.CheckDisk()
	}
	return nil
}

func (e *Engine) jobStaging(id int64) string {
	return filepath.Join(e.StagingDir(), fmt.Sprintf("job-%d", id))
}

// cleanStaging removes job folders; the caller holds the run lock, so none of
// them is in use.
func (e *Engine) cleanStaging() {
	matches, _ := filepath.Glob(filepath.Join(e.StagingDir(), "job-*"))
	for _, m := range matches {
		os.RemoveAll(m)
	}
}
