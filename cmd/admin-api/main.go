package main

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html
var indexHTML []byte

const (
	defaultPort       = "8080"
	defaultMaxLog     = 65536
	defaultUsername   = "admin"
	sessionCookieName = "fb_session"
	sessionDuration   = 24 * time.Hour
	maxJobHistory     = 50
	// exitLocked is backup.sh's exit code when another backup holds the lock.
	exitLocked = 75
)

var (
	dataDir      = "/firebird/data"
	backupDir    = "/firebird/backups"
	logFile      = "/var/log/firebird-backup.log"
	lockFile     = "/var/run/firebird-backup.lock"
	backupScript = "/usr/local/bin/backup.sh"
)

type Config struct {
	Port        string
	Username    string
	Password    string
	Token       string
	MaxLogBytes int64
}

type Job struct {
	JobID      string     `json:"job_id"`
	Status     string     `json:"status"` // queued, running, success, failed, skipped
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	ExitCode   *int       `json:"exit_code"`
	Database   string     `json:"database,omitempty"`
}

type BackupFile struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	ModTime    time.Time `json:"mod_time"`
	Compressed bool      `json:"compressed"`
}

type LastBackupInfo struct {
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Files      []string  `json:"files"`
}

type StatusResponse struct {
	Status        string          `json:"status"`
	BackupRunning bool            `json:"backup_running"`
	LastBackup    *LastBackupInfo `json:"last_backup"`
	User          string          `json:"user,omitempty"`
}

type Session struct {
	Username  string
	ExpiresAt time.Time
}

type Server struct {
	cfg      Config
	mu       sync.RWMutex
	jobs     map[string]*Job
	seq      []string // ring buffer for job ids
	sessions map[string]Session
	jobsWG   sync.WaitGroup // running backup goroutines (used by tests)
}

func newServer(cfg Config) *Server {
	return &Server{
		cfg:      cfg,
		jobs:     make(map[string]*Job),
		seq:      make([]string, 0, maxJobHistory),
		sessions: make(map[string]Session),
	}
}

func isBackupRunning() bool {
	f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0666)
	if err != nil {
		return false
	}
	defer f.Close()

	// Try non-blocking exclusive lock
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		// We got the lock -> not running
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	}
	// Error (e.g. EWOULDBLOCK) -> currently running
	return true
}

func generateToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// checkPassword validates username/password. It always fails when no
// password is configured (token-only setup): ConstantTimeCompare of two empty
// strings is 1, so an empty password would otherwise log anyone in.
func (s *Server) checkPassword(user, pass string) bool {
	if s.cfg.Password == "" {
		return false
	}
	uMatch := subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.Username)) == 1
	pMatch := subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.Password)) == 1
	return uMatch && pMatch
}

// sessionUser returns the username of a valid session cookie, or "".
func (s *Server) sessionUser(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return ""
	}
	s.mu.RLock()
	sess, ok := s.sessions[cookie.Value]
	s.mu.RUnlock()
	if ok && time.Now().Before(sess.ExpiresAt) {
		return sess.Username
	}
	return ""
}

// sameOrigin reports whether a browser request comes from this UI. Browsers
// send Origin on cross-origin and on same-origin POST/DELETE requests; a
// missing Origin means a non-browser client, which cannot ride on a cookie.
// SameSite=Lax alone does not help here: another port on the same host is
// still "same-site".
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return u.Host == r.Host
}

func (s *Server) checkAuth(r *http.Request) bool {
	// 1. Check Session Cookie (state-changing requests must be same-origin)
	if s.sessionUser(r) != "" {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || sameOrigin(r) {
			return true
		}
	}

	// 2. Check Bearer Token (if configured)
	authHeader := r.Header.Get("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if s.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.Token)) == 1 {
			return true
		}
	}

	// 3. Check HTTP Basic Auth
	if user, pass, ok := r.BasicAuth(); ok && s.checkPassword(user, pass) {
		return true
	}

	return false
}

func (s *Server) getAuthUser(r *http.Request) string {
	if user := s.sessionUser(r); user != "" {
		return user
	}
	if user, pass, ok := r.BasicAuth(); ok && s.checkPassword(user, pass) {
		return user
	}
	return ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}

	if !s.checkPassword(req.Username, req.Password) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}

	token := generateToken(32)
	expires := time.Now().Add(sessionDuration)

	s.mu.Lock()
	// Drop expired sessions so the map does not grow forever.
	now := time.Now()
	for k, v := range s.sessions {
		if now.After(v.ExpiresAt) {
			delete(s.sessions, k)
		}
	}
	s.sessions[token] = Session{
		Username:  req.Username,
		ExpiresAt: expires,
	}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"username": req.Username,
	})
}

// isHTTPS reports whether the client reached us over TLS, directly or via a
// reverse proxy that sets X-Forwarded-Proto.
func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, cookie.Value)
		s.mu.Unlock()
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		MaxAge:   -1,
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	user := s.getAuthUser(r)
	if user == "" {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": user})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	running := isBackupRunning()
	var lastBackup *LastBackupInfo

	// Check latest in-memory job or inspect backupDir
	s.mu.RLock()
	for i := len(s.seq) - 1; i >= 0; i-- {
		j := s.jobs[s.seq[i]]
		if j.Status == "success" || j.Status == "failed" { // "skipped" did no backup
			fin := time.Now()
			if j.FinishedAt != nil {
				fin = *j.FinishedAt
			}
			lastBackup = &LastBackupInfo{
				Status:     j.Status,
				StartedAt:  j.StartedAt,
				FinishedAt: fin,
			}
			break
		}
	}
	s.mu.RUnlock()

	// If no in-memory record yet, inspect backupDir files
	if lastBackup == nil {
		entries, err := os.ReadDir(backupDir)
		if err == nil {
			var latestMod time.Time
			var latestFile string
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if strings.HasSuffix(name, ".fbk.gz") || strings.HasSuffix(name, ".fbk") {
					info, err := e.Info()
					if err == nil && info.ModTime().After(latestMod) {
						latestMod = info.ModTime()
						latestFile = name
					}
				}
			}
			if latestFile != "" {
				lastBackup = &LastBackupInfo{
					Status:     "success",
					StartedAt:  latestMod,
					FinishedAt: latestMod,
					Files:      []string{latestFile},
				}
			}
		}
	}

	// Unauthenticated callers get no file names: they reveal database names.
	user := s.getAuthUser(r)
	if lastBackup != nil && !s.checkAuth(r) {
		lastBackup.Files = nil
	}

	writeJSON(w, http.StatusOK, StatusResponse{
		Status:        "ok",
		BackupRunning: running,
		LastBackup:    lastBackup,
		User:          user,
	})
}

func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	if !s.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	entries, err := os.ReadDir(backupDir)
	if err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "unable to read backups directory"})
		return
	}

	var files []BackupFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".fbk.gz") && !strings.HasSuffix(name, ".fbk") {
			continue
		}
		files = append(files, BackupFile{
			Name:       name,
			Size:       info.Size(),
			ModTime:    info.ModTime(),
			Compressed: strings.HasSuffix(name, ".fbk.gz"),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime.After(files[j].ModTime)
	})

	if files == nil {
		files = []BackupFile{}
	}
	writeJSON(w, http.StatusOK, files)
}

func (s *Server) handleBackupDownloadOrDelete(w http.ResponseWriter, r *http.Request) {
	if !s.checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	filename := strings.TrimPrefix(r.URL.Path, "/api/backups/")
	if filename == "" || filename == "/" {
		if r.Method == http.MethodGet {
			s.handleBackups(w, r)
			return
		}
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	// Security: validate plain basename, no slashes, no ..
	base := filepath.Base(filename)
	if base != filename || strings.Contains(filename, "..") {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}
	if !strings.HasSuffix(base, ".fbk.gz") && !strings.HasSuffix(base, ".fbk") {
		http.Error(w, "invalid file extension", http.StatusBadRequest)
		return
	}

	target := filepath.Join(backupDir, base)

	if r.Method == http.MethodDelete {
		info, err := os.Stat(target)
		if err != nil || info.IsDir() {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		if err := os.Remove(target); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete file: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "deleted": base})
		return
	}

	if r.Method == http.MethodGet {
		info, err := os.Stat(target)
		if err != nil || info.IsDir() {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, base))
		if strings.HasSuffix(base, ".gz") {
			w.Header().Set("Content-Type", "application/gzip")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		http.ServeFile(w, r, target)
		return
	}

	http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {

	if !s.checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	subpath := strings.TrimPrefix(r.URL.Path, "/api/logs")
	subpath = strings.TrimPrefix(subpath, "/")

	// If subpath is empty or "/api/logs", return the main execution log (/var/log/firebird-backup.log)
	if subpath == "" {
		if r.Method != http.MethodGet {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		f, err := os.Open(logFile)
		if err != nil {
			w.WriteHeader(http.StatusOK)
			return
		}
		defer f.Close()

		fi, err := f.Stat()
		if err != nil {
			w.WriteHeader(http.StatusOK)
			return
		}

		size := fi.Size()
		limit := s.cfg.MaxLogBytes
		offset := int64(0)
		if size > limit {
			offset = size - limit
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		_, _ = io.Copy(w, f)
		return
	}
	if subpath == "files" {
		if r.Method != http.MethodGet {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		entries, err := os.ReadDir(backupDir)
		if err != nil && !os.IsNotExist(err) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "unable to read logs"})
			return
		}
		var files []BackupFile
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".log") {
				info, err := e.Info()
				if err == nil {
					files = append(files, BackupFile{
						Name:       name,
						Size:       info.Size(),
						ModTime:    info.ModTime(),
						Compressed: false,
					})
				}
			}
		}
		sort.Slice(files, func(i, j int) bool {
			return files[i].ModTime.After(files[j].ModTime)
		})
		if files == nil {
			files = []BackupFile{}
		}
		writeJSON(w, http.StatusOK, files)
		return
	}
	// If "/api/logs/<filename>", serve or delete specific backup log
	base := filepath.Base(subpath)
	if base != subpath || strings.Contains(subpath, "..") || !strings.HasSuffix(base, ".log") {
		http.Error(w, "invalid log filename", http.StatusBadRequest)
		return
	}

	target := filepath.Join(backupDir, base)

	if r.Method == http.MethodDelete {
		info, err := os.Stat(target)
		if err != nil || info.IsDir() {
			http.Error(w, "log file not found", http.StatusNotFound)
			return
		}
		if err := os.Remove(target); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete log file: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "deleted": base})
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		http.Error(w, "log file not found", http.StatusNotFound)
		return
	}

	// If query param ?download=1, send as attachment, otherwise serve as text/plain for in-browser preview
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, base))
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeFile(w, r, target)
}
func (s *Server) handleTriggerBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	if !s.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	var reqBody struct {
		Database string `json:"database"`
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 1024*10)
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
	}

	// Validate DB if provided
	var targetDB string
	if reqBody.Database != "" {
		dbBase := filepath.Base(reqBody.Database)
		if dbBase != reqBody.Database || strings.Contains(reqBody.Database, "..") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid database name"})
			return
		}
		if !strings.HasSuffix(dbBase, ".fdb") && !strings.HasSuffix(dbBase, ".BJDB") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "database must end with .fdb or .BJDB"})
			return
		}
		fullPath := filepath.Join(dataDir, dbBase)
		if fi, err := os.Stat(fullPath); err != nil || fi.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "database file does not exist"})
			return
		}
		targetDB = dbBase
	}

	if isBackupRunning() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "backup already running"})
		return
	}

	jobID := fmt.Sprintf("%s-%06d", time.Now().UTC().Format("20060102T150405Z"), time.Now().Nanosecond()%1000000)
	job := &Job{
		JobID:     jobID,
		Status:    "queued",
		StartedAt: time.Now(),
		Database:  targetDB,
	}

	s.mu.Lock()
	if len(s.seq) >= maxJobHistory {
		delete(s.jobs, s.seq[0])
		s.seq = s.seq[1:]
	}
	s.jobs[jobID] = job
	s.seq = append(s.seq, jobID)
	s.mu.Unlock()

	// Execute async. Paths are read here, not in the goroutine.
	script, logPath := backupScript, logFile
	s.jobsWG.Add(1)
	go func() {
		defer s.jobsWG.Done()
		s.mu.Lock()
		job.Status = "running"
		s.mu.Unlock()
		cmd := exec.Command(script)
		if targetDB != "" {
			cmd.Env = append(os.Environ(), "BACKUP_DATABASES="+targetDB)
		}
		// Write execution log to logFile directly
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err == nil {
			cmd.Stdout = f
			cmd.Stderr = f
			defer f.Close()
		}

		err = cmd.Run()
		finished := time.Now()
		exitCode := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
			}
		}

		s.mu.Lock()
		job.FinishedAt = &finished
		job.ExitCode = &exitCode
		switch exitCode {
		case 0:
			job.Status = "success"
		case exitLocked:
			// Cron started a backup between our lock check and this run.
			job.Status = "skipped"
		default:
			job.Status = "failed"
		}
		s.mu.Unlock()
	}()

	writeJSON(w, http.StatusAccepted, map[string]string{
		"job_id": jobID,
		"status": "queued",
	})
}

func (s *Server) handleJobStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	if !s.checkAuth(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	jobID := strings.TrimPrefix(r.URL.Path, "/api/backup/")
	if jobID == "" {
		http.Error(w, "missing job_id", http.StatusBadRequest)
		return
	}

	// Copy under the lock: the backup goroutine updates the job concurrently.
	s.mu.RLock()
	job, exists := s.jobs[jobID]
	var snapshot Job
	if exists {
		snapshot = *job
	}
	s.mu.RUnlock()

	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/ui" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(indexHTML)
}

func main() {
	port := os.Getenv("BACKUP_API_PORT")
	if port == "" {
		port = defaultPort
	}
	username := os.Getenv("BACKUP_API_USER")
	if username == "" {
		username = defaultUsername
	}
	password := os.Getenv("BACKUP_API_PASSWORD")
	token := os.Getenv("BACKUP_API_TOKEN")

	if password == "" && token == "" {
		log.Fatal("[admin-api] FATAL: Either BACKUP_API_PASSWORD or BACKUP_API_TOKEN must be set when BACKUP_API_ENABLED=true")
	}

	maxLog := int64(defaultMaxLog)
	if envMax := os.Getenv("BACKUP_API_MAX_LOG_BYTES"); envMax != "" {
		if v, err := strconv.ParseInt(envMax, 10, 64); err == nil && v > 0 {
			maxLog = v
		}
	}

	cfg := Config{
		Port:        port,
		Username:    username,
		Password:    password,
		Token:       token,
		MaxLogBytes: maxLog,
	}

	srv := newServer(cfg)
	mux := http.NewServeMux()

	mux.HandleFunc("/", srv.handleUI)
	mux.HandleFunc("/ui", srv.handleUI)
	mux.HandleFunc("/api/auth/login", srv.handleLogin)
	mux.HandleFunc("/api/auth/logout", srv.handleLogout)
	mux.HandleFunc("/api/auth/status", srv.handleAuthStatus)
	mux.HandleFunc("/api/health", srv.handleHealth)
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/backups", srv.handleBackups)
	mux.HandleFunc("/api/backups/", srv.handleBackupDownloadOrDelete)
	mux.HandleFunc("/api/logs", srv.handleLogs)
	mux.HandleFunc("/api/logs/", srv.handleLogs)
	mux.HandleFunc("/api/backup", srv.handleTriggerBackup)
	mux.HandleFunc("/api/backup/", srv.handleJobStatus)

	addr := ":" + port
	log.Printf("[admin-api] Listening on %s (UI: http://localhost:%s/)", addr, port)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("[admin-api] Server exited: %v", err)
	}
}
