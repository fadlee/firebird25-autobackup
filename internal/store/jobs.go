package store

import (
	"encoding/json"
	"strings"
	"time"
)

// Job statuses.
const (
	Queued    = "queued"
	Running   = "running"
	Succeeded = "succeeded"
	Partial   = "partial"
	Failed    = "failed"
	Skipped   = "skipped"
	Cancelled = "cancelled"
	Timeout   = "timeout"
)

// Job kinds.
const (
	KindBackup = "backup"
	KindVerify = "verify"
)

// Finished reports whether a job status is terminal.
func Finished(status string) bool { return status != Queued && status != Running }

// JobRequest holds what an ad hoc or verification job was asked to do.
type JobRequest struct {
	Databases    []string `json:"databases,omitempty"`
	Destinations []int64  `json:"destinations,omitempty"`
	Backups      []int64  `json:"backups,omitempty"`
}

// Job is one plan run or ad hoc request.
type Job struct {
	ID         int64      `json:"id"`
	PlanID     int64      `json:"plan_id,omitempty"`
	PlanName   string     `json:"plan,omitempty"`
	Kind       string     `json:"kind"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	Request    JobRequest `json:"request"`
	QueuedAt   time.Time  `json:"queued_at"`
	StartedAt  time.Time  `json:"started_at,omitzero"`
	FinishedAt time.Time  `json:"finished_at,omitzero"`
	Error      string     `json:"error,omitempty"`
	LogPath    string     `json:"-"`
}

// DestResult is the delivery of one item to one destination.
type DestResult struct {
	DestinationID int64  `json:"destination_id"`
	Destination   string `json:"destination"`
	OK            bool   `json:"ok"`
	Key           string `json:"key,omitempty"`
	Error         string `json:"error,omitempty"`
}

// JobItem is one database within a job.
type JobItem struct {
	ID        int64        `json:"id"`
	JobID     int64        `json:"job_id"`
	Database  string       `json:"database"`
	Status    string       `json:"status"`
	GbakExit  int          `json:"gbak_exit"`
	Size      int64        `json:"size"`
	SHA256    string       `json:"sha256,omitempty"`
	StagingMS int64        `json:"staging_ms"`
	Error     string       `json:"error,omitempty"`
	Results   []DestResult `json:"destinations"`
}

const jobCols = "id, plan_id, plan_name, kind, trigger, status, request, queued_at, started_at, finished_at, error, log_path"

func scanJob(r scanner) (Job, error) {
	var j Job
	var req string
	var q, s, f int64
	if err := r.Scan(&j.ID, &j.PlanID, &j.PlanName, &j.Kind, &j.Trigger, &j.Status, &req, &q, &s, &f, &j.Error, &j.LogPath); err != nil {
		return j, err
	}
	j.QueuedAt, j.StartedAt, j.FinishedAt = when(q), when(s), when(f)
	return j, json.Unmarshal([]byte(req), &j.Request)
}

// CreateJob inserts j and sets its ID.
func (s *Store) CreateJob(j *Job) error {
	id, err := s.insert("INSERT INTO jobs (plan_id, plan_name, kind, trigger, status, request, queued_at, started_at, finished_at, error, log_path) VALUES (?,?,?,?,?,?,?,?,?,?,?)",
		j.PlanID, j.PlanName, j.Kind, j.Trigger, j.Status, toJSON(j.Request), unix(j.QueuedAt), unix(j.StartedAt), unix(j.FinishedAt), j.Error, j.LogPath)
	j.ID = id
	return err
}

// UpdateJob saves the mutable fields.
func (s *Store) UpdateJob(j Job) error {
	return s.execOne("UPDATE jobs SET status=?, started_at=?, finished_at=?, error=?, log_path=? WHERE id=?",
		j.Status, unix(j.StartedAt), unix(j.FinishedAt), j.Error, j.LogPath, j.ID)
}

// Job returns one job.
func (s *Store) Job(id int64) (Job, error) {
	return queryOne(s, scanJob, "SELECT "+jobCols+" FROM jobs WHERE id = ?", id)
}

// JobFilter selects history.
type JobFilter struct {
	PlanID int64
	Status string
	Kind   string
	Limit  int
}

// Jobs returns the newest first.
func (s *Store) Jobs(f JobFilter) ([]Job, error) {
	where, args := []string{"1=1"}, []any{}
	if f.PlanID > 0 {
		where, args = append(where, "plan_id = ?"), append(args, f.PlanID)
	}
	if f.Status != "" {
		where, args = append(where, "status = ?"), append(args, f.Status)
	}
	if f.Kind != "" {
		where, args = append(where, "kind = ?"), append(args, f.Kind)
	}
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 100
	}
	return query(s, scanJob, "SELECT "+jobCols+" FROM jobs WHERE "+strings.Join(where, " AND ")+" ORDER BY id DESC LIMIT ?", append(args, f.Limit)...)
}

// NextQueued returns the oldest queued job.
func (s *Store) NextQueued() (Job, error) {
	return queryOne(s, scanJob, "SELECT "+jobCols+" FROM jobs WHERE status = 'queued' ORDER BY id LIMIT 1")
}

// PlanPending reports whether a job of this plan and kind is queued or running.
func (s *Store) PlanPending(planID int64, kind string) (bool, error) {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM jobs WHERE plan_id=? AND kind=? AND status IN ('queued','running')", planID, kind).Scan(&n)
	return n > 0, err
}

// CancelQueued cancels a job that has not started.
func (s *Store) CancelQueued(id int64, reason string) error {
	return s.execOne("UPDATE jobs SET status='cancelled', finished_at=?, error=? WHERE id=? AND status='queued'", time.Now().Unix(), reason, id)
}

// FailInterrupted closes jobs left running by a process that is gone. The
// caller must hold the run lock.
func (s *Store) FailInterrupted() error {
	now := time.Now().Unix()
	if err := s.exec("UPDATE job_items SET status='cancelled', error='interrupted by restart' WHERE status='running'"); err != nil {
		return err
	}
	return s.exec("UPDATE jobs SET status='cancelled', finished_at=?, error='interrupted by restart' WHERE status='running'", now)
}

const itemCols = "id, job_id, database, status, gbak_exit, size, sha256, staging_ms, error, results"

func scanItem(r scanner) (JobItem, error) {
	var i JobItem
	var res string
	if err := r.Scan(&i.ID, &i.JobID, &i.Database, &i.Status, &i.GbakExit, &i.Size, &i.SHA256, &i.StagingMS, &i.Error, &res); err != nil {
		return i, err
	}
	return i, json.Unmarshal([]byte(res), &i.Results)
}

// SaveItem inserts (ID 0) or updates an item.
func (s *Store) SaveItem(i *JobItem) error {
	if i.Results == nil {
		i.Results = []DestResult{}
	}
	if i.ID == 0 {
		id, err := s.insert("INSERT INTO job_items (job_id, database, status, gbak_exit, size, sha256, staging_ms, error, results) VALUES (?,?,?,?,?,?,?,?,?)",
			i.JobID, i.Database, i.Status, i.GbakExit, i.Size, i.SHA256, i.StagingMS, i.Error, toJSON(i.Results))
		i.ID = id
		return err
	}
	return s.execOne("UPDATE job_items SET status=?, gbak_exit=?, size=?, sha256=?, staging_ms=?, error=?, results=? WHERE id=?",
		i.Status, i.GbakExit, i.Size, i.SHA256, i.StagingMS, i.Error, toJSON(i.Results), i.ID)
}

// Items lists the items of a job.
func (s *Store) Items(jobID int64) ([]JobItem, error) {
	return query(s, scanItem, "SELECT "+itemCols+" FROM job_items WHERE job_id = ? ORDER BY id", jobID)
}
