package uploads

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/kserksi/Pebril/internal/objectstore"
	"github.com/kserksi/Pebril/internal/store"
)

type stoppedTask struct {
	upload     *uploadJob
	conversion <-chan struct{}
}

// cancelTasksLocked runs with both queue and lifecycle locked after the
// database has prevented these task IDs from publishing.
func (s *Service) cancelTasksLocked(ids []string) []stoppedTask {
	tasks := make([]stoppedTask, 0, len(ids))
	for _, id := range ids {
		task := stoppedTask{upload: s.uploads[id]}
		if task.upload != nil {
			task.upload.cancel()
		}
		if job := s.queue.jobs[id]; job != nil {
			job.stopping = true
			job.cancel()
			task.conversion = job.done
		}
		tasks = append(tasks, task)
	}
	return tasks
}

func reapTasks(tasks []stoppedTask) {
	for _, task := range tasks {
		if task.upload != nil {
			task.upload.reception.Lock()
			if task.upload.closeSource != nil {
				_ = task.upload.closeSource()
			}
			task.upload.reception.Unlock()
		}
	}
	for _, task := range tasks {
		if task.upload != nil {
			<-task.upload.done
		}
		if task.conversion != nil {
			<-task.conversion
		}
	}
}

func (s *Service) removeTaskScratch(id string) error {
	if !validID(id) {
		return errors.New("Invalid persisted image identifier")
	}
	return errors.Join(os.RemoveAll(s.scratch(id)), os.RemoveAll(filepath.Join(s.conversionsDir(), id)))
}

func (s *Service) DeleteAccount(actor, target int64) error {
	s.queue.mu.Lock()
	s.objects.Lock()
	s.references.Lock()
	s.lifecycle.Lock()
	ids, err := s.DB.BeginAccountDeletion(actor, target, time.Now())
	var stopped []stoppedTask
	if err == nil {
		stopped = s.cancelTasksLocked(ids)
	}
	s.lifecycle.Unlock()
	s.references.Unlock()
	s.objects.Unlock()
	s.queue.mu.Unlock()
	if err != nil {
		return err
	}
	reapTasks(stopped)
	for _, id := range ids {
		if err = s.removeTaskScratch(id); err != nil {
			slog.Warn("Cannot remove cancelled account task scratch", "image", id)
		}
	}
	return nil
}

func (s *Service) startAccountCleanup() {
	run := func() {
		if err := s.cleanupExpiredAccounts(time.Now()); err != nil && s.ctx.Err() == nil {
			slog.Warn("Account cleanup will retry", "error", err)
		}
	}
	run()
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
}

func (s *Service) cleanupExpiredAccounts(now time.Time) error {
	users, err := s.DB.ClaimExpiredAccounts(now)
	if err != nil || len(users) == 0 {
		return err
	}
	var failures error
	for _, user := range users {
		failures = errors.Join(failures, s.cleanExpiredAccount(user))
	}
	return failures
}

func (s *Service) cleanExpiredAccount(user int64) error {
	ids, err := s.DB.ExpiredAccountImages(user)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.removeTaskScratch(id); err != nil {
			return err
		}
	}
	s.objects.Lock()
	s.references.Lock()
	err = s.DB.DropExpiredAccountImages(user)
	s.references.Unlock()
	s.objects.Unlock()
	if err != nil {
		return err
	}

	// The committed outbox records exact generations before references are
	// removed. Each retry works even after an interrupted remote deletion.
	objects, err := s.DB.ExpiredObjects(user)
	if err != nil {
		return err
	}
	var failures error
	for _, object := range objects {
		if err := s.collectExpiredObject(object); err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		failures = errors.Join(failures, s.DB.ForgetExpiredObject(user, object))
	}
	if failures != nil {
		return failures
	}
	return s.DB.FinishExpiredAccount(user)
}

func (s *Service) collectExpiredObject(object store.ExpiredObject) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.objects.Lock()
	defer s.objects.Unlock()
	if !s.files.Remote() {
		referenced, err := s.DB.HasObjectReferences(object.Hash)
		if err != nil || referenced {
			return err
		}
	}
	return s.files.CollectGeneration(s.ctx, object.Hash, object.Generation)
}

func (s *Service) OpenExport(ctx context.Context, grant store.ExportSession, attempt, id string) (store.ImageFile, objectstore.File, error) {
	if !validID(id) {
		return store.ImageFile{}, nil, os.ErrNotExist
	}
	s.references.RLock()
	defer s.references.RUnlock()
	now := time.Now()
	reference, err := s.DB.ExportFile(ctx, grant, attempt, id, now)
	if err != nil {
		return reference, nil, err
	}
	fileContext, cancel := context.WithDeadline(ctx, time.UnixMilli(grant.Expires))
	file, err := s.files.Open(fileContext, reference.Hash, reference.Bytes)
	if err != nil {
		cancel()
		return reference, nil, err
	}
	return reference, &exportFile{
		File: file, ctx: fileContext, cancel: cancel,
		active: func(now time.Time) bool { return s.DB.ExportActive(fileContext, grant, attempt, now) },
	}, nil
}

type exportFile struct {
	objectstore.File
	ctx       context.Context
	cancel    context.CancelFunc
	active    func(time.Time) bool
	nextCheck time.Time
}

func (f *exportFile) Read(buffer []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	// The absolute deadline applies to every read. Recheck the stored attempt
	// periodically so an undo or cancellation also revokes an open transfer.
	now := time.Now()
	if !now.Before(f.nextCheck) {
		if !f.active(now) {
			f.cancel()
			return 0, os.ErrPermission
		}
		f.nextCheck = now.Add(250 * time.Millisecond)
	}
	return f.File.Read(buffer)
}

func (f *exportFile) Close() error {
	defer f.cancel()
	return f.File.Close()
}
