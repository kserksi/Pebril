package store

import (
	"database/sql"
	"errors"
)

const currentSchema = 8
const createImagesHash = "CREATE INDEX images_hash ON images(hash)"

type rowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

// Check all key parts, excluding SQLite's auxiliary rowid. An index with
// another key, a prefix or a predicate is not the schema we installed.
func verifySQLiteImagesHash(db rowQuerier) error {
	var keys, valid int
	err := db.QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN i."unique"=0 AND i.origin='c' AND i.partial=0
		AND x.seqno=0 AND x.name='hash' AND x."desc"=0 AND x.coll='BINARY' THEN 1 END)
		FROM pragma_index_list('images') i JOIN pragma_index_xinfo('images_hash') x ON x."key"=1
		WHERE i.name='images_hash'`).Scan(&keys, &valid)
	if err != nil || keys != 1 || valid != 1 {
		return errors.New("SQLite images_hash index does not match schema 8")
	}
	return nil
}

func (s *Store) mysqlImagesHash(create bool) error {
	const inspect = `SELECT COUNT(*), COUNT(CASE WHEN non_unique=1 AND seq_in_index=1 AND column_name='hash'
		AND sub_part IS NULL AND collation='A' AND index_type='BTREE' AND is_visible='YES' THEN 1 END)
		FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name='images' AND index_name='images_hash'`
	var keys, valid int
	if err := s.DB.QueryRow(inspect).Scan(&keys, &valid); err != nil {
		return errors.New("Cannot inspect the MySQL images_hash index")
	}
	// DDL commits separately on MySQL. On restart only accept the exact
	// index left by a completed CREATE before recording the new version.
	if keys == 0 && create {
		if _, err := s.DB.Exec(createImagesHash); err != nil {
			return errors.New("Image hash index creation interrupted; retry on the same owned database")
		}
		return s.mysqlImagesHash(false)
	}
	if keys != 1 || valid != 1 {
		return errors.New("MySQL images_hash index does not match schema 8")
	}
	return nil
}
