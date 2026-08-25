package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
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
	dataDir           = "/firebird/data"
	backupDir         = "/firebird/backups"
	logFile           = "/var/log/firebird-backup.log"
	lockFile          = "/var/run/firebird-backup.lock"
	backupScript      = "/usr/local/bin/backup.sh"
	maxJobHistory     = 50
)

type Config struct {
	Port        string
	Token       string
	MaxLogBytes int64
}

type Job struct {
	JobID      string    `json:"job_id"`
	Status     string    `json:"status"` // queued, running, success, failed
	StartedAt  time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	ExitCode   *int      `json:"exit_code"`
	Database   string    `json:"database,omitempty"`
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
}

type Server struct {
	cfg  Config
	mu   sync.RWMutex
	jobs map[string]*Job
	seq  []string // ring buffer for job ids
}

func newServer(cfg Config) *Server {
	return &Server{
		cfg:  cfg,
		jobs: make(map[string]*Job),
		seq:  make([]string, 0, maxJobHistory),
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

func (s *Server) checkAuth(r *http.Request) bool {
	if s.cfg.Token == "" {
		return false
	}
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return false
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.Token)) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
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
		if j.Status == "success" || j.Status == "failed" {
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

	writeJSON(w, http.StatusOK, StatusResponse{
		Status:        "ok",
		BackupRunning: running,
		LastBackup:    lastBackup,
	})
}

func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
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

func (s *Server) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	filename := strings.TrimPrefix(r.URL.Path, "/api/backups/")
	if filename == "" || filename == "/" {
		s.handleBackups(w, r)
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
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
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

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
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

	// Execute async
	go func() {
		job.Status = "running"
		cmd := exec.Command(backupScript)
		if targetDB != "" {
			cmd.Env = append(os.Environ(), "BACKUP_DATABASES="+targetDB)
		}
		// Write execution log to logFile directly
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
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
		if exitCode == 0 {
			job.Status = "success"
		} else {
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

	jobID := strings.TrimPrefix(r.URL.Path, "/api/backup/")
	if jobID == "" {
		http.Error(w, "missing job_id", http.StatusBadRequest)
		return
	}

	s.mu.RLock()
	job, exists := s.jobs[jobID]
	s.mu.RUnlock()

	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}

	writeJSON(w, http.StatusOK, job)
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
	token := os.Getenv("BACKUP_API_TOKEN")
	if token == "" {
		log.Fatal("[admin-api] FATAL: BACKUP_API_TOKEN must be set when BACKUP_API_ENABLED=true")
	}

	maxLog := int64(defaultMaxLog)
	if envMax := os.Getenv("BACKUP_API_MAX_LOG_BYTES"); envMax != "" {
		if v, err := strconv.ParseInt(envMax, 10, 64); err == nil && v > 0 {
			maxLog = v
		}
	}

	cfg := Config{
		Port:        port,
		Token:       token,
		MaxLogBytes: maxLog,
	}

	srv := newServer(cfg)
	mux := http.NewServeMux()

	mux.HandleFunc("/", srv.handleUI)
	mux.HandleFunc("/ui", srv.handleUI)
	mux.HandleFunc("/api/health", srv.handleHealth)
	mux.HandleFunc("/api/status", srv.handleStatus)
	mux.HandleFunc("/api/backups", srv.handleBackups)
	mux.HandleFunc("/api/backups/", srv.handleBackupDownload)
	mux.HandleFunc("/api/logs", srv.handleLogs)
	mux.HandleFunc("/api/backup", srv.handleTriggerBackup)
	mux.HandleFunc("/api/backup/", srv.handleJobStatus)

	addr := ":" + port
	log.Printf("[admin-api] Listening on %s (UI: http://localhost:%s/)", addr, port)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("[admin-api] Server exited: %v", err)
	}
}
