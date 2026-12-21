// Package engine runs backups: the job queue, the pipeline, retention,
// verification and the scheduler.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/config"
	"github.com/fadlee/firebird25-autobackup/internal/dest"
	"github.com/fadlee/firebird25-autobackup/internal/discovery"
	"github.com/fadlee/firebird25-autobackup/internal/fbcred"
	"github.com/fadlee/firebird25-autobackup/internal/notify"
	"github.com/fadlee/firebird25-autobackup/internal/secret"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Setting keys.
const (
	SetTimezone       = "timezone"
	SetStagingDir     = "staging_dir"
	SetHistoryDays    = "history_days"
	SetAlertLanguage  = "alert_language"
	SetDiskFactor     = "disk_factor"
	SetDiskLowPercent = "disk_low_percent"
	SetServerName     = "server_name"
	SetBaseURL        = "base_url"
)

// S3Secret is the encrypted part of an S3 destination.
type S3Secret struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// Engine is the single executor of jobs.
type Engine struct {
	Cfg   config.Config
	Store *store.Store
	Box   *secret.Box
	Log   *log.Logger
	Sink  notify.Sink
	Now   func() time.Time
	// S3Delays are the waits before the retries of a failed upload.
	S3Delays []time.Duration
	// Ready, when set, is awaited before each job (the database server may
	// still be starting).
	Ready func(context.Context)

	mu      sync.Mutex
	running *runningJob
	wake    chan struct{}
}

type runningJob struct {
	id     int64
	cancel context.CancelCauseFunc
}

// New returns an Engine with production defaults.
func New(cfg config.Config, st *store.Store, box *secret.Box) *Engine {
	return &Engine{
		Cfg: cfg, Store: st, Box: box, Log: log.Default(), Sink: notify.Discard{}, Now: time.Now,
		S3Delays: []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute},
		wake:     make(chan struct{}, 1),
	}
}

// Location is the timezone of a plan, or the global one.
func (e *Engine) Location(plan *store.Plan) *time.Location {
	name := e.Store.Setting(SetTimezone, "UTC")
	if plan != nil && plan.Timezone != "" {
		name = plan.Timezone
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		e.Log.Printf("unknown timezone %q, using UTC", name)
		return time.UTC
	}
	return loc
}

// StagingDir is where gbak writes before delivery.
func (e *Engine) StagingDir() string {
	return e.Store.Setting(SetStagingDir, e.Cfg.DefaultStagingDir())
}

func (e *Engine) settingFloat(key string, def float64) float64 {
	v, err := strconv.ParseFloat(e.Store.Setting(key, ""), 64)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// Databases lists what is in the data folder now.
func (e *Engine) Databases() ([]discovery.Database, error) {
	return discovery.Scan(e.Cfg.DataDir)
}

// PlanDatabases resolves "*" at the time of the call.
func (e *Engine) PlanDatabases(p store.Plan) ([]string, error) {
	if !p.All() {
		return p.Databases, nil
	}
	dbs, err := e.Databases()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(dbs))
	for i, d := range dbs {
		names[i] = d.Name
	}
	return names, nil
}

// Credentials resolves the gbak login.
func (e *Engine) Credentials() (fbcred.Credentials, error) {
	return fbcred.Resolve(e.Cfg.BackupUser, e.Cfg.BackupPassword, e.Cfg.BackupRole, e.Cfg.PasswordFile)
}

// OpenDestination builds the client of a configured destination.
func (e *Engine) OpenDestination(d store.Destination) (dest.Destination, error) {
	switch d.Kind {
	case "local":
		return dest.Local{Root: d.Config.Path}, nil
	case "s3":
		if len(d.Secret) == 0 {
			return nil, errors.New("this S3 destination has no access key saved")
		}
		plain, err := e.Box.Open(d.Secret)
		if err != nil {
			return nil, err
		}
		var sec S3Secret
		if err := json.Unmarshal(plain, &sec); err != nil {
			return nil, fmt.Errorf("stored S3 secret is corrupt")
		}
		c := d.Config
		return dest.NewS3(dest.S3Config{
			Endpoint: c.Endpoint, Region: c.Region, Bucket: c.Bucket, Prefix: c.Prefix,
			PathStyle: c.PathStyle, TLS: c.TLS, AccessKey: sec.AccessKey, SecretKey: sec.SecretKey,
		})
	}
	return nil, fmt.Errorf("unknown destination kind %q", d.Kind)
}

// JobLogPath is the log file of a job.
func (e *Engine) JobLogPath(id int64) string {
	return filepath.Join(e.Cfg.LogsDir(), strconv.FormatInt(id, 10)+".log")
}

type jobLog struct {
	f   *os.File
	now func() time.Time
}

func (l *jobLog) Printf(format string, args ...any) {
	fmt.Fprintf(l.f, "%s %s\n", l.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// WaitForServer returns a Ready function that waits until addr has accepted
// connections for settle. After limit it gives up, so that a broken server
// still produces a failed job and its alert.
func WaitForServer(addr string, settle, limit time.Duration, logger *log.Logger) func(context.Context) {
	var seen bool
	dial := func(ctx context.Context) bool {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	return func(ctx context.Context) {
		if seen && dial(ctx) {
			return
		}
		deadline := time.Now().Add(limit)
		var since time.Time
		for ctx.Err() == nil && time.Now().Before(deadline) {
			switch {
			case !dial(ctx):
				since = time.Time{}
			case since.IsZero():
				since = time.Now()
			case time.Since(since) >= settle:
				seen = true
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
		}
		if ctx.Err() == nil {
			logger.Printf("database server at %s is not reachable, running the job anyway", addr)
		}
	}
}
