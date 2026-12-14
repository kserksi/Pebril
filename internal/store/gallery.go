package store

import (
	"context"
	"database/sql"
	"errors"
)

// galleryAccess rechecks actor status and administrator authority in the read/mutation snapshot.
func galleryAccess(tx *sql.Tx, user int64, admin bool) (bool, error) {
	var actualAdmin bool
	var status string
	if err := tx.QueryRow("SELECT admin,status FROM users WHERE id=?", user).Scan(&actualAdmin, &status); err != nil {
		return false, err
	}
	if status != "active" && status != "banned" {
		return false, sql.ErrNoRows
	}
	return admin && actualAdmin && status == "active", nil
}

func (s *Store) ListImages(ctx context.Context, user int64, all bool, limit, offset int) ([]Image, int, error) {
	if limit < 1 || limit > MaxGalleryLimit || offset < 0 {
		return []Image{}, 0, errors.New("Invalid gallery pagination")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	where, args, _, err := galleryScope(ctx, tx, GalleryFilter{UserID: user, Admin: all, All: all})
	if err != nil {
		return nil, 0, err
	}
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM images"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	images, _, err := readImagePage(ctx, tx, where+galleryOrder+" OFFSET ?", append(args, limit, offset), min(limit, max(0, total-offset)))
	if err != nil {
		return nil, 0, err
	}
	return images, total, tx.Commit()
}

const galleryOrder = " ORDER BY images.created_at DESC,images.id DESC LIMIT ?"

// Page images before fetching roles so multiple files cannot shift pagination.
// Both queries use the same snapshot and never overlap on the connection.
func readImagePage(ctx context.Context, tx *sql.Tx, suffix string, args []any, limit int) ([]Image, bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+imageColumns+" FROM images"+suffix, args...)
	if err != nil {
		return nil, false, err
	}
	images := make([]Image, 0, limit)
	more := false
	for rows.Next() {
		if len(images) == limit {
			// A keyset page reads one extra row solely to decide on the cursor.
			more = true
			break
		}
		image, err := scanImage(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		images = append(images, image)
	}
	if err = rows.Close(); err != nil {
		return nil, false, err
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	if len(images) == 0 {
		return images, false, nil
	}

	ids := make([]any, len(images))
	byID := make(map[string]*Image, len(images))
	for j := range images {
		ids[j] = images[j].ID
		byID[images[j].ID] = &images[j]
	}
	query := "SELECT image_id,role,hash,bytes,format,width,height,frames FROM image_files WHERE image_id IN (" + sqlPlaceholders(len(ids)) + ") ORDER BY image_id,role"
	files, err := tx.QueryContext(ctx, query, ids...)
	if err != nil {
		return nil, false, err
	}
	defer files.Close()
	for files.Next() {
		var id string
		var f ImageFile
		if err = files.Scan(&id, &f.Role, &f.Hash, &f.Bytes, &f.Format, &f.Width, &f.Height, &f.Frames); err != nil {
			return nil, false, err
		}
		image := byID[id]
		if image == nil {
			return nil, false, errors.New("File does not belong to the selected gallery page")
		}
		image.Files = append(image.Files, f)
	}
	if err = files.Err(); err != nil {
		return nil, false, err
	}
	for j := range images {
		images[j].attachFiles(images[j].Files)
	}
	return images, more, nil
}

func galleryImage(tx *sql.Tx, id string, user int64, admin bool) (Image, error) {
	allowedAdmin, err := galleryAccess(tx, user, admin)
	if err != nil {
		return Image{}, err
	}
	image, err := readImage(tx, id)
	if err != nil {
		return Image{}, err
	}
	var ownerStatus string
	if err = tx.QueryRow("SELECT status FROM users WHERE id=?", image.UserID).Scan(&ownerStatus); err != nil {
		return Image{}, err
	}
	if ownerStatus != "active" && ownerStatus != "banned" || image.UserID != user && !allowedAdmin {
		return Image{}, sql.ErrNoRows
	}
	return image, nil
}

func (s *Store) GalleryImage(id string, user int64, admin bool) (Image, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return Image{}, err
	}
	defer tx.Rollback()
	image, err := galleryImage(tx, id, user, admin)
	if err != nil {
		return Image{}, err
	}
	return image, tx.Commit()
}

// DeleteImage releases one record's logical charge; physical cleanup must recheck references.
func (s *Store) DeleteImage(id string, user int64, admin bool) ([]string, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	image, err := galleryImage(tx, id, user, admin)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	hashes := []string{}
	for _, file := range image.Files {
		if file.Hash != "" && !seen[file.Hash] {
			seen[file.Hash] = true
			hashes = append(hashes, file.Hash)
		}
	}
	if image.Hash != "" && !seen[image.Hash] {
		hashes = append(hashes, image.Hash)
	}
	// Removing the row also rejects every late upload or conversion generation.
	if _, err = tx.Exec("DELETE FROM images WHERE id=?", id); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(s.subtractUsageSQL(), image.TotalBytes, image.UserID); err != nil {
		return nil, err
	}
	return hashes, tx.Commit()
}
