package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminAPI(t *testing.T) {
	tmpDir := t.TempDir()
	testData := filepath.Join(tmpDir, "data")
	testBackups := filepath.Join(tmpDir, "backups")
	testLog := filepath.Join(tmpDir, "backup.log")
	_ = os.MkdirAll(testData, 0755)
	_ = os.MkdirAll(testBackups, 0755)
	origBackups := backupDir
	origLog := logFile
	origLock := lockFile
	backupDir = testBackups
	dataDir = testData
	logFile = testLog
	lockFile = filepath.Join(tmpDir, "backup.lock")
	t.Cleanup(func() {
		backupDir = origBackups
		logFile = origLog
		lockFile = origLock
	})

	// Create dummy backup file
	dummyFbk := filepath.Join(testBackups, "test_20260825_000000.fbk.gz")
	_ = os.WriteFile(dummyFbk, []byte("fake-compressed-content"), 0644)

	// Create dummy log
	_ = os.WriteFile(testLog, []byte("[backup] test log line 1\n[backup] test log line 2\n"), 0644)

	cfg := Config{
		Port:        "8080",
		Username:    "admin",
		Password:    "password123",
		Token:       "secret123",
		MaxLogBytes: 65536,
	}
	s := newServer(cfg)

	t.Run("Health", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		rec := httptest.NewRecorder()
		s.handleHealth(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
	})

	t.Run("UI", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		s.handleUI(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Firebird 2.5 Auto-Backup") {
			t.Fatalf("expected HTML body to contain app title")
		}
	})

	t.Run("LoginAndSessionAuth", func(t *testing.T) {
		// 1. Bad login
		badBody := bytes.NewBufferString(`{"username":"admin","password":"wrong"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", badBody)
		rec := httptest.NewRecorder()
		s.handleLogin(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on bad login, got %d", rec.Code)
		}

		// 2. Successful login
		goodBody := bytes.NewBufferString(`{"username":"admin","password":"password123"}`)
		req = httptest.NewRequest(http.MethodPost, "/api/auth/login", goodBody)
		rec = httptest.NewRecorder()
		s.handleLogin(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on good login, got %d", rec.Code)
		}

		// Check cookie set
		cookies := rec.Result().Cookies()
		var sessionCookie *http.Cookie
		for _, c := range cookies {
			if c.Name == sessionCookieName {
				sessionCookie = c
				break
			}
		}
		if sessionCookie == nil || sessionCookie.Value == "" {
			t.Fatalf("expected session cookie to be set")
		}

		// 3. Check auth status with cookie
		req = httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
		req.AddCookie(sessionCookie)
		rec = httptest.NewRecorder()
		s.handleAuthStatus(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"authenticated":true`) {
			t.Fatalf("expected authenticated:true with valid cookie")
		}

		// 4. Trigger backup with session cookie (no token needed!)
		req = httptest.NewRequest(http.MethodPost, "/api/backup", nil)
		req.AddCookie(sessionCookie)
		rec = httptest.NewRecorder()
		s.handleTriggerBackup(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("expected 202 accepted with valid session cookie, got %d", rec.Code)
		}

		// 5. Delete backup file with session cookie
		toDelete := filepath.Join(testBackups, "delete_me.fbk.gz")
		_ = os.WriteFile(toDelete, []byte("delete-me"), 0644)
		req = httptest.NewRequest(http.MethodDelete, "/api/backups/delete_me.fbk.gz", nil)
		req.AddCookie(sessionCookie)
		rec = httptest.NewRecorder()
		s.handleBackupDownloadOrDelete(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on delete backup file, got %d", rec.Code)
		}
		if _, err := os.Stat(toDelete); !os.IsNotExist(err) {
			t.Fatalf("expected delete_me.fbk.gz to be removed")
		}

		// 6. Delete log file with session cookie
		logToDelete := filepath.Join(testBackups, "delete_me.log")
		_ = os.WriteFile(logToDelete, []byte("log-content"), 0644)
		req = httptest.NewRequest(http.MethodDelete, "/api/logs/delete_me.log", nil)
		req.AddCookie(sessionCookie)
		rec = httptest.NewRecorder()
		s.handleLogs(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on delete log file, got %d", rec.Code)
		}
		if _, err := os.Stat(logToDelete); !os.IsNotExist(err) {
			t.Fatalf("expected delete_me.log to be removed")
		}
	})

	t.Run("TokenAuthFallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/backup", nil)
		req.Header.Set("Authorization", "Bearer secret123")
		rec := httptest.NewRecorder()
		s.handleTriggerBackup(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("expected 202 accepted with valid token, got %d", rec.Code)
		}
	})
}
