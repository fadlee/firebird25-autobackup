package notify

import (
	"encoding/json"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
)

// Languages of the chat messages.
var Languages = []string{"en", "id"}

var titles = map[string]map[string]string{
	"en": {
		JobFailed: "❌ Backup failed", JobPartial: "⚠️ Backup partially failed", JobSucceeded: "✅ Backup succeeded",
		JobRecovered: "✅ Backup recovered", ScheduleMissed: "⚠️ Scheduled backup missed", BackupStale: "⚠️ Backup is overdue",
		DiskLow: "⚠️ Disk space is low", VerifyFailed: "❌ Restore verification failed",
		RetentionDeleted: "🗑 Old backups deleted", Test: "🔔 Test message from fbbackup",
	},
	"id": {
		JobFailed: "❌ Backup gagal", JobPartial: "⚠️ Backup gagal sebagian", JobSucceeded: "✅ Backup berhasil",
		JobRecovered: "✅ Backup pulih", ScheduleMissed: "⚠️ Jadwal backup terlewat", BackupStale: "⚠️ Backup sudah terlalu lama",
		DiskLow: "⚠️ Ruang disk menipis", VerifyFailed: "❌ Verifikasi restore gagal",
		RetentionDeleted: "🗑 Backup lama dihapus", Test: "🔔 Pesan uji dari fbbackup",
	},
}

type envelope struct {
	Event  Event
	Server string
	URL    string // link to the job in the UI, when a base URL is configured
}

// text renders a chat message. markup escapes user data and formats the title.
func (m envelope) text(lang string, bold, escape func(string) string) string {
	t, ok := titles[lang]
	if !ok {
		t = titles["en"]
	}
	lines := []string{bold(escape(t[m.Event.Type]))}
	field := func(name, value string) {
		if value != "" {
			lines = append(lines, name+": "+escape(value))
		}
	}
	field("Server", m.Server)
	field("Plan", m.Event.Plan)
	if m.Event.JobID > 0 {
		field("Job", strconv.FormatInt(m.Event.JobID, 10))
	}
	const limit = 15
	for i, d := range m.Event.Databases {
		if i == limit {
			lines = append(lines, fmt.Sprintf("… +%d", len(m.Event.Databases)-limit))
			break
		}
		line := "• " + d.Name + ": " + d.Status
		if d.Error != "" {
			line += " — " + truncate(d.Error, 200)
		}
		lines = append(lines, escape(line))
	}
	if m.Event.Message != "" && len(m.Event.Databases) == 0 || m.Event.Type == RetentionDeleted {
		lines = append(lines, escape(truncate(m.Event.Message, 500)))
	}
	if m.URL != "" {
		lines = append(lines, escape(m.URL))
	}
	return strings.Join(lines, "\n")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func plain(s string) string { return s }

// genericBody is the JSON of a generic webhook.
func (m envelope) genericBody() ([]byte, error) {
	body := struct {
		Event     string     `json:"event"`
		Time      string     `json:"time"`
		Server    string     `json:"server"`
		Plan      string     `json:"plan"`
		JobID     string     `json:"job_id"`
		Databases []Database `json:"databases"`
		Message   string     `json:"message,omitempty"`
		URL       string     `json:"url,omitempty"`
	}{
		Event: m.Event.Type, Time: m.Event.Time.Format(time.RFC3339), Server: m.Server, Plan: m.Event.Plan,
		Databases: m.Event.Databases, Message: m.Event.Message, URL: m.URL,
	}
	if m.Event.JobID > 0 {
		body.JobID = strconv.FormatInt(m.Event.JobID, 10)
	}
	if body.Databases == nil {
		body.Databases = []Database{}
	}
	return json.Marshal(body)
}

func (m envelope) telegramText(lang string) string {
	return m.text(lang, func(s string) string { return "<b>" + s + "</b>" }, html.EscapeString)
}
