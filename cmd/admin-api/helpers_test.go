package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// setupTestEnv points the package paths at a temp dir and installs a fake
// backup.sh with the given body. It restores every path afterwards.
func setupTestEnv(t *testing.T, script string) (data, backups, logPath string) {
	t.Helper()
	tmpDir := t.TempDir()
	data = filepath.Join(tmpDir, "data")
	backups = filepath.Join(tmpDir, "backups")
	logPath = filepath.Join(tmpDir, "backup.log")
	_ = os.MkdirAll(data, 0755)
	_ = os.MkdirAll(backups, 0755)
	scriptPath := filepath.Join(tmpDir, "backup.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	origData, origBackups, origLog, origLock, origScript := dataDir, backupDir, logFile, lockFile, backupScript
	dataDir, backupDir, logFile = data, backups, logPath
	lockFile = filepath.Join(tmpDir, "backup.lock")
	backupScript = scriptPath
	t.Cleanup(func() {
		dataDir, backupDir, logFile, lockFile, backupScript = origData, origBackups, origLog, origLock, origScript
	})
	return data, backups, logPath
}

func loginCookie(t *testing.T, s *Server, user, pass string) *http.Cookie {
	t.Helper()
	body := bytes.NewBufferString(`{"username":"` + user + `","password":"` + pass + `"}`)
	rec := httptest.NewRecorder()
	s.handleLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

// triggerAndWait starts a backup with a Bearer token and returns the final job.
func triggerAndWait(t *testing.T, s *Server, body string) Job {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/backup", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	rec := httptest.NewRecorder()
	s.handleTriggerBackup(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("trigger: expected 202, got %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	s.jobsWG.Wait()
	return getJob(t, s, resp["job_id"])
}

func getJob(t *testing.T, s *Server, id string) Job {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/backup/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	rec := httptest.NewRecorder()
	s.handleJobStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("job status: expected 200, got %d", rec.Code)
	}
	var j Job
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	return j
}
