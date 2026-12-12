package store

type ExpiredObject struct {
	Hash       string
	Generation int64
}

// DropExpiredAccountImages keeps each physical key durable before removing its final possible reference.
func (s *Store) DropExpiredAccountImages(user int64) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRow(s.lockRow("SELECT status FROM users WHERE id=?"), user).Scan(&status); err != nil {
		return err
	}
	if status != "expiring" {
		return ErrAccountPermission
	}
	const query = `INSERT INTO expired_objects(user_id,hash,generation)
		SELECT ?, keys_to_collect.hash, COALESCE(o.active_generation,0)
		FROM (
			SELECT f.hash FROM image_files f JOIN images i ON i.id=f.image_id WHERE i.user_id=? AND f.hash<>''
			UNION SELECT hash FROM images WHERE user_id=? AND hash<>''
		) AS keys_to_collect
		LEFT JOIN object_keys o ON o.hash=keys_to_collect.hash`
	if _, err = tx.Exec(query, user, user, user); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM images WHERE user_id=?", user); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE users SET used=0 WHERE id=?", user); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ExpiredObjects(user int64) ([]ExpiredObject, error) {
	rows, err := s.DB.Query("SELECT hash,generation FROM expired_objects WHERE user_id=? ORDER BY hash", user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var objects []ExpiredObject
	for rows.Next() {
		var object ExpiredObject
		if err = rows.Scan(&object.Hash, &object.Generation); err != nil {
			return nil, err
		}
		objects = append(objects, object)
	}
	return objects, rows.Err()
}

func (s *Store) ForgetExpiredObject(user int64, object ExpiredObject) error {
	_, err := s.DB.Exec("DELETE FROM expired_objects WHERE user_id=? AND hash=? AND generation=?", user, object.Hash, object.Generation)
	return err
}
