// Package storage keeps files (nightly books, backups, later statement PDFs and audio) in
// Cloudflare R2, or in a local directory when R2 is not configured (development).
package storage

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type Store interface {
	Put(ctx context.Context, key string, data []byte) error
}

// Local writes under a directory.
type Local struct{ Dir string }

func (l Local) Put(_ context.Context, key string, data []byte) error {
	if strings.Contains(key, "..") {
		return fmt.Errorf("bad key %q", key)
	}
	p := filepath.Join(l.Dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o600)
}

// R2 writes to a Cloudflare R2 bucket through its S3-compatible API.
type R2 struct {
	client *s3.Client
	bucket string
}

func NewR2(accountID, accessKey, secretKey, bucket string) *R2 {
	c := s3.New(s3.Options{
		Region:       "auto",
		BaseEndpoint: aws.String(fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID)),
		Credentials:  credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
	})
	return &R2{client: c, bucket: bucket}
}

func (r *R2) Put(ctx context.Context, key string, data []byte) error {
	_, err := r.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(r.bucket), Key: aws.String(key), Body: bytes.NewReader(data),
	})
	return err
}

// FromEnv picks R2 when R2_BUCKET is set, else a local directory.
func FromEnv() Store {
	if b := os.Getenv("R2_BUCKET"); b != "" {
		return NewR2(os.Getenv("R2_ACCOUNT_ID"), os.Getenv("R2_ACCESS_KEY_ID"), os.Getenv("R2_SECRET_ACCESS_KEY"), b)
	}
	dir := os.Getenv("LOCAL_STORE_DIR")
	if dir == "" {
		dir = "var/objects"
	}
	return Local{Dir: dir}
}

// Presigner hands out short-lived download links, so large files (the app's APK) go straight from
// the bucket to the phone instead of through the backend.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

func (r *R2) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s3.NewPresignClient(r.client).PresignGetObject(ctx,
		&s3.GetObjectInput{Bucket: aws.String(r.bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}
