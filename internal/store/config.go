package store

import (
	"encoding/json"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/retention"
)

// DestConfig is the non-secret part of a destination.
type DestConfig struct {
	// Local.
	Path string `json:"path,omitempty"`
	// Flat stores <base>_<timestamp> directly in Path (the v1 layout).
	Flat bool `json:"flat,omitempty"`
	// S3.
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
	TLS       bool   `json:"tls,omitempty"`
}

// Destination is a configured backup target.
type Destination struct {
	ID        int64
	Name      string
	Kind      string // "local" or "s3"
	Config    DestConfig
	Secret    []byte // encrypted
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt time.Time
}

const destCols = "id, name, kind, config, secret, created_at, updated_at, deleted_at"

func scanDest(r scanner) (Destination, error) {
	var d Destination
	var cfg string
	var c, u, del int64
	if err := r.Scan(&d.ID, &d.Name, &d.Kind, &cfg, &d.Secret, &c, &u, &del); err != nil {
		return d, err
	}
	d.CreatedAt, d.UpdatedAt, d.DeletedAt = when(c), when(u), when(del)
	return d, json.Unmarshal([]byte(cfg), &d.Config)
}

// Destinations lists those not deleted.
func (s *Store) Destinations() ([]Destination, error) {
	return query(s, scanDest, "SELECT "+destCols+" FROM destinations WHERE deleted_at = 0 ORDER BY id")
}

// Destination returns one, including deleted ones.
func (s *Store) Destination(id int64) (Destination, error) {
	return queryOne(s, scanDest, "SELECT "+destCols+" FROM destinations WHERE id = ?", id)
}

// SaveDestination inserts (ID 0) or updates.
func (s *Store) SaveDestination(d *Destination) error {
	now := time.Now()
	if d.ID == 0 {
		id, err := s.insert("INSERT INTO destinations (name, kind, config, secret, created_at, updated_at) VALUES (?,?,?,?,?,?)",
			d.Name, d.Kind, toJSON(d.Config), d.Secret, now.Unix(), now.Unix())
		d.ID = id
		return err
	}
	return s.execOne("UPDATE destinations SET name=?, kind=?, config=?, secret=?, updated_at=? WHERE id=? AND deleted_at=0",
		d.Name, d.Kind, toJSON(d.Config), d.Secret, now.Unix(), d.ID)
}

// DeleteDestination marks it deleted; its files and catalog rows stay.
func (s *Store) DeleteDestination(id int64) error {
	return s.execOne("UPDATE destinations SET deleted_at=?, secret=NULL WHERE id=? AND deleted_at=0", time.Now().Unix(), id)
}

// DestinationPlans names the plans that use a destination.
func (s *Store) DestinationPlans(id int64) ([]string, error) {
	return query(s, func(r scanner) (string, error) {
		var n string
		return n, r.Scan(&n)
	}, "SELECT p.name FROM plans p JOIN plan_destinations d ON d.plan_id = p.id WHERE d.destination_id = ? ORDER BY p.name", id)
}

// PlanDestination is a destination of a plan with its retention.
type PlanDestination struct {
	DestinationID int64            `json:"destination_id"`
	Retention     retention.Policy `json:"retention"`
}

// Plan says what to back up, when and where.
type Plan struct {
	ID             int64             `json:"id"`
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	Databases      []string          `json:"databases"` // ["*"] = everything discovered
	Cron           string            `json:"cron"`
	Timezone       string            `json:"timezone"`    // empty = global setting
	VerifyMode     string            `json:"verify_mode"` // off, every, weekly
	VerifyCron     string            `json:"verify_cron"`
	CatchupHours   int               `json:"catchup_hours"`
	TimeoutMinutes int               `json:"timeout_minutes"`
	StaleHours     int               `json:"stale_hours"` // 0 = 2 x interval, min 26
	Destinations   []PlanDestination `json:"destinations"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// All reports whether the plan covers every discovered database.
func (p Plan) All() bool { return len(p.Databases) == 1 && p.Databases[0] == "*" }

const planCols = "id, name, enabled, databases, cron, timezone, verify_mode, verify_cron, catchup_hours, timeout_minutes, stale_hours, created_at, updated_at"

func scanPlan(r scanner) (Plan, error) {
	var p Plan
	var dbs string
	var c, u int64
	if err := r.Scan(&p.ID, &p.Name, &p.Enabled, &dbs, &p.Cron, &p.Timezone, &p.VerifyMode, &p.VerifyCron,
		&p.CatchupHours, &p.TimeoutMinutes, &p.StaleHours, &c, &u); err != nil {
		return p, err
	}
	p.CreatedAt, p.UpdatedAt = when(c), when(u)
	return p, json.Unmarshal([]byte(dbs), &p.Databases)
}

func (s *Store) planDestinations(p *Plan) error {
	var err error
	p.Destinations, err = query(s, func(r scanner) (PlanDestination, error) {
		var d PlanDestination
		var ret string
		if err := r.Scan(&d.DestinationID, &ret); err != nil {
			return d, err
		}
		return d, json.Unmarshal([]byte(ret), &d.Retention)
	}, "SELECT destination_id, retention FROM plan_destinations WHERE plan_id = ? ORDER BY destination_id", p.ID)
	return err
}

// Plans lists all plans.
func (s *Store) Plans() ([]Plan, error) {
	plans, err := query(s, scanPlan, "SELECT "+planCols+" FROM plans ORDER BY name")
	if err != nil {
		return nil, err
	}
	for i := range plans {
		if err := s.planDestinations(&plans[i]); err != nil {
			return nil, err
		}
	}
	return plans, nil
}

// Plan returns one plan.
func (s *Store) Plan(id int64) (Plan, error) {
	p, err := queryOne(s, scanPlan, "SELECT "+planCols+" FROM plans WHERE id = ?", id)
	if err != nil {
		return p, err
	}
	return p, s.planDestinations(&p)
}

// SavePlan inserts (ID 0) or updates a plan and its destinations.
func (s *Store) SavePlan(p *Plan) error {
	now := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := []any{p.Name, p.Enabled, toJSON(p.Databases), p.Cron, p.Timezone, p.VerifyMode, p.VerifyCron,
		p.CatchupHours, p.TimeoutMinutes, p.StaleHours, now.Unix()}
	id := p.ID
	if id == 0 {
		r, err := tx.Exec("INSERT INTO plans (name, enabled, databases, cron, timezone, verify_mode, verify_cron, catchup_hours, timeout_minutes, stale_hours, updated_at, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
			append(args, now.Unix())...)
		if err != nil {
			return err
		}
		if id, err = r.LastInsertId(); err != nil {
			return err
		}
	} else {
		r, err := tx.Exec("UPDATE plans SET name=?, enabled=?, databases=?, cron=?, timezone=?, verify_mode=?, verify_cron=?, catchup_hours=?, timeout_minutes=?, stale_hours=?, updated_at=? WHERE id=?",
			append(args, id)...)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return ErrNotFound
		}
	}
	if _, err := tx.Exec("DELETE FROM plan_destinations WHERE plan_id = ?", id); err != nil {
		return err
	}
	for _, d := range p.Destinations {
		if _, err := tx.Exec("INSERT INTO plan_destinations (plan_id, destination_id, retention) VALUES (?,?,?)", id, d.DestinationID, toJSON(d.Retention)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	p.ID = id
	return nil
}

// DeletePlan removes a plan. Its backups stay in the catalog.
func (s *Store) DeletePlan(id int64) error {
	if err := s.execOne("DELETE FROM plans WHERE id = ?", id); err != nil {
		return err
	}
	return s.exec("DELETE FROM schedule_state WHERE plan_id = ?", id)
}

// LastFire returns the latest handled fire time of a plan schedule.
func (s *Store) LastFire(planID int64, kind string) (time.Time, bool) {
	var v int64
	if err := s.db.QueryRow("SELECT last_fire FROM schedule_state WHERE plan_id=? AND kind=?", planID, kind).Scan(&v); err != nil {
		return time.Time{}, false
	}
	return time.Unix(v, 0), true
}

// SetLastFire records it.
func (s *Store) SetLastFire(planID int64, kind string, t time.Time) error {
	return s.exec("INSERT INTO schedule_state (plan_id, kind, last_fire) VALUES (?,?,?) ON CONFLICT(plan_id, kind) DO UPDATE SET last_fire = excluded.last_fire",
		planID, kind, t.Unix())
}
