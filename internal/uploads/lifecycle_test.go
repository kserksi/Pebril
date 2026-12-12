package uploads

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kserksi/Pebril/internal/nativeprobe"
	"github.com/kserksi/Pebril/internal/store"
)

func TestAccountDeletionStopsReceptionAndRejectsNewWork(t *testing.T) {
	s, monitor, owner := resourceUploadFixture(t, false)
	admin := lifecycleUser(t, s, "admin", true)
	reader, writer := io.Pipe()
	defer writer.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	closeSource := func() error {
		once.Do(func() { close(release) })
		return reader.Close()
	}
	defer closeSource()
	received := make(chan error, 1)
	go func() {
		_, _, err := s.Receive(owner, func(int64) (io.ReadCloser, error) {
			close(entered)
			<-release
			return nil, io.ErrClosedPipe
		}, closeSource)
		received <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Reception did not start")
	}
	var id string
	if err := s.DB.DB.QueryRow("SELECT id FROM images WHERE user_id=?", owner).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// Keep one worker busy so the same transition sees a processing task and a durable queued task.
	monitor.set(1, true)
	if err := os.MkdirAll(s.Deployment.NativeDir, 0700); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(s.Deployment.NativeDir, "pebril-image-worker")
	script := []byte("#!/bin/sh\necho $$ > \"$PWD/pid\"\nexec /bin/sleep 60\n")
	if err := os.WriteFile(worker, script, 0700); err != nil {
		t.Fatal(err)
	}
	converting := resourceQueuedImage(t, s, owner, 1)
	queued := resourceQueuedImage(t, s, owner, 2)
	monitor.set(1, false)
	s.signalConversion()
	workerDir := filepath.Join(s.conversionsDir(), converting)
	var pid int
	resourceWait(t, "Conversion worker did not start", func() bool {
		data, err := os.ReadFile(filepath.Join(workerDir, "pid"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && pid > 0
	})
	deleted := make(chan error, 1)
	go func() { deleted <- s.DeleteAccount(admin, owner) }()
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		_ = closeSource()
		t.Fatal("Account deletion did not cancel reception")
	}
	if err := <-received; err == nil {
		t.Fatal("Cancelled reception succeeded")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Conversion worker was not reaped: %v", err)
	}
	if _, err := os.Stat(workerDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Cancelled worker still has scratch: %v", err)
	}
	if _, _, err := s.Receive(owner, func(int64) (io.ReadCloser, error) {
		t.Error("Deleted account opened a new upload source")
		return nil, io.ErrClosedPipe
	}, nil); !errors.Is(err, store.ErrPermission) {
		t.Fatal("Deleted account accepted upload", err)
	}
	if err := s.DB.RestoreAccount(admin, owner, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{id, queued, converting} {
		image, err := s.DB.Image(id)
		if err != nil || image.State != "cancelled" {
			t.Fatalf("Restoring account resurrected task %s: %+v %v", id, image, err)
		}
	}
}

func TestAccountExpiryResumesStorageCleanupAndPreservesSharedObjects(t *testing.T) {
	ctx := context.Background()
	s, monitor, owner := resourceUploadFixture(t, true)
	admin := lifecycleUser(t, s, "admin", true)
	other := lifecycleUser(t, s, "other", false)
	shared := resourceQueuedImage(t, s, other, 1)
	id := resourceQueuedImage(t, s, owner, 2)
	processing, err := s.DB.ClaimConversion(id)
	if err != nil {
		t.Fatal(err)
	}
	original := store.FileRole(processing.Files, "original")
	result := original
	result.Role = "result"
	cover := store.ImageFile{Role: "cover", Hash: strings.Repeat("a", 64), Bytes: 5, Format: "webp", Width: 1, Height: 1, Frames: 1}
	if err = os.WriteFile(filepath.Join(s.objectDir(), cover.Hash), []byte("cover"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.DB.FinishConversion(processing, []store.ImageFile{original, result, cover}); err != nil {
		t.Fatal(err)
	}
	_, _, public, err := s.OpenPublic(ctx, id, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = public.Close()
	if err = s.DeleteAccount(admin, owner); err != nil {
		t.Fatal(err)
	}
	if _, _, file, err := s.OpenPublic(ctx, id, false); !errors.Is(err, os.ErrNotExist) || file != nil {
		t.Fatalf("Deleted account still serves a public file: %v", err)
	}
	if _, _, file, err := s.OpenOriginal(ctx, id, admin, true); !errors.Is(err, sql.ErrNoRows) || file != nil {
		t.Fatalf("Deleted account still serves its normal original route: %v", err)
	}
	if _, err = s.DB.ClaimExpiredAccounts(time.Now().Add(73 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = s.DB.DropExpiredAccountImages(owner); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(s.objectDir(), cover.Hash)); err != nil {
		t.Fatal("Fixture did not retain the orphan before restart", err)
	}
	s.Close()
	restarted, err := NewWithResources(s.DB, s.Manager, s.Deployment, "/bin/false", nativeprobe.Result{}, monitor)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if _, err = s.DB.User(owner); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("Startup left the expiring account", err)
	}
	if _, err = os.Stat(filepath.Join(s.objectDir(), cover.Hash)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Startup left an unreferenced object", err)
	}
	if _, err = s.DB.Image(shared); err != nil {
		t.Fatal("Cleanup removed the other user's record", err)
	}
	if _, err = os.Stat(filepath.Join(s.objectDir(), original.Hash)); err != nil {
		t.Fatal("Cleanup removed the other user's shared object", err)
	}
}

func lifecycleUser(t *testing.T, s *Service, name string, admin bool) int64 {
	t.Helper()
	result, err := s.DB.DB.Exec("INSERT INTO users(username,password,quota,admin) VALUES(?,x'00',?,?)", name, store.DefaultQuota, admin)
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
