package objectstore

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kserksi/Pebril/internal/config"
)

type delayedObject struct {
	header, body time.Duration
}

func (s delayedObject) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-time.After(s.header):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	body := &delayedObjectBody{Reader: strings.NewReader("abcde"), ctx: r.Context(), delay: s.body}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Length": {"5"}},
		ContentLength: 5, Body: body, Request: r,
	}, nil
}

type delayedObjectBody struct {
	*strings.Reader
	ctx   context.Context
	delay time.Duration
}

func (b *delayedObjectBody) Read(p []byte) (int, error) {
	select {
	case <-time.After(b.delay):
		return b.Reader.Read(p[:min(len(p), 1)])
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (*delayedObjectBody) Close() error { return nil }

func TestRemoteDownloadDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		header, body, limit, elapsed time.Duration
		success                      bool
	}{
		{"continuous", 0, 8, 300, 40, true},
		{"headers", 31, 0, 300, 30, false},
		{"stalled", 0, 16, 300, 15, false},
		{"absolute", 0, 8, 14, 14, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := config.S3{Endpoint: "https://objects.example.test", Bucket: "images", Region: "test-region",
					AccessKeyID: "test-access", SecretAccessKey: "test-secret", Addressing: "path"}
				remote := newRemote(c, "test", nil)
				remote.download.Transport = delayedObject{tc.header * time.Second, tc.body * time.Second}
				ctx, cancel := context.WithTimeout(t.Context(), tc.limit*time.Second)
				defer cancel()
				file := &remoteFile{remote: remote, ctx: ctx, key: "test", size: 5}
				defer file.Close()
				start := time.Now()
				data, err := io.ReadAll(file)
				if (err == nil) != tc.success || tc.success && string(data) != "abcde" {
					t.Fatalf("Read returned %q, %v", data, err)
				}
				if elapsed := time.Since(start); elapsed != tc.elapsed*time.Second {
					t.Fatalf("Read took %v, want %v", elapsed, tc.elapsed*time.Second)
				}
			})
		})
	}
}
