package uploads

import (
	"context"
	"os"

	"github.com/kserksi/Pebril/internal/objectstore"
	"github.com/kserksi/Pebril/internal/store"
)

// Delete invalidates publication before stopping work, then releases only unreferenced objects.
func (s *Service) Delete(id string, user int64, admin bool) error {
	if !validID(id) {
		return os.ErrNotExist
	}
	// Match scheduling's queue/lifecycle order and publication's objects/lifecycle order.
	s.queue.mu.Lock()
	s.objects.Lock()
	s.references.Lock()
	s.lifecycle.Lock()
	hashes, err := s.DB.DeleteImage(id, user, admin)
	var stopped []stoppedTask
	if err == nil {
		stopped = s.cancelTasksLocked([]string{id})
	}
	s.lifecycle.Unlock()
	s.references.Unlock()
	s.objects.Unlock()
	s.queue.mu.Unlock()
	if err != nil {
		return err
	}
	reapTasks(stopped)
	s.objects.Lock()
	defer s.objects.Unlock()
	for _, hash := range hashes {
		s.collectObject(hash)
	}
	return s.removeTaskScratch(id)
}

func (s *Service) OpenOriginal(ctx context.Context, id string, user int64, admin bool) (store.Image, store.ImageFile, objectstore.File, error) {
	if !validID(id) {
		return store.Image{}, store.ImageFile{}, nil, os.ErrNotExist
	}
	s.references.RLock()
	defer s.references.RUnlock()
	image, err := s.DB.GalleryImage(id, user, admin)
	if err != nil {
		return image, store.ImageFile{}, nil, err
	}
	if !s.Manager.Snapshot().Policy.AllowOriginalDownload {
		return image, store.ImageFile{}, nil, ErrOriginalDownloadDisabled
	}
	original := store.FileRole(image.Files, "original")
	if !validHash(original.Hash) {
		return image, original, nil, os.ErrNotExist
	}
	file, err := s.files.Open(ctx, original.Hash, original.Bytes)
	return image, original, file, err
}
