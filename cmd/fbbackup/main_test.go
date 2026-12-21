package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// env points the CLI at a scratch server with a fake gbak.
func env(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"data", "prefix/bin"} {
		os.MkdirAll(filepath.Join(dir, d), 0o755)
	}
	os.WriteFile(dir+"/prefix/bin/gbak", []byte("#!/bin/sh\nfor a; do in=$out; out=$a; done\ncat \"$in\" > \"$out\"\n"), 0o755)
	for k, v := range map[string]string{
		"FB_PREFIX": dir + "/prefix", "FB_DATA_DIR": dir + "/data", "FB_BACKUP_DIR": dir + "/backups",
		"BACKUP_STATE_DIR": dir + "/state", "BACKUP_PASSWORD": "pw", "BACKUP_USER": "SYSDBA",
		"BACKUP_CRON": "0 */6 * * *", "BACKUP_RETENTION_DAYS": "3", "BACKUP_DATABASES": "", "TZ": "Asia/Jakarta",
		"BACKUP_SECRET_KEY": "",
	} {
		t.Setenv(k, v)
	}
	return dir
}

func cli(args ...string) (int, string) {
	var out bytes.Buffer
	code := run(args, &out, &out)
	return code, out.String()
}

func TestRunListJobs(t *testing.T) {
	dir := env(t)
	os.WriteFile(dir+"/data/mydb.fdb", []byte("data"), 0o600)

	code, out := cli("run", "--plan", "default")
	if code != exitOK || !strings.Contains(out, "mydb.fdb") {
		t.Fatal(code, out)
	}
	files, _ := filepath.Glob(dir + "/backups/mydb_*.fbk.gz")
	if len(files) != 1 {
		t.Fatal(files)
	}
	if code, out = cli("run", "--db", "mydb.fdb"); code != exitOK {
		t.Fatal(code, out)
	}
	if code, out = cli("run", "--db", "gone.fdb"); code != exitFailed {
		t.Fatal(code, out)
	}
	if code, out = cli("list", "--db", "mydb.fdb"); code != 0 || strings.Count(out, "local") != 2 {
		t.Fatal(code, out)
	}
	if code, out = cli("jobs"); code != 0 || !strings.Contains(out, "succeeded") || !strings.Contains(out, "default") {
		t.Fatal(code, out)
	}
	if code, out = cli("verify", "--backup", "1"); code != exitOK {
		t.Fatal(code, out)
	}
	for _, bad := range [][]string{{}, {"nope"}, {"run"}, {"run", "--plan", "x"}, {"run", "--db", "mydb.fdb", "--dest", "nope"}, {"verify"}} {
		if code, _ := cli(bad...); code != exitFailed {
			t.Error(bad, code)
		}
	}
}
