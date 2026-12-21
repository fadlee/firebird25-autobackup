package dest

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

func TestLocal(t *testing.T) {
	ctx := context.Background()
	l := Local{Root: t.TempDir() + "/made"}
	if err := l.Test(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Put(ctx, "db/x.gz", strings.NewReader("data"), 4, Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Put(ctx, "db/x.gz", strings.NewReader("other"), 5, Meta{}); err == nil {
		t.Fatal("must not overwrite")
	}
	if ok, err := l.Exists(ctx, "db/x.gz"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	r, _ := l.Open(ctx, "db/x.gz")
	b, _ := io.ReadAll(r)
	r.Close()
	if string(b) != "data" {
		t.Fatal(string(b))
	}
	if err := l.Put(ctx, "short", strings.NewReader("ab"), 5, Meta{}); err == nil {
		t.Fatal("short copy must fail")
	}
	objs, err := l.List(ctx, "")
	if err != nil || len(objs) != 1 || objs[0].Key != "db/x.gz" {
		t.Fatal(objs, err)
	}
	for _, bad := range []string{"../x", "/etc/passwd", "a/../../x", ""} {
		if err := l.Delete(ctx, bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	if err := l.Delete(ctx, "db/x.gz"); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete(ctx, "db/x.gz"); err != nil {
		t.Fatal("deleting a missing file is fine")
	}
	entries, _ := os.ReadDir(l.Root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fbbackup") {
			t.Error("leftover", e.Name())
		}
	}
}
