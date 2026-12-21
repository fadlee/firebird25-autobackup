// Package discovery lists the databases in the Firebird data folder.
package discovery

import (
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// Database is one database file.
type Database struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// IsDatabase applies the same name rule as the v1 script.
func IsDatabase(name string) bool {
	return strings.HasSuffix(name, ".fdb") || strings.HasSuffix(name, ".BJDB")
}

// Scan reads dir, not recursively. A missing dir has no databases.
func Scan(dir string) ([]Database, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Database
	for _, e := range entries {
		if e.IsDir() || !IsDatabase(e.Name()) {
			continue
		}
		info, err := os.Stat(dir + string(os.PathSeparator) + e.Name())
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, Database{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// BaseName is the name used for backup files of db. It is db without its
// extension, except when two databases would share it: then only the .fdb
// keeps the short form, so their backups never overwrite each other.
func BaseName(db string, all []Database) string {
	trim := func(n string) string {
		if i := strings.LastIndexByte(n, '.'); i > 0 {
			return n[:i]
		}
		return n
	}
	base := trim(db)
	if strings.HasSuffix(db, ".fdb") {
		return base
	}
	for _, d := range all {
		if d.Name != db && trim(d.Name) == base {
			return base + "_" + strings.TrimPrefix(db[len(base):], ".")
		}
	}
	return base
}
