// Package notify turns backup results into webhook alerts.
package notify

import (
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// Event types.
const (
	JobFailed        = "job.failed"
	JobPartial       = "job.partial"
	JobSucceeded     = "job.succeeded"
	JobRecovered     = "job.recovered"
	ScheduleMissed   = "schedule.missed"
	BackupStale      = "backup.stale"
	DiskLow          = "disk.low"
	VerifyFailed     = "verify.failed"
	RetentionDeleted = "retention.deleted"
	Test             = "test"
)

// EventTypes lists every subscribable event with its default.
var EventTypes = []struct {
	Name    string
	Default bool
}{
	{JobFailed, true},
	{JobPartial, true},
	{JobSucceeded, false},
	{JobRecovered, true},
	{ScheduleMissed, true},
	{BackupStale, true},
	{DiskLow, true},
	{VerifyFailed, true},
	{RetentionDeleted, false},
}

// Database is one database mentioned by an event.
type Database struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Event is something worth telling the admin.
type Event struct {
	Type      string
	Time      time.Time
	PlanID    int64
	Plan      string
	JobID     int64
	Databases []Database
	// Target identifies what a plan-less event is about, such as a path.
	Target  string
	Message string
}

// Sink receives what the engine observes.
type Sink interface {
	Notify(Event)
	JobFinished(job store.Job, items []store.JobItem)
}

// Discard drops everything.
type Discard struct{}

// Notify does nothing.
func (Discard) Notify(Event) {}

// JobFinished does nothing.
func (Discard) JobFinished(store.Job, []store.JobItem) {}
