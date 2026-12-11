package backup

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeS3 serves just enough of the S3 API for the bucket client: put, get
// and list objects, path-style. Every request must be signed with keyID.
type fakeS3 struct {
	mu       sync.Mutex
	bucket   string
	keyID    string
	objs     map[string][]byte
	unsigned int
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="+f.keyID+"/") {
		f.unsigned++
		http.Error(w, "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>", http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`)
		return
	}
	switch {
	case r.Method == http.MethodPut && key != "":
		data, _ := io.ReadAll(r.Body)
		f.objs[key] = data
		w.Header().Set("ETag", `"etag"`)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		type content struct {
			Key          string
			Size         int64
			LastModified string
			ETag         string
		}
		res := struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			Name        string
			Prefix      string
			KeyCount    int
			MaxKeys     int
			IsTruncated bool
			Contents    []content
		}{Name: f.bucket, Prefix: r.URL.Query().Get("prefix"), MaxKeys: 1000}
		var keys []string
		for k := range f.objs {
			if strings.HasPrefix(k, res.Prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			res.Contents = append(res.Contents, content{k, int64(len(f.objs[k])), time.Now().UTC().Format(time.RFC3339), `"etag"`})
		}
		res.KeyCount = len(keys)
		w.Header().Set("Content-Type", "application/xml")
		xml.NewEncoder(w).Encode(res)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && key != "":
		data, ok := f.objs[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "application/gzip")
		if r.Method == http.MethodGet {
			w.Write(data)
		}
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

func TestS3(t *testing.T) {
	fake := &fakeS3{bucket: "backups", keyID: "KEYID", objs: map[string][]byte{}}
	srv := httptest.NewTLSServer(fake)
	defer srv.Close()
	testTransport = srv.Client().Transport
	defer func() { testTransport = nil }()
	ctx := context.Background()

	b, err := OpenS3(srv.URL, "auto", "backups", "KEYID", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "cairn/settings/a.json.gz", []byte("first")); err != nil {
		t.Fatal(err)
	}
	b.Put(ctx, "cairn/settings/b.json.gz", []byte("second!"))
	b.Put(ctx, "elsewhere/c", []byte("x"))
	objs, err := b.List(ctx, "cairn/settings/")
	if err != nil || len(objs) != 2 || objs[1].Name != "cairn/settings/b.json.gz" || objs[1].Size != 7 {
		t.Fatalf("list: %+v %v", objs, err)
	}
	if latest, _ := Latest(ctx, b, "cairn/settings/"); latest != "cairn/settings/b.json.gz" {
		t.Errorf("latest %q", latest)
	}
	if data, err := b.Get(ctx, "cairn/settings/a.json.gz"); err != nil || string(data) != "first" {
		t.Errorf("get: %q %v", data, err)
	}
	if _, err := b.Get(ctx, "cairn/settings/nope"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("get missing: %v", err)
	}
	if fake.unsigned != 0 {
		t.Errorf("%d unsigned requests", fake.unsigned)
	}

	// Wrong key or bucket: the S3 error comes through.
	bad, _ := OpenS3(srv.URL, "auto", "backups", "WRONG", "secret")
	if err := bad.Put(ctx, "x", []byte("x")); err == nil || !strings.Contains(err.Error(), "Access Denied") {
		t.Errorf("wrong key: %v", err)
	}
	other, _ := OpenS3(srv.URL, "auto", "nope", "KEYID", "secret")
	if err := other.Put(ctx, "x", []byte("x")); err == nil || !strings.Contains(err.Error(), "bucket does not exist") {
		t.Errorf("wrong bucket: %v", err)
	}
}
