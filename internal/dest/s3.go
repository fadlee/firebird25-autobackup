package dest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config describes an S3-compatible bucket.
type S3Config struct {
	Endpoint  string // host[:port]
	Region    string
	Bucket    string
	Prefix    string
	PathStyle bool
	TLS       bool
	AccessKey string
	SecretKey string
}

// S3 stores objects in a bucket. Keys include the configured prefix.
type S3 struct {
	client *minio.Client
	cfg    S3Config
}

// NewS3 does not contact the server.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3 needs endpoint, bucket, access key and secret key")
	}
	lookup := minio.BucketLookupDNS
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:       cfg.TLS,
		Region:       cfg.Region,
		BucketLookup: lookup,
		// Retries are handled by the caller with its own backoff.
		MaxRetries: 2,
	})
	if err != nil {
		return nil, fmt.Errorf("S3 configuration: %w", err)
	}
	return &S3{client: client, cfg: cfg}, nil
}

// Put uploads r, using multipart for large files.
func (s *S3) Put(ctx context.Context, key string, r io.Reader, size int64, meta Meta) error {
	user := map[string]string{}
	if meta.SHA256 != "" {
		user["sha256"] = meta.SHA256
		user["database"] = url.PathEscape(meta.Database)
		user["plan"] = url.PathEscape(meta.Plan)
		user["job"] = fmt.Sprint(meta.JobID)
	}
	_, err := s.client.PutObject(ctx, s.cfg.Bucket, key, r, size, minio.PutObjectOptions{
		ContentType:  "application/octet-stream",
		UserMetadata: user,
	})
	return err
}

// Exists reports whether key is stored.
func (s *S3) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.client.StatObject(ctx, s.cfg.Bucket, key, minio.StatObjectOptions{})
	if err == nil {
		return true, nil
	}
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return false, nil
	}
	return false, err
}

// List returns the objects whose key starts with prefix.
func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out []Object
	for o := range s.client.ListObjects(ctx, s.cfg.Bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out = append(out, Object{Key: o.Key, Size: o.Size, ModTime: o.LastModified})
	}
	return out, nil
}

// Open streams an object.
func (s *S3) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	o, err := s.client.GetObject(ctx, s.cfg.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	// GetObject is lazy; Stat surfaces a missing key now.
	if _, err := o.Stat(); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

// PresignGet returns a temporary download URL.
func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	params := url.Values{}
	params.Set("response-content-disposition", fmt.Sprintf("attachment; filename=%q", path.Base(key)))
	u, err := s.client.PresignedGetObject(ctx, s.cfg.Bucket, key, ttl, params)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// Delete removes an object.
func (s *S3) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.cfg.Bucket, key, minio.RemoveObjectOptions{})
}

// Test round-trips a probe object under the prefix.
func (s *S3) Test(ctx context.Context) error {
	return probe(ctx, s, strings.Trim(s.cfg.Prefix, "/"))
}

// FreeSpace is unknown for object storage.
func (s *S3) FreeSpace() (int64, int64, bool) { return 0, 0, false }
