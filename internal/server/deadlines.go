package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	fileTimeout     = 5 * time.Minute
	fileIdleTimeout = 15 * time.Second
)

// The two recipients are contacted sequentially. Reserve time for the HTTP
// response after the SMTP operation, including a failed second delivery.
func mailOperation(c *gin.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	end, _ := ctx.Deadline()
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(end.Add(5 * time.Second))
	return ctx, cancel
}

// Refresh only the next blocking socket operation, never the whole transfer.
func nextFileDeadline(end time.Time) (time.Time, error) {
	now := time.Now()
	if !now.Before(end) {
		return time.Time{}, context.DeadlineExceeded
	}
	if idle := now.Add(fileIdleTimeout); idle.Before(end) {
		return idle, nil
	}
	return end, nil
}

type fileWriter struct {
	http.ResponseWriter
	end time.Time
}

// The context also bounds opening and reading a remote object. An export's
// absolute expiry can only shorten the transfer.
func fileDownload(c *gin.Context, expires time.Time) (context.Context, context.CancelFunc, fileWriter) {
	end := time.Now().Add(fileTimeout)
	if !expires.IsZero() && expires.Before(end) {
		end = expires
	}
	ctx, cancel := context.WithDeadline(c.Request.Context(), end)
	end, _ = ctx.Deadline()
	return ctx, cancel, fileWriter{c.Writer, end}
}

func (w fileWriter) Write(p []byte) (int, error) {
	deadline, err := nextFileDeadline(w.end)
	if err != nil {
		return 0, err
	}
	if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

type uploadBody struct {
	io.ReadCloser
	controller *http.ResponseController
	end        time.Time
	mu         sync.Mutex
	stopped    bool
}

func (b *uploadBody) Read(p []byte) (int, error) {
	// Cancellation must be able to interrupt a blocked Read. Serialize just
	// the deadline change so a later Read cannot undo the interruption.
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return 0, context.Canceled
	}
	deadline, err := nextFileDeadline(b.end)
	if err == nil {
		err = b.controller.SetReadDeadline(deadline)
	}
	b.mu.Unlock()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func (b *uploadBody) interrupt() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return nil
	}
	b.stopped = true
	_ = b.controller.SetReadDeadline(time.Now())
	defer b.controller.SetReadDeadline(time.Time{})
	return b.Close()
}

func (b *uploadBody) finish() {
	b.mu.Lock()
	b.stopped = true
	b.mu.Unlock()
}

// The body is already durable. If verification is still pending at the
// deadline, report the current state and leave the worker running.
func waitForVerification(ctx context.Context, done <-chan struct{}, end time.Time) bool {
	timer := time.NewTimer(time.Until(end))
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
		return false
	}
	return true
}
