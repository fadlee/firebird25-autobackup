package store

import (
	"strings"
	"time"
)

// Backup is one object in the catalog.
type Backup struct {
	ID            int64     `json:"id"`
	JobID         int64     `json:"job_id,omitempty"`
	PlanID        int64     `json:"plan_id,omitempty"`
	Database      string    `json:"database"`
	DestinationID int64     `json:"destination_id"`
	Key           string    `json:"key"`
	Size          int64     `json:"size"`
	SHA256        string    `json:"sha256"`
	CreatedAt     time.Time `json:"created_at"`
	KeepForever   bool      `json:"keep_forever"`
	Imported      bool      `json:"imported"`
	VerifiedAt    time.Time `json:"verified_at,omitzero"`
	VerifyStatus  string    `json:"verify_status,omitempty"` // "", "ok", "failed"
	VerifyError   string    `json:"verify_error,omitempty"`
	DeletedAt     time.Time `json:"deleted_at,omitzero"`
}

const backupCols = "id, job_id, plan_id, database, destination_id, key, size, sha256, created_at, keep_forever, imported, verified_at, verify_status, verify_error, deleted_at"

func scanBackup(r scanner) (Backup, error) {
	var b Backup
	var c, v, d int64
	err := r.Scan(&b.ID, &b.JobID, &b.PlanID, &b.Database, &b.DestinationID, &b.Key, &b.Size, &b.SHA256, &c,
		&b.KeepForever, &b.Imported, &v, &b.VerifyStatus, &b.VerifyError, &d)
	b.CreatedAt, b.VerifiedAt, b.DeletedAt = when(c), when(v), when(d)
	return b, err
}

// AddBackup catalogs an object.
func (s *Store) AddBackup(b *Backup) error {
	id, err := s.insert("INSERT INTO backups (job_id, plan_id, database, destination_id, key, size, sha256, created_at, imported) VALUES (?,?,?,?,?,?,?,?,?)",
		b.JobID, b.PlanID, b.Database, b.DestinationID, b.Key, b.Size, b.SHA256, unix(b.CreatedAt), b.Imported)
	b.ID = id
	return err
}

// Backup returns one row, deleted or not.
func (s *Store) Backup(id int64) (Backup, error) {
	return queryOne(s, scanBackup, "SELECT "+backupCols+" FROM backups WHERE id = ?", id)
}

// BackupFilter selects from the existing (not deleted) backups.
type BackupFilter struct {
	PlanID        int64 // -1 = ad hoc only
	Database      string
	DestinationID int64
	JobID         int64
	Limit         int // 0 = all
}

// Backups returns the newest first.
func (s *Store) Backups(f BackupFilter) ([]Backup, error) {
	where, args := []string{"deleted_at = 0"}, []any{}
	add := func(cond string, v any) { where, args = append(where, cond), append(args, v) }
	switch {
	case f.PlanID > 0:
		add("plan_id = ?", f.PlanID)
	case f.PlanID < 0:
		add("plan_id = ?", 0)
	}
	if f.Database != "" {
		add("database = ?", f.Database)
	}
	if f.DestinationID > 0 {
		add("destination_id = ?", f.DestinationID)
	}
	if f.JobID > 0 {
		add("job_id = ?", f.JobID)
	}
	q := "SELECT " + backupCols + " FROM backups WHERE " + strings.Join(where, " AND ") + " ORDER BY created_at DESC, id DESC"
	if f.Limit > 0 {
		q += " LIMIT ?"
		args = append(args, f.Limit)
	}
	return query(s, scanBackup, q, args...)
}

// HasObject reports whether an existing backup row owns (destination, key).
func (s *Store) HasObject(destID int64, key string) (bool, error) {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM backups WHERE destination_id=? AND key=? AND deleted_at=0", destID, key).Scan(&n)
	return n > 0, err
}

// MarkDeleted records that the object is gone.
func (s *Store) MarkDeleted(id int64) error {
	return s.execOne("UPDATE backups SET deleted_at=? WHERE id=? AND deleted_at=0", time.Now().Unix(), id)
}

// SetKeepForever pins or unpins a backup.
func (s *Store) SetKeepForever(id int64, keep bool) error {
	return s.execOne("UPDATE backups SET keep_forever=? WHERE id=? AND deleted_at=0", keep, id)
}

// SetVerified records a verification result on every copy of the same file.
func (s *Store) SetVerified(b Backup, status, errText string) error {
	return s.exec("UPDATE backups SET verified_at=?, verify_status=?, verify_error=? WHERE id=? OR (sha256=? AND database=? AND deleted_at=0)",
		time.Now().Unix(), status, errText, b.ID, b.SHA256, b.Database)
}

// LastSuccess returns the newest existing backup time of a database for a plan.
func (s *Store) LastSuccess(planID int64, database string) (time.Time, bool) {
	var v int64
	err := s.db.QueryRow("SELECT COALESCE(MAX(created_at),0) FROM backups WHERE plan_id=? AND database=? AND deleted_at=0", planID, database).Scan(&v)
	if err != nil || v == 0 {
		return time.Time{}, false
	}
	return when(v), true
}
