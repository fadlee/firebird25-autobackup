package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/fadlee/firebird25-autobackup/internal/engine"
	"github.com/fadlee/firebird25-autobackup/internal/store"
)

// DestinationInput is the destination form. Empty keys keep the saved ones.
type DestinationInput struct {
	ID        int64            `json:"-"`
	Name      string           `json:"name"`
	Kind      string           `json:"kind"`
	Config    store.DestConfig `json:"config"`
	AccessKey string           `json:"access_key,omitempty"`
	SecretKey string           `json:"secret_key,omitempty"`
}

// within reports whether path is dir or below it, following symlinks of the
// parts that exist.
func within(path, dir string) bool {
	resolve := func(p string) string {
		p = filepath.Clean(p)
		rest := ""
		for {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				return filepath.Join(r, rest)
			}
			parent := filepath.Dir(p)
			if parent == p {
				return filepath.Join(p, rest)
			}
			rest = filepath.Join(filepath.Base(p), rest)
			p = parent
		}
	}
	rel, err := filepath.Rel(resolve(dir), resolve(path))
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// buildDestination validates the input and returns the row to store.
func (a *App) buildDestination(in DestinationInput) (store.Destination, error) {
	d := store.Destination{ID: in.ID, Name: strings.TrimSpace(in.Name), Kind: in.Kind, Config: in.Config}
	if d.Name == "" || len(d.Name) > 100 {
		return d, invalid("the destination needs a name of at most 100 characters")
	}
	rows, err := a.Store.Destinations()
	if err != nil {
		return d, err
	}
	for _, r := range rows {
		if r.ID != in.ID && strings.EqualFold(r.Name, d.Name) {
			return d, invalid("a destination named %q already exists", r.Name)
		}
	}
	if in.ID > 0 {
		old, err := a.Store.Destination(in.ID)
		if err != nil {
			return d, err
		}
		if old.Kind != d.Kind {
			return d, invalid("the kind of a destination cannot change")
		}
		d.Secret = old.Secret
		d.Config.Flat = old.Config.Flat
	} else {
		d.Config.Flat = false
	}

	switch d.Kind {
	case "local":
		p := strings.TrimSpace(d.Config.Path)
		if !filepath.IsAbs(p) {
			return d, invalid("the folder must be an absolute path")
		}
		p = filepath.Clean(p)
		if p == "/" {
			return d, invalid("the root folder cannot be a destination")
		}
		if within(p, a.Engine.Cfg.DataDir) || within(p, a.Engine.StagingDir()) {
			return d, invalid("the folder must not be inside the database or staging folder")
		}
		d.Config = store.DestConfig{Path: p, Flat: d.Config.Flat}
	case "s3":
		c := d.Config
		c.Path, c.Flat = "", false
		c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
		if rest, ok := strings.CutPrefix(c.Endpoint, "https://"); ok {
			c.Endpoint, c.TLS = rest, true
		} else if rest, ok := strings.CutPrefix(c.Endpoint, "http://"); ok {
			c.Endpoint, c.TLS = rest, false
		}
		c.Bucket, c.Region = strings.TrimSpace(c.Bucket), strings.TrimSpace(c.Region)
		c.Prefix = strings.Trim(strings.TrimSpace(c.Prefix), "/")
		if c.Endpoint == "" || strings.Contains(c.Endpoint, "/") || c.Bucket == "" {
			return d, invalid("S3 needs an endpoint (host, without a path) and a bucket")
		}
		for _, part := range strings.Split(c.Prefix, "/") {
			if part == "." || part == ".." {
				return d, invalid("the prefix must not contain . or ..")
			}
		}
		d.Config = c
		if !a.Engine.Box.Ready() {
			return d, invalid("BACKUP_SECRET_KEY is not set, so S3 destinations cannot be saved. Set a 32-byte key (for example: openssl rand -base64 32) and restart the container")
		}
		if (in.AccessKey == "") != (in.SecretKey == "") {
			return d, invalid("enter both the access key and the secret key")
		}
		if in.AccessKey != "" {
			plain, err := json.Marshal(engine.S3Secret{AccessKey: strings.TrimSpace(in.AccessKey), SecretKey: strings.TrimSpace(in.SecretKey)})
			if err != nil {
				return d, err
			}
			if d.Secret, err = a.Engine.Box.Seal(plain); err != nil {
				return d, err
			}
		}
		if len(d.Secret) == 0 {
			return d, invalid("enter the access key and the secret key")
		}
	default:
		return d, invalid(`the kind must be "local" or "s3"`)
	}
	return d, nil
}

// TestDestination round-trips a probe object with the given settings.
func (a *App) TestDestination(ctx context.Context, in DestinationInput) error {
	d, err := a.buildDestination(in)
	if err != nil {
		return err
	}
	return a.testRow(ctx, d)
}

func (a *App) testRow(ctx context.Context, d store.Destination) error {
	client, err := a.Engine.OpenDestination(d)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := client.Test(ctx); err != nil {
		return invalid("connection test failed: %v", err)
	}
	return nil
}

// SaveDestination creates or updates. A new destination must pass the
// connection test.
func (a *App) SaveDestination(ctx context.Context, in DestinationInput) (store.Destination, error) {
	d, err := a.buildDestination(in)
	if err != nil {
		return d, err
	}
	if in.ID == 0 {
		if err := a.testRow(ctx, d); err != nil {
			return d, err
		}
	}
	return d, a.Store.SaveDestination(&d)
}

// DeleteDestination refuses while plans use it. Its files and catalog rows
// stay, orphaned.
func (a *App) DeleteDestination(id int64) error {
	plans, err := a.Store.DestinationPlans(id)
	if err != nil {
		return err
	}
	if len(plans) > 0 {
		return invalid("still used by: %s", strings.Join(plans, ", "))
	}
	return a.Store.DeleteDestination(id)
}
