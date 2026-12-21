package dest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"path"
)

func probe(ctx context.Context, d Destination, prefix string) error {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	key := path.Join(prefix, ".fbbackup-probe-"+hex.EncodeToString(b))
	body := []byte("fbbackup connection test\n")
	if err := d.Put(ctx, key, bytes.NewReader(body), int64(len(body)), Meta{}); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	r, err := d.Open(ctx, key)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	got, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if !bytes.Equal(got, body) {
		return fmt.Errorf("read: probe content differs")
	}
	if err := d.Delete(ctx, key); err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	return nil
}
