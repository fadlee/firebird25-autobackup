package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// jobLog sends the log of a job, or follows it as server-sent events. The path
// comes from the job row, never from the request.
func (s *Server) jobLog(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	var j store.Job
	if err == nil {
		j, err = s.App.Store.Job(id)
	}
	if err != nil {
		s.apiError(w, err)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if j.LogPath == "" {
			return
		}
		f, err := os.Open(j.LogPath)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			s.apiError(w, err)
			return
		}
		defer f.Close()
		_, _ = io.Copy(w, f)
		return
	}
	s.follow(w, r, id)
}

// follow streams complete lines until the job is finished and fully sent.
func (s *Server) follow(w http.ResponseWriter, r *http.Request, id int64) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	var pending []byte
	buf := make([]byte, 32<<10)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		// Read the status first: what was written before it finished is then
		// certainly in the file.
		j, err := s.App.Store.Job(id)
		if err != nil {
			return
		}
		if f == nil && j.LogPath != "" {
			f, _ = os.Open(j.LogPath)
		}
		for f != nil {
			n, err := f.Read(buf)
			pending = append(pending, buf[:n]...)
			for {
				i := bytes.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				line := strings.ReplaceAll(string(pending[:i]), "\r", "")
				if _, werr := fmt.Fprintf(w, "data: %s\n\n", line); werr != nil {
					return
				}
				pending = pending[i+1:]
			}
			if err != nil || n == 0 {
				break
			}
		}
		if store.Finished(j.Status) {
			fmt.Fprintf(w, "event: done\ndata: %s\n\n", j.Status)
			_ = rc.Flush()
			return
		}
		fmt.Fprint(w, ": waiting\n\n")
		if rc.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

// download streams a local backup or redirects to a temporary S3 URL.
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.apiError(w, err)
		return
	}
	d, err := s.App.Download(r.Context(), id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = fmt.Errorf("the file is missing from the destination: %w", store.ErrNotFound)
		}
		s.apiError(w, err)
		return
	}
	s.audit(r, "backup.download", d.Name, "")
	if d.URL != "" {
		http.Redirect(w, r, d.URL, http.StatusFound)
		return
	}
	defer d.Stream.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.Name}))
	w.Header().Set("Content-Length", strconv.FormatInt(d.Size, 10))
	_, _ = io.Copy(w, d.Stream)
}
