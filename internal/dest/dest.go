// Package dest implements the places backups are delivered to.
package dest

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrUnsupported is returned by operations a kind does not have.
var ErrUnsupported = errors.New("not supported by this destination")

// Meta is stored with an object where the destination supports it.
type Meta struct {
	SHA256   string
	Database string
	Plan     string
	JobID    int64
}

// Object is one stored file.
type Object struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Destination stores objects under slash-separated keys.
type Destination interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, meta Meta) error
	Exists(ctx context.Context, key string) (bool, error)
	List(ctx context.Context, prefix string) ([]Object, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Delete removes key. A missing object is not an error.
	Delete(ctx context.Context, key string) error
	// Test writes, reads and deletes a small probe object.
	Test(ctx context.Context) error
	FreeSpace() (free, total int64, ok bool)
}
