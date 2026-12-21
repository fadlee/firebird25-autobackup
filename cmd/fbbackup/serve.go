package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/app"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
	"github.com/fadlee/firebird25-autobackup/internal/web"
)

// shutdownLimit keeps the exit within the 10 seconds the wrapper allows.
const shutdownLimit = 9 * time.Second

// serve runs the scheduler, the queue, the socket and the web server until ctx
// is done.
func serve(ctx context.Context) error {
	log.SetPrefix("[fbbackup] ")
	a, warnings, closeApp, err := open()
	if err != nil {
		return err
	}
	defer closeApp()
	for _, w := range warnings {
		log.Printf("warning: %s", w)
	}
	cfg := a.Engine.Cfg

	if cfg.UIEnabled && cfg.UIPassword == "" && cfg.APIToken == "" {
		tokens, err := a.Store.Tokens()
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(tokens, func(t store.APIToken) bool { return t.RevokedAt.IsZero() }) {
			return errors.New("set BACKUP_UI_PASSWORD (or BACKUP_API_TOKEN), or set BACKUP_UI_ENABLED=false to run only the scheduler")
		}
	}
	if err := a.Engine.Recover(); err != nil {
		return err
	}
	a.Engine.Ready = engine.WaitForServer("127.0.0.1:3050", 3*time.Second, 2*time.Minute, log.Default())

	sock, err := listenSocket(cfg.SocketPath())
	if err != nil {
		return err
	}
	handlers := web.New(a)
	local := &http.Server{Handler: handlers.Local(), ReadHeaderTimeout: 10 * time.Second}
	servers := []*http.Server{local}
	failed := make(chan error, 2)
	go func() { failed <- local.Serve(sock) }()

	if cfg.UIEnabled {
		ln, err := net.Listen("tcp", ":"+cfg.UIPort)
		if err != nil {
			sock.Close()
			return err
		}
		public := &http.Server{Handler: handlers.Public(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, public)
		go func() { failed <- public.Serve(ln) }()
		log.Printf("web UI on port %s", cfg.UIPort)
	} else {
		log.Print("web UI disabled (BACKUP_UI_ENABLED=false)")
	}

	runCtx, stopJobs := context.WithCancelCause(context.Background())
	done := make(chan struct{}, 2)
	go func() { a.Engine.Run(runCtx); done <- struct{}{} }()
	go func() { a.Engine.Schedule(runCtx); done <- struct{}{} }()
	log.Print("ready")

	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	log.Print("stopping")
	stopJobs(engine.ErrShutdown)
	limit, cancel := context.WithTimeout(context.Background(), shutdownLimit)
	defer cancel()
	for range 2 {
		select {
		case <-done:
		case <-limit.Done():
		}
	}
	for _, s := range servers {
		short, c := context.WithTimeout(limit, time.Second)
		if s.Shutdown(short) != nil {
			s.Close()
		}
		c()
	}
	return err
}

// listenSocket creates the root-only socket, replacing a stale one.
func listenSocket(path string) (net.Listener, error) {
	if c, err := net.Dial("unix", path); err == nil {
		c.Close()
		return nil, fmt.Errorf("another fbbackup server is listening on %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}

var errNoServer = errors.New("no server")

// submit hands a request to the running server.
func submit(ctx context.Context, socket string, req engine.Request) (int64, error) {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return 0, errNoServer
	}
	conn.Close()
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	var path string
	var body any
	switch {
	case req.Kind == store.KindVerify:
		path = fmt.Sprintf("/api/v1/backups/%d/verify", req.Backups[0])
	case req.PlanID > 0:
		path = fmt.Sprintf("/api/v1/plans/%d/run", req.PlanID)
	default:
		path = "/api/v1/backups/run"
		body = map[string]any{"databases": req.Databases, "destinations": req.Destinations}
	}
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			return 0, err
		}
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://fbbackup"+path, &payload)
	if err != nil {
		return 0, err
	}
	res, err := client.Do(r)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	var out struct {
		JobID int64  `json:"job_id"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("server answered %s", res.Status)
	}
	if res.StatusCode != http.StatusAccepted {
		return 0, errors.New(out.Error)
	}
	return out.JobID, nil
}

// runJob asks the server to run a request and waits for it, or runs it in this
// process when no server is up.
func runJob(ctx context.Context, a *app.App, req engine.Request, stdout io.Writer, fail func(error) int) int {
	id, err := submit(ctx, a.Engine.Cfg.SocketPath(), req)
	if errors.Is(err, errNoServer) {
		j, err := a.Engine.RunNow(ctx, req)
		if err != nil {
			return fail(err)
		}
		if err := a.Store.Audit(store.AuditEntry{Actor: "cli", Action: "job.run", Details: fmt.Sprintf("job %d (%s), server down", j.ID, j.Kind)}); err != nil {
			return fail(err)
		}
		return report(a, j, stdout)
	}
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "job %d sent to the server\n", id)
	for {
		j, err := a.Store.Job(id)
		if err != nil {
			return fail(err)
		}
		if store.Finished(j.Status) {
			return report(a, j, stdout)
		}
		select {
		case <-ctx.Done():
			return fail(fmt.Errorf("stopped waiting; job %d continues on the server", id))
		case <-time.After(300 * time.Millisecond):
		}
	}
}
