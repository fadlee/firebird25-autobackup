package discovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanAndBaseName(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"b.fdb", "a.BJDB", "a.fdb", "c.BJDB", "notes.txt", "x.FDB"} {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	os.Mkdir(filepath.Join(dir, "sub.fdb"), 0o700)
	dbs, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range dbs {
		names = append(names, d.Name)
	}
	if len(names) != 4 || names[0] != "a.BJDB" || names[3] != "c.BJDB" {
		t.Fatal(names)
	}
	for db, want := range map[string]string{"a.fdb": "a", "a.BJDB": "a_BJDB", "c.BJDB": "c", "b.fdb": "b"} {
		if got := BaseName(db, dbs); got != want {
			t.Errorf("%s: %s", db, got)
		}
	}
	if d, err := Scan(dir + "/nope"); err != nil || d != nil {
		t.Fatal(d, err)
	}
}
