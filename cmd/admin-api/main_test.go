package main

import (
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

	// Create dummy backup file
	dummyFbk := filepath.Join(testBackups, "test_20260825_000000.fbk.gz")
	_ = os.WriteFile(dummyFbk, []byte("fake-compressed-content"), 0644)

	// Create dummy log
	_ = os.WriteFile(testLog, []byte("[backup] test log line 1\n[backup] test log line 2\n"), 0644)

	cfg := Config{
		Port:        "8080",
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

	t.Run("AuthCheck", func(t *testing.T) {
		// No auth
		req := httptest.NewRequest(http.MethodPost, "/api/backup", nil)
		rec := httptest.NewRecorder()
		s.handleTriggerBackup(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}

		// Wrong token
		req = httptest.NewRequest(http.MethodPost, "/api/backup", nil)
		req.Header.Set("Authorization", "Bearer wrongtoken")
		rec = httptest.NewRecorder()
		s.handleTriggerBackup(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}
	})
}
