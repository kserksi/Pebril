package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/kserksi/Pebril/internal/store"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	read, write time.Time
}

func (r *deadlineRecorder) SetReadDeadline(d time.Time) error  { r.read = d; return nil }
func (r *deadlineRecorder) SetWriteDeadline(d time.Time) error { r.write = d; return nil }

func deadlineRequest() (*gin.Context, *deadlineRecorder) {
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	return c, recorder
}

func TestFileDownloadDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expiry, limit time.Duration
	}{
		{"ordinary", 0, 300},
		{"earlier export expiry", 24, 24},
		{"later export expiry", 600, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, rec := deadlineRequest()
				var expires time.Time
				if tc.expiry > 0 {
					expires = time.Now().Add(tc.expiry * time.Second)
				}
				ctx, cancel, writer := fileDownload(c, expires)
				defer cancel()
				end := time.Now().Add(tc.limit * time.Second)
				for time.Now().Before(end) {
					if _, err := writer.Write([]byte("a")); err != nil {
						t.Fatal(err)
					}
					if want := min(15*time.Second, time.Until(end)); time.Until(rec.write) != want {
						t.Fatalf("Write deadline is in %v, want %v", time.Until(rec.write), want)
					}
					time.Sleep(min(10*time.Second, time.Until(end)))
				}
				synctest.Wait()
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatal("Source read context outlived the transfer", ctx.Err())
				}
				if n, err := writer.Write([]byte("x")); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("Expired transfer wrote more data", n, err)
				}
			})
		})
	}
}

func TestUploadDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rec := deadlineRequest()
		input := io.NopCloser(strings.NewReader(strings.Repeat("x", 31)))
		body := &uploadBody{ReadCloser: input, controller: http.NewResponseController(c.Writer), end: time.Now().Add(fileTimeout)}
		defer body.finish()
		for i := range 30 {
			if n, err := body.Read(make([]byte, 1)); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			if want := min(15*time.Second, (300-time.Duration(i)*10)*time.Second); time.Until(rec.read) != want {
				t.Fatalf("Read deadline is in %v, want %v", time.Until(rec.read), want)
			}
			time.Sleep(10 * time.Second)
		}
		if n, err := body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("Expired transfer read more data", n, err)
		}
	})
}

func TestUploadInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rec := deadlineRequest()
		input, output := io.Pipe()
		defer output.Close()
		body := &uploadBody{ReadCloser: input, controller: http.NewResponseController(c.Writer), end: time.Now().Add(fileTimeout)}
		stopped := make(chan error, 1)
		go func() {
			_, err := body.Read(make([]byte, 1))
			stopped <- err
		}()
		synctest.Wait()
		if err := body.interrupt(); err != nil || <-stopped == nil {
			t.Fatal("Reception did not stop", err)
		}
		if _, err := body.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) || !rec.read.IsZero() {
			t.Fatal("Interrupted read rearmed the deadline", err)
		}
		body.finish()
		rec.read = time.Now()
		if err := body.interrupt(); err != nil || !rec.read.Equal(time.Now()) {
			t.Fatal("Late interrupt affected a later keep-alive request")
		}
	})
}

func TestUploadPendingVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rec := deadlineRequest()
		ctx, disconnect := context.WithCancel(c.Request.Context())
		defer disconnect()
		pending := make(chan struct{})
		end := time.Now().Add(5 * time.Minute)
		if !waitForVerification(ctx, pending, end) || !time.Now().Equal(end) {
			t.Fatal("Verification wait exceeded the transfer deadline")
		}
		uploadResponse(c, store.Image{State: "received", ID: "pending"})
		var image store.Image
		if err := json.Unmarshal(rec.Body.Bytes(), &image); err != nil || rec.Code != http.StatusAccepted ||
			image.ID != "pending" || image.State != "received" || image.URL != "" || image.CoverURL != "" {
			t.Fatal("Pending receipt exposed a result before verification", err)
		}
		disconnect()
		if waitForVerification(ctx, pending, time.Now().Add(time.Minute)) {
			t.Fatal("Disconnected client waited for verification")
		}
	})
}

func TestMailOperationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rec := deadlineRequest()
		ctx, cancel := mailOperation(c)
		defer cancel()
		if time.Until(rec.write) != 35*time.Second {
			t.Fatal("Mail response needs time after the second delivery")
		}
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Until(rec.write) != 5*time.Second {
			t.Fatal("Mail operation did not leave five seconds for the response")
		}
		parent, disconnect := context.WithCancel(c.Request.Context())
		c.Request = c.Request.WithContext(parent)
		ctx, stop := mailOperation(c)
		defer stop()
		disconnect()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("Mail operation survived client disconnect")
		}
	})
}
