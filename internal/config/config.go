// Package config reads the runtime configuration from the environment. Env
// holds only what must not be editable from the UI, plus first-boot seeds.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// Config is the process configuration.
type Config struct {
	UIUser     string
	UIPassword string
	APIToken   string
	SecretKey  string
	UIEnabled  bool
	UIPort     string
	StateDir   string

	TrustedProxy *net.IPNet

	// Paths. The FB_* overrides exist for tests.
	DataDir      string
	BackupDir    string
	PasswordFile string
	GbakPath     string

	// Firebird credential override.
	BackupUser     string
	BackupPassword string
	BackupRole     string

	// First-boot seeds.
	SeedCron          string
	SeedDatabases     string
	SeedRetentionDays string
	SeedTZ            string

	// Warnings collects non-fatal configuration problems to log at startup.
	Warnings []string
}

// LogsDir holds the per-job logs.
func (c Config) LogsDir() string { return filepath.Join(c.StateDir, "logs") }

// DBPath is the SQLite database file.
func (c Config) DBPath() string { return filepath.Join(c.StateDir, "fbbackup.db") }

// SocketPath is the Unix socket the CLI uses to reach the server.
func (c Config) SocketPath() string { return filepath.Join(c.StateDir, "fbbackup.sock") }

// LockPath is held exclusively while a job runs.
func (c Config) LockPath() string { return filepath.Join(c.StateDir, "run.lock") }

// DefaultStagingDir is used until the staging folder is changed in Settings.
func (c Config) DefaultStagingDir() string { return filepath.Join(c.StateDir, "staging") }

// Load builds a Config from getenv (normally os.Getenv).
func Load(getenv func(string) string) Config {
	first := func(def string, keys ...string) string {
		for _, k := range keys {
			if v := getenv(k); v != "" {
				return v
			}
		}
		return def
	}
	prefix := first("/usr/local/firebird", "FB_PREFIX")
	c := Config{
		UIUser:     first("admin", "BACKUP_UI_USER", "BACKUP_API_USER"),
		UIPassword: first("", "BACKUP_UI_PASSWORD", "BACKUP_API_PASSWORD"),
		APIToken:   getenv("BACKUP_API_TOKEN"),
		SecretKey:  getenv("BACKUP_SECRET_KEY"),
		UIEnabled:  !strings.EqualFold(getenv("BACKUP_UI_ENABLED"), "false"),
		UIPort:     first("8080", "BACKUP_UI_PORT", "BACKUP_API_PORT"),
		StateDir:   first("/firebird/backup-admin", "BACKUP_STATE_DIR"),

		DataDir:      first("/firebird/data", "FB_DATA_DIR"),
		BackupDir:    first("/firebird/backups", "FB_BACKUP_DIR"),
		PasswordFile: first("/firebird/etc/SYSDBA.password", "FB_PASSWORD_FILE"),
		GbakPath:     filepath.Join(prefix, "bin", "gbak"),

		BackupUser:     getenv("BACKUP_USER"),
		BackupPassword: getenv("BACKUP_PASSWORD"),
		BackupRole:     first("RDB$ADMIN", "BACKUP_ROLE"),

		SeedCron:          getenv("BACKUP_CRON"),
		SeedDatabases:     getenv("BACKUP_DATABASES"),
		SeedRetentionDays: getenv("BACKUP_RETENTION_DAYS"),
		SeedTZ:            getenv("TZ"),
	}
	if v := getenv("BACKUP_TRUSTED_PROXY"); v != "" {
		cidr := v
		if !strings.Contains(cidr, "/") {
			if ip := net.ParseIP(cidr); ip != nil && ip.To4() != nil {
				cidr += "/32"
			} else {
				cidr += "/128"
			}
		}
		_, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			c.Warnings = append(c.Warnings, fmt.Sprintf("BACKUP_TRUSTED_PROXY %q is not a CIDR, ignored", v))
		} else {
			c.TrustedProxy = ipnet
		}
	}
	return c
}

// FromEnv is Load(os.Getenv).
func FromEnv() Config { return Load(os.Getenv) }
