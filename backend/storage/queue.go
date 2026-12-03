package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Reader reads, lists and removes objects. The email intake uses it to drain mail the Worker parked
// in mail/pending/ (with its envelope as object metadata) and to re-read attachments for retries.
type Reader interface {
	Get(ctx context.Context, key string) (data []byte, meta map[string]string, err error)
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

// ErrNotFound is returned by Get for a missing key.
var ErrNotFound = errors.New("object not found")

// Local keeps metadata in a sidecar file "<key>.meta.json".
const localMeta = ".meta.json"

func (l Local) path(key string) (string, error) {
	if strings.Contains(key, "..") || strings.HasPrefix(key, "/") {
		return "", errors.New("bad key " + key)
	}
	return filepath.Join(l.Dir, filepath.FromSlash(key)), nil
}

// PutMeta writes an object with metadata (used by tests and local development in place of the
// Worker's R2 put).
func (l Local) PutMeta(ctx context.Context, key string, data []byte, meta map[string]string) error {
	if err := l.Put(ctx, key, data); err != nil {
		return err
	}
	p, _ := l.path(key)
	b, _ := json.Marshal(meta)
	return os.WriteFile(p+localMeta, b, 0o600)
}

func (l Local) Get(_ context.Context, key string) ([]byte, map[string]string, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	meta := map[string]string{}
	if b, err := os.ReadFile(p + localMeta); err == nil {
		json.Unmarshal(b, &meta)
	}
	return data, meta, nil
}

func (l Local) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(l.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || strings.HasSuffix(p, localMeta) {
			return nil
		}
		rel, err := filepath.Rel(l.Dir, p)
		if err != nil {
			return err
		}
		if key := filepath.ToSlash(rel); strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

func (l Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	os.Remove(p + localMeta)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (r *R2) Get(ctx context.Context, key string) ([]byte, map[string]string, error) {
	out, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(r.bucket), Key: aws.String(key)})
	if err != nil {
		var nf interface{ ErrorCode() string }
		if errors.As(err, &nf) && nf.ErrorCode() == "NoSuchKey" {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	return data, out.Metadata, err
}

// List returns up to a few thousand keys under prefix; callers drain queues, which stay short.
func (r *R2) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	var token *string
	for range 10 {
		out, err := r.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(r.bucket),
			Prefix: aws.String(prefix), ContinuationToken: token})
		if err != nil {
			return keys, err
		}
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	return keys, nil
}

func (r *R2) Delete(ctx context.Context, key string) error {
	_, err := r.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(r.bucket), Key: aws.String(key)})
	return err
}
