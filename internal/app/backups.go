package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/discovery"
	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// DeleteBackup removes the object from its destination and marks the row.
func (a *App) DeleteBackup(ctx context.Context, id int64) (store.Backup, error) {
	b, err := a.Store.Backup(id)
	if err != nil {
		return b, err
	}
	if !b.DeletedAt.IsZero() {
		return b, store.ErrNotFound
	}
	row, err := a.Store.Destination(b.DestinationID)
	if err != nil {
		return b, err
	}
	if !row.DeletedAt.IsZero() {
		return b, invalid("the destination %q was deleted; remove its files by hand", row.Name)
	}
	d, err := a.Engine.OpenDestination(row)
	if err != nil {
		return b, err
	}
	return b, a.Engine.RemoveBackup(ctx, d, b)
}

// Download says how to fetch a backup: either a temporary URL or a stream.
type Download struct {
	Name   string
	URL    string
	Size   int64
	Stream io.ReadCloser
}

// Download opens a cataloged backup. The key always comes from the catalog,
// never from the request.
func (a *App) Download(ctx context.Context, id int64) (Download, error) {
	var out Download
	b, err := a.Store.Backup(id)
	if err != nil {
		return out, err
	}
	if !b.DeletedAt.IsZero() {
		return out, store.ErrNotFound
	}
	row, err := a.Store.Destination(b.DestinationID)
	if err != nil {
		return out, err
	}
	if !row.DeletedAt.IsZero() {
		return out, invalid("the destination %q was deleted", row.Name)
	}
	d, err := a.Engine.OpenDestination(row)
	if err != nil {
		return out, err
	}
	out.Name, out.Size = path.Base(b.Key), b.Size
	if row.Kind == "s3" {
		out.URL, err = d.PresignGet(ctx, b.Key, 15*time.Minute)
		return out, err
	}
	out.Stream, err = d.Open(ctx, b.Key)
	return out, err
}

// RestoreCommand is what the admin can paste to restore a backup to a new file.
func (a *App) RestoreCommand(b store.Backup) string {
	name := path.Base(b.Key)
	raw := strings.TrimSuffix(name, ".gz")
	base := strings.TrimSuffix(raw, ".fbk")
	if i := legacyName.FindStringSubmatch(name); i != nil {
		base = i[1]
	}
	ext := ".fdb"
	if strings.HasSuffix(b.Database, ".BJDB") {
		ext = ".BJDB"
	}
	return "gunzip -c " + shellQuote(name) + " > " + shellQuote("/tmp/"+raw) + "\n" +
		"gbak -c -user SYSDBA -password '<password>' " + shellQuote("/tmp/"+raw) + " " +
		shellQuote(path.Join(a.Engine.Cfg.DataDir, base+"_restored"+ext))
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

func shellQuote(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var legacyName = regexp.MustCompile(`^(.+)_(\d{8}_\d{6})\.fbk\.gz$`)

// LegacyFile is an uncataloged backup found in a local destination.
type LegacyFile struct {
	Key       string    `json:"key"`
	Database  string    `json:"database"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// ScanLegacy lists the files of a local destination that look like backups and
// are not in the catalog.
func (a *App) ScanLegacy(ctx context.Context, destID int64, loc *time.Location) ([]LegacyFile, error) {
	row, err := a.Store.Destination(destID)
	if err != nil {
		return nil, err
	}
	if row.Kind != "local" || !row.DeletedAt.IsZero() {
		return nil, invalid("legacy import works on local destinations only")
	}
	d, err := a.Engine.OpenDestination(row)
	if err != nil {
		return nil, err
	}
	objects, err := d.List(ctx, "")
	if err != nil {
		return nil, err
	}
	present, err := a.Engine.Databases()
	if err != nil {
		return nil, err
	}
	byBase := map[string]string{}
	for _, db := range present {
		byBase[discovery.BaseName(db.Name, present)] = db.Name
	}
	rows, err := a.Store.Backups(store.BackupFilter{DestinationID: destID})
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, b := range rows {
		known[b.Key] = true
	}
	out := []LegacyFile{}
	for _, o := range objects {
		if known[o.Key] || (row.Config.Flat && strings.Contains(o.Key, "/")) {
			continue
		}
		m := legacyName.FindStringSubmatch(path.Base(o.Key))
		if m == nil {
			continue
		}
		t, err := time.ParseInLocation(engine.TimestampLayout, m[2], loc)
		if err != nil {
			continue
		}
		db := byBase[m[1]]
		if db == "" {
			db = m[1] + ".fdb"
		}
		out = append(out, LegacyFile{Key: o.Key, Database: db, Size: o.Size, CreatedAt: t})
	}
	return out, nil
}

// ImportLegacy adds those files to the catalog under a plan, from where the
// plan's retention applies to them.
func (a *App) ImportLegacy(ctx context.Context, destID, planID int64) (int, error) {
	plan, err := a.Store.Plan(planID)
	if err != nil {
		return 0, err
	}
	used := false
	for _, d := range plan.Destinations {
		used = used || d.DestinationID == destID
	}
	if !used {
		return 0, invalid("plan %q does not use this destination", plan.Name)
	}
	files, err := a.ScanLegacy(ctx, destID, a.Engine.Location(&plan))
	if err != nil {
		return 0, err
	}
	row, err := a.Store.Destination(destID)
	if err != nil {
		return 0, err
	}
	d, err := a.Engine.OpenDestination(row)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		r, err := d.Open(ctx, f.Key)
		if err != nil {
			return n, err
		}
		h := sha256.New()
		size, err := io.Copy(h, r)
		r.Close()
		if err != nil {
			return n, err
		}
		b := store.Backup{PlanID: planID, Database: f.Database, DestinationID: destID, Key: f.Key, Size: size,
			SHA256: hex.EncodeToString(h.Sum(nil)), CreatedAt: f.CreatedAt, Imported: true}
		if err := a.Store.AddBackup(&b); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// PendingLegacy counts the legacy backups waiting in the default destination,
// until they are imported or the notice is dismissed.
func (a *App) PendingLegacy(ctx context.Context) (count int, destID int64) {
	if a.Store.Setting(setLegacyDismissed, "") != "" {
		return 0, 0
	}
	rows, err := a.Store.Destinations()
	if err != nil {
		return 0, 0
	}
	for _, d := range rows {
		if d.Kind == "local" && d.Config.Flat {
			files, err := a.ScanLegacy(ctx, d.ID, a.Engine.Location(nil))
			if err != nil {
				return 0, 0
			}
			return len(files), d.ID
		}
	}
	return 0, 0
}

// DismissLegacy hides the notice.
func (a *App) DismissLegacy() error { return a.Store.SetSetting(setLegacyDismissed, "1") }
