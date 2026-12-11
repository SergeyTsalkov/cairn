package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"cairn/internal/config"
)

// testTransport, if set, is used for every connection (tests only).
var testTransport http.RoundTripper

// Object is a file in the bucket.
type Object struct {
	Name     string
	Size     int64
	Modified time.Time
}

// Bucket is where backups go.
type Bucket interface {
	Put(ctx context.Context, name string, data []byte) error
	Get(ctx context.Context, name string) ([]byte, error)
	// List returns the objects whose names start with prefix, by name.
	List(ctx context.Context, prefix string) ([]Object, error)
}

// S3 is an S3-compatible bucket: Cloudflare R2, AWS S3, MinIO and others.
type S3 struct {
	client *minio.Client
	bucket string
}

// NewS3 connects to the bucket in c. It doesn't contact the server.
func NewS3(c config.Backup) (*S3, error) {
	return OpenS3(c.Endpoint, c.Region, c.Bucket, c.AccessKeyID, c.SecretAccessKey)
}

// OpenS3 connects to a bucket. It doesn't contact the server.
func OpenS3(endpoint, region, bucket, keyID, secret string) (*S3, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad endpoint %q", endpoint)
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(keyID, secret, ""),
		Secure:    u.Scheme == "https",
		Region:    region,
		Transport: testTransport,
	})
	if err != nil {
		return nil, err
	}
	return &S3{client: client, bucket: bucket}, nil
}

func (s *S3) Put(ctx context.Context, name string, data []byte) error {
	_, err := s.client.PutObject(ctx, s.bucket, name, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/gzip"})
	return err
}

func (s *S3) Get(ctx context.Context, name string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	return io.ReadAll(obj)
}

func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	for o := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out = append(out, Object{Name: o.Key, Size: o.Size, Modified: o.LastModified})
	}
	sortObjects(out)
	return out, nil
}

func sortObjects(o []Object) { sort.Slice(o, func(i, j int) bool { return o[i].Name < o[j].Name }) }

// PutStream uploads size bytes from r.
func (s *S3) PutStream(ctx context.Context, name string, r io.Reader, size int64, contentType string) error {
	_, err := s.client.PutObject(ctx, s.bucket, name, r, size, minio.PutObjectOptions{ContentType: contentType})
	return err
}
