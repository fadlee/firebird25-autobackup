package store

import (
	"encoding/json"
	"time"
)

// Webhook is an alert target.
type Webhook struct {
	ID       int64
	Name     string
	Kind     string // generic, telegram, slack, discord, gchat
	URL      string // generic: URL; telegram: chat id
	Secret   []byte // encrypted: HMAC secret, bot token or incoming webhook URL
	Events   []string
	PlanIDs  []int64 // empty = all plans
	Language string  // empty = global setting
	Enabled  bool
}

const hookCols = "id, name, kind, url, secret, events, plan_ids, language, enabled"

func scanHook(r scanner) (Webhook, error) {
	var w Webhook
	var ev, plans string
	if err := r.Scan(&w.ID, &w.Name, &w.Kind, &w.URL, &w.Secret, &ev, &plans, &w.Language, &w.Enabled); err != nil {
		return w, err
	}
	if err := json.Unmarshal([]byte(ev), &w.Events); err != nil {
		return w, err
	}
	return w, json.Unmarshal([]byte(plans), &w.PlanIDs)
}

// Webhooks lists all.
func (s *Store) Webhooks() ([]Webhook, error) {
	return query(s, scanHook, "SELECT "+hookCols+" FROM webhooks ORDER BY name")
}

// Webhook returns one.
func (s *Store) Webhook(id int64) (Webhook, error) {
	return queryOne(s, scanHook, "SELECT "+hookCols+" FROM webhooks WHERE id = ?", id)
}

// SaveWebhook inserts (ID 0) or updates.
func (s *Store) SaveWebhook(w *Webhook) error {
	args := []any{w.Name, w.Kind, w.URL, w.Secret, toJSON(w.Events), toJSON(w.PlanIDs), w.Language, w.Enabled}
	if w.ID == 0 {
		id, err := s.insert("INSERT INTO webhooks (name, kind, url, secret, events, plan_ids, language, enabled) VALUES (?,?,?,?,?,?,?,?)", args...)
		w.ID = id
		return err
	}
	return s.execOne("UPDATE webhooks SET name=?, kind=?, url=?, secret=?, events=?, plan_ids=?, language=?, enabled=? WHERE id=?", append(args, w.ID)...)
}

// DeleteWebhook removes it and its delivery history.
func (s *Store) DeleteWebhook(id int64) error {
	return s.execOne("DELETE FROM webhooks WHERE id = ?", id)
}

// Delivery is one send attempt.
type Delivery struct {
	ID         int64     `json:"id"`
	WebhookID  int64     `json:"webhook_id"`
	Event      string    `json:"event"`
	StatusCode int       `json:"status_code"`
	Error      string    `json:"error,omitempty"`
	Attempt    int       `json:"attempt"`
	SentAt     time.Time `json:"sent_at"`
}

// AddDelivery records an attempt.
func (s *Store) AddDelivery(d Delivery) error {
	return s.exec("INSERT INTO webhook_deliveries (webhook_id, event, status_code, error, attempt, sent_at) VALUES (?,?,?,?,?,?)",
		d.WebhookID, d.Event, d.StatusCode, d.Error, d.Attempt, unix(d.SentAt))
}

// Deliveries returns the newest first; webhookID 0 means all.
func (s *Store) Deliveries(webhookID int64, limit int) ([]Delivery, error) {
	return query(s, func(r scanner) (Delivery, error) {
		var d Delivery
		var t int64
		err := r.Scan(&d.ID, &d.WebhookID, &d.Event, &d.StatusCode, &d.Error, &d.Attempt, &t)
		d.SentAt = when(t)
		return d, err
	}, "SELECT id, webhook_id, event, status_code, error, attempt, sent_at FROM webhook_deliveries WHERE ? = 0 OR webhook_id = ? ORDER BY id DESC LIMIT ?",
		webhookID, webhookID, limit)
}

// AlertState returns the last state and send time of a dedup key.
func (s *Store) AlertState(key string) (state string, sentAt time.Time, ok bool) {
	var t int64
	if err := s.db.QueryRow("SELECT state, sent_at FROM alert_state WHERE key=?", key).Scan(&state, &t); err != nil {
		return "", time.Time{}, false
	}
	return state, when(t), true
}

// SetAlertState stores it.
func (s *Store) SetAlertState(key, state string, sentAt time.Time) error {
	return s.exec("INSERT INTO alert_state (key, state, sent_at) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET state=excluded.state, sent_at=excluded.sent_at",
		key, state, unix(sentAt))
}

// DeleteAlertState forgets a key.
func (s *Store) DeleteAlertState(key string) error {
	return s.exec("DELETE FROM alert_state WHERE key=?", key)
}

// Alert is one alert that went out (or would have, with no webhook).
type Alert struct {
	Key  string
	Plan string
	At   time.Time
}

// RecentAlerts lists the newest dedup records.
func (s *Store) RecentAlerts(prefix string, limit int) ([]Alert, error) {
	return query(s, func(r scanner) (Alert, error) {
		var a Alert
		var t int64
		err := r.Scan(&a.Key, &a.Plan, &t)
		a.At = when(t)
		return a, err
	}, "SELECT key, state, sent_at FROM alert_state WHERE substr(key, 1, ?) = ? ORDER BY sent_at DESC, key LIMIT ?", len(prefix), prefix, limit)
}

// APIToken is a named token; only its hash is stored.
type APIToken struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	RevokedAt  time.Time `json:"revoked_at,omitzero"`
}

func scanToken(r scanner) (APIToken, error) {
	var t APIToken
	var c, u, rv int64
	err := r.Scan(&t.ID, &t.Name, &c, &u, &rv)
	t.CreatedAt, t.LastUsedAt, t.RevokedAt = when(c), when(u), when(rv)
	return t, err
}

// AddToken stores a token hash.
func (s *Store) AddToken(name, hash string) (int64, error) {
	return s.insert("INSERT INTO api_tokens (name, hash, created_at) VALUES (?,?,?)", name, hash, time.Now().Unix())
}

// Tokens lists all.
func (s *Store) Tokens() ([]APIToken, error) {
	return query(s, scanToken, "SELECT id, name, created_at, last_used_at, revoked_at FROM api_tokens ORDER BY id DESC")
}

// UseToken finds a live token by hash and records the use.
func (s *Store) UseToken(hash string) (APIToken, error) {
	t, err := queryOne(s, scanToken, "SELECT id, name, created_at, last_used_at, revoked_at FROM api_tokens WHERE hash=? AND revoked_at=0", hash)
	if err != nil {
		return t, err
	}
	if now := time.Now(); now.Sub(t.LastUsedAt) > time.Minute {
		err = s.exec("UPDATE api_tokens SET last_used_at=? WHERE id=?", now.Unix(), t.ID)
	}
	return t, err
}

// RevokeToken disables a token.
func (s *Store) RevokeToken(id int64) error {
	return s.execOne("UPDATE api_tokens SET revoked_at=? WHERE id=? AND revoked_at=0", time.Now().Unix(), id)
}

// AuditEntry records who did what.
type AuditEntry struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Actor   string    `json:"actor"`
	Action  string    `json:"action"`
	Target  string    `json:"target,omitempty"`
	Details string    `json:"details,omitempty"`
	IP      string    `json:"ip,omitempty"`
}

// Audit appends an entry.
func (s *Store) Audit(e AuditEntry) error {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	return s.exec("INSERT INTO audit_log (time, actor, action, target, details, ip) VALUES (?,?,?,?,?,?)",
		e.Time.Unix(), e.Actor, e.Action, e.Target, e.Details, e.IP)
}

// AuditLog returns the newest first.
func (s *Store) AuditLog(limit, offset int) ([]AuditEntry, error) {
	return query(s, func(r scanner) (AuditEntry, error) {
		var e AuditEntry
		var t int64
		err := r.Scan(&e.ID, &t, &e.Actor, &e.Action, &e.Target, &e.Details, &e.IP)
		e.Time = when(t)
		return e, err
	}, "SELECT id, time, actor, action, target, details, ip FROM audit_log ORDER BY id DESC LIMIT ? OFFSET ?", limit, offset)
}

// Session is a logged-in browser.
type Session struct {
	Username  string
	CSRF      string
	ExpiresAt time.Time
}

// AddSession stores a session by token hash.
func (s *Store) AddSession(hash string, v Session) error {
	if err := s.exec("DELETE FROM sessions WHERE expires_at < ?", time.Now().Unix()); err != nil {
		return err
	}
	return s.exec("INSERT INTO sessions (token_hash, username, csrf, expires_at) VALUES (?,?,?,?)", hash, v.Username, v.CSRF, unix(v.ExpiresAt))
}

// Session returns a live session.
func (s *Store) Session(hash string) (Session, error) {
	return queryOne(s, func(r scanner) (Session, error) {
		var v Session
		var t int64
		err := r.Scan(&v.Username, &v.CSRF, &t)
		v.ExpiresAt = when(t)
		return v, err
	}, "SELECT username, csrf, expires_at FROM sessions WHERE token_hash=? AND expires_at > ?", hash, time.Now().Unix())
}

// DeleteSession logs out.
func (s *Store) DeleteSession(hash string) error {
	return s.exec("DELETE FROM sessions WHERE token_hash=?", hash)
}
