package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdminAPI(t *testing.T) {
	testData, testBackups, testLog := setupTestEnv(t, "#!/bin/sh\nexit 0\n")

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
	t.Cleanup(s.jobsWG.Wait)
	_ = testData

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
		s.jobsWG.Wait()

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

func TestEmptyPasswordNeverAuthenticates(t *testing.T) {
	setupTestEnv(t, "#!/bin/sh\nexit 0\n")
	// Token-only setup: BACKUP_API_PASSWORD is empty.
	s := newServer(Config{Username: "admin", Token: "tok", MaxLogBytes: 1024})

	rec := httptest.NewRecorder()
	s.handleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":""}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login with empty password: expected 401, got %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	req.SetBasicAuth("admin", "")
	rec = httptest.NewRecorder()
	s.handleBackups(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("basic auth with empty password: expected 401, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/backups", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec = httptest.NewRecorder()
	s.handleBackups(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token auth: expected 200, got %d", rec.Code)
	}
}

func TestTriggerPassesRequestedDatabase(t *testing.T) {
	data, _, _ := setupTestEnv(t, "#!/bin/sh\nprintf '%s' \"$BACKUP_DATABASES\" > \"$(dirname \"$0\")/requested.txt\"\n")
	_ = os.WriteFile(filepath.Join(data, "one.fdb"), []byte("x"), 0644)
	s := newServer(Config{Username: "admin", Password: "pw", Token: "tok", MaxLogBytes: 1024})

	job := triggerAndWait(t, s, `{"database":"one.fdb"}`)
	if job.Status != "success" || job.Database != "one.fdb" {
		t.Fatalf("unexpected job: %+v", job)
	}
	got, err := os.ReadFile(filepath.Join(filepath.Dir(backupScript), "requested.txt"))
	if err != nil || string(got) != "one.fdb" {
		t.Fatalf("script got BACKUP_DATABASES=%q (err %v), want one.fdb", got, err)
	}
}

func TestTriggerExitCodes(t *testing.T) {
	cases := []struct {
		script string
		status string
		code   int
	}{
		{"#!/bin/sh\nexit 0\n", "success", 0},
		{"#!/bin/sh\nexit 1\n", "failed", 1},
		{"#!/bin/sh\nexit 75\n", "skipped", 75},
	}
	for _, c := range cases {
		t.Run(c.status, func(t *testing.T) {
			setupTestEnv(t, c.script)
			s := newServer(Config{Username: "admin", Password: "pw", Token: "tok", MaxLogBytes: 1024})
			job := triggerAndWait(t, s, "")
			if job.Status != c.status || job.ExitCode == nil || *job.ExitCode != c.code {
				t.Fatalf("got status %q exit %v, want %q %d", job.Status, job.ExitCode, c.status, c.code)
			}
		})
	}
}

// Run with -race: polling a job while the backup goroutine updates it.
func TestJobStatusWhileRunning(t *testing.T) {
	setupTestEnv(t, "#!/bin/sh\nsleep 0.2\n")
	s := newServer(Config{Username: "admin", Password: "pw", Token: "tok", MaxLogBytes: 1024})
	req := httptest.NewRequest(http.MethodPost, "/api/backup", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	s.handleTriggerBackup(rec, req)
	var resp map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)

	deadline := time.Now().Add(5 * time.Second)
	for getJob(t, s, resp["job_id"]).Status != "success" {
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
		statusRec := httptest.NewRecorder()
		s.handleStatus(statusRec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		time.Sleep(10 * time.Millisecond)
	}
	s.jobsWG.Wait()
}

func TestCookieRequestsMustBeSameOrigin(t *testing.T) {
	setupTestEnv(t, "#!/bin/sh\nexit 0\n")
	s := newServer(Config{Username: "admin", Password: "pw", MaxLogBytes: 1024})
	t.Cleanup(s.jobsWG.Wait)
	cookie := loginCookie(t, s, "admin", "pw")

	trigger := func(origin string) int {
		req := httptest.NewRequest(http.MethodPost, "http://fb.local:8080/api/backup", nil)
		req.AddCookie(cookie)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		s.handleTriggerBackup(rec, req)
		s.jobsWG.Wait()
		return rec.Code
	}
	if got := trigger("http://fb.local:3000"); got != http.StatusUnauthorized {
		t.Fatalf("cross-origin POST with cookie: expected 401, got %d", got)
	}
	if got := trigger("http://fb.local:8080"); got != http.StatusAccepted {
		t.Fatalf("same-origin POST with cookie: expected 202, got %d", got)
	}

	// Cross-origin GET with cookie stays allowed (read-only, CORS blocks reading).
	req := httptest.NewRequest(http.MethodGet, "http://fb.local:8080/api/backups", nil)
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	s.handleBackups(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET with cookie: expected 200, got %d", rec.Code)
	}
}

func TestStatusHidesFileNamesWithoutAuth(t *testing.T) {
	_, backups, _ := setupTestEnv(t, "#!/bin/sh\nexit 0\n")
	_ = os.WriteFile(filepath.Join(backups, "secretdb_20260101_000000.fbk.gz"), []byte("x"), 0644)
	s := newServer(Config{Username: "admin", Password: "pw", Token: "tok", MaxLogBytes: 1024})

	rec := httptest.NewRecorder()
	s.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if strings.Contains(rec.Body.String(), "secretdb") {
		t.Fatalf("unauthenticated status leaked file name: %s", rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec = httptest.NewRecorder()
	s.handleStatus(rec, req)
	if !strings.Contains(rec.Body.String(), "secretdb") {
		t.Fatalf("authenticated status should list file name: %s", rec.Body.String())
	}
}

func TestLoginPrunesExpiredSessionsAndSetsSecure(t *testing.T) {
	s := newServer(Config{Username: "admin", Password: "pw", MaxLogBytes: 1024})
	s.sessions["old"] = Session{Username: "admin", ExpiresAt: time.Now().Add(-time.Minute)}

	req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"pw"}`))
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	s.handleLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: expected 200, got %d", rec.Code)
	}
	if _, ok := s.sessions["old"]; ok {
		t.Fatal("expired session was not pruned")
	}
	if len(s.sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(s.sessions))
	}
	if c := rec.Result().Cookies()[0]; !c.Secure {
		t.Fatal("cookie behind HTTPS proxy should be Secure")
	}
}
