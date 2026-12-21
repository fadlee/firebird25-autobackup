package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestServeAndCLIThroughSocket(t *testing.T) {
	dir := env(t)
	// Unix socket paths are limited to about 100 bytes.
	state, err := os.MkdirTemp("/tmp", "fbb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	t.Setenv("BACKUP_STATE_DIR", state)
	t.Setenv("BACKUP_UI_ENABLED", "false")
	os.WriteFile(dir+"/data/mydb.fdb", []byte("data"), 0o600)

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- serve(ctx) }()
	sock := state + "/fbbackup.sock"
	for i := 0; ; i++ {
		if info, err := os.Stat(sock); err == nil {
			if info.Mode().Perm() != 0o600 {
				t.Error("socket mode", info.Mode())
			}
			break
		}
		if i > 200 {
			t.Fatal("no socket")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The queue waits for a database server on 3050; none runs here, so give
	// the job one.
	ln := fakeServer(t)
	defer ln()

	code, out := cli("run", "--plan", "default")
	if code != exitOK || !strings.Contains(out, "sent to the server") {
		t.Fatal(code, out)
	}
	if code, out = cli("run", "--db", "mydb.fdb"); code != exitOK {
		t.Fatal(code, out)
	}
	stop()
	select {
	case err := <-done:
		if err != nil && err != http.ErrServerClosed {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func TestServeNeedsCredentials(t *testing.T) {
	env(t)
	t.Setenv("BACKUP_UI_PASSWORD", "")
	t.Setenv("BACKUP_API_PASSWORD", "")
	t.Setenv("BACKUP_API_TOKEN", "")
	t.Setenv("BACKUP_UI_ENABLED", "true")
	if err := serve(context.Background()); err == nil || !strings.Contains(err.Error(), "BACKUP_UI_PASSWORD") {
		t.Fatal(err)
	}
}

// fakeServer listens where Firebird would, unless something already does.
func fakeServer(t *testing.T) func() {
	ln, err := net.Listen("tcp", "127.0.0.1:3050")
	if err != nil {
		return func() {}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return func() { ln.Close() }
}
