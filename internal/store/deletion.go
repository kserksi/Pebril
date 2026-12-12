package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const DeletionWindow = 72 * time.Hour
const exportLimit = 5
const exportIdle = 15 * time.Minute

var ErrExportUnavailable = errors.New("The account export is unavailable")
var ErrExportBusy = errors.New("An export is already in progress")
var ErrExportLimit = errors.New("All five exports have been used")

type ExportSession struct {
	UserID  int64
	Hash    string
	CSRF    string
	Expires int64
}

type ExportEntry struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

func deletionSchemaStatements(mysql bool) []string {
	if mysql {
		return []string{
			"CREATE TABLE IF NOT EXISTS account_deletions(user_id BIGINT PRIMARY KEY,previous_status VARCHAR(16) NOT NULL,expires BIGINT NOT NULL,completed BIGINT NOT NULL DEFAULT 0,FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE) ENGINE=InnoDB",
			"CREATE TABLE IF NOT EXISTS export_sessions(hash VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,user_id BIGINT NOT NULL,csrf VARCHAR(43) NOT NULL,FOREIGN KEY(user_id) REFERENCES account_deletions(user_id) ON DELETE CASCADE) ENGINE=InnoDB",
			"CREATE TABLE IF NOT EXISTS export_attempts(id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,user_id BIGINT NOT NULL,session_hash VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,state VARCHAR(12) NOT NULL,lease_until BIGINT NOT NULL,FOREIGN KEY(user_id) REFERENCES account_deletions(user_id) ON DELETE CASCADE,INDEX export_attempt_state(user_id,state)) ENGINE=InnoDB",
			"CREATE TABLE IF NOT EXISTS expired_objects(user_id BIGINT NOT NULL,hash VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,generation BIGINT NOT NULL,PRIMARY KEY(user_id,hash),FOREIGN KEY(user_id) REFERENCES account_deletions(user_id) ON DELETE CASCADE) ENGINE=InnoDB",
		}
	}
	return []string{
		"CREATE TABLE IF NOT EXISTS account_deletions(user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,previous_status TEXT NOT NULL,expires INTEGER NOT NULL,completed INTEGER NOT NULL DEFAULT 0)",
		"CREATE TABLE IF NOT EXISTS export_sessions(hash TEXT PRIMARY KEY,user_id INTEGER NOT NULL REFERENCES account_deletions(user_id) ON DELETE CASCADE,csrf TEXT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS export_attempts(id TEXT PRIMARY KEY,user_id INTEGER NOT NULL REFERENCES account_deletions(user_id) ON DELETE CASCADE,session_hash TEXT NOT NULL,state TEXT NOT NULL,lease_until INTEGER NOT NULL)",
		"CREATE TABLE IF NOT EXISTS expired_objects(user_id INTEGER NOT NULL REFERENCES account_deletions(user_id) ON DELETE CASCADE,hash TEXT NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(user_id,hash))",
		"CREATE INDEX IF NOT EXISTS export_attempt_state ON export_attempts(user_id,state)",
	}
}

func (s *Store) lockRow(query string) string {
	if s.Backend() == "mysql" {
		return query + " FOR UPDATE"
	}
	return query
}

func (s *Store) BeginAccountDeletion(actor, target int64, now time.Time) ([]string, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	user, err := ManagedUser(tx, actor, target)
	if err != nil {
		return nil, err
	}
	if user.Status != "active" && user.Status != "banned" {
		return nil, ErrAccountPermission
	}
	if err = changedOne(tx.Exec("UPDATE users SET status='deleted' WHERE id=? AND status=?", target, user.Status)); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("INSERT INTO account_deletions(user_id,previous_status,expires) VALUES(?,?,?)", target, user.Status, now.Add(DeletionWindow).UnixMilli()); err != nil {
		return nil, err
	}
	const pending = "user_id=? AND state IN ('receiving','received','queued','processing','retry_wait')"
	rows, err := tx.Query("SELECT id FROM images WHERE "+pending, target)
	if err != nil {
		return nil, err
	}
	ids, err := idRows(rows)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec("UPDATE images SET state='cancelled',generation=generation+1,error='Account deletion cancelled this task',next_run=0,fallback=0 WHERE "+pending, target); err != nil {
		return nil, err
	}
	for _, query := range []string{
		"DELETE FROM sessions WHERE user_id=?",
		"DELETE FROM upload_tokens WHERE user_id=?",
		"DELETE FROM image_keys WHERE image_id IN (SELECT id FROM images WHERE user_id=?)",
		"DELETE FROM email_challenges WHERE user_id=?",
	} {
		if _, err = tx.Exec(query, target); err != nil {
			return nil, err
		}
	}
	return ids, tx.Commit()
}

func idRows(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func changedOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) RestoreAccount(actor, target int64, now time.Time) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admin bool
	if err = tx.QueryRow("SELECT admin FROM users WHERE id=? AND status='active'", actor).Scan(&admin); err != nil || !admin {
		return ErrAccountPermission
	}
	var status string
	if err = tx.QueryRow(s.lockRow("SELECT status FROM users WHERE id=?"), target).Scan(&status); err != nil || status != "deleted" {
		return ErrExportUnavailable
	}
	var previous string
	if err = tx.QueryRow(s.lockRow("SELECT previous_status FROM account_deletions WHERE user_id=? AND expires>?"), target, now.UnixMilli()).Scan(&previous); err != nil {
		return ErrExportUnavailable
	}
	if _, err = tx.Exec("UPDATE users SET status=? WHERE id=?", previous, target); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM account_deletions WHERE user_id=?", target); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ClaimExpiredAccounts(now time.Time) ([]int64, error) {
	_, err := s.DB.Exec("UPDATE users SET status='expiring' WHERE status='deleted' AND id IN (SELECT user_id FROM account_deletions WHERE expires<=?)", now.UnixMilli())
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query("SELECT id FROM users WHERE status='expiring' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) ExpiredAccountImages(user int64) ([]string, error) {
	rows, err := s.DB.Query("SELECT i.id FROM images i JOIN users u ON u.id=i.user_id WHERE u.id=? AND u.status='expiring' ORDER BY i.id", user)
	if err != nil {
		return nil, err
	}
	return idRows(rows)
}

func (s *Store) FinishExpiredAccount(user int64) error {
	_, err := s.DB.Exec("DELETE FROM users WHERE id=? AND status='expiring' AND NOT EXISTS(SELECT 1 FROM images WHERE user_id=?) AND NOT EXISTS(SELECT 1 FROM expired_objects WHERE user_id=?)", user, user, user)
	return err
}

func (s *Store) CreateExportSession(user int64, password []byte, hash, csrf string, now time.Time) (ExportSession, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return ExportSession{}, err
	}
	defer tx.Rollback()
	var expires int64
	if err = tx.QueryRow(s.lockRow("SELECT d.expires FROM account_deletions d JOIN users u ON u.id=d.user_id WHERE u.id=? AND u.status='deleted' AND u.password=? AND d.expires>?"), user, password, now.UnixMilli()).Scan(&expires); err != nil {
		return ExportSession{}, ErrExportUnavailable
	}
	if _, err = tx.Exec("INSERT INTO export_sessions(hash,user_id,csrf) VALUES(?,?,?)", hash, user, csrf); err != nil {
		return ExportSession{}, err
	}
	return ExportSession{UserID: user, Hash: hash, CSRF: csrf, Expires: expires}, tx.Commit()
}

func (s *Store) ExportSession(ctx context.Context, hash string, now time.Time) (ExportSession, int, error) {
	grant := ExportSession{Hash: hash}
	var completed int
	err := s.DB.QueryRowContext(ctx, "SELECT e.user_id,e.csrf,d.expires,d.completed FROM export_sessions e JOIN account_deletions d ON d.user_id=e.user_id JOIN users u ON u.id=e.user_id WHERE e.hash=? AND u.status='deleted' AND d.expires>?", hash, now.UnixMilli()).Scan(&grant.UserID, &grant.CSRF, &grant.Expires, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrExportUnavailable
	}
	return grant, exportLimit - completed, err
}

func (s *Store) exportWindow(tx *sql.Tx, grant ExportSession, now time.Time) (int, error) {
	var completed int
	err := tx.QueryRow(s.lockRow("SELECT d.completed FROM account_deletions d JOIN export_sessions e ON e.user_id=d.user_id JOIN users u ON u.id=e.user_id WHERE e.user_id=? AND e.hash=? AND u.status='deleted' AND d.expires>?"), grant.UserID, grant.Hash, now.UnixMilli()).Scan(&completed)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrExportUnavailable
	}
	return completed, err
}

const exportFiles = ` FROM images i JOIN image_files f ON f.image_id=i.id WHERE i.user_id=? AND
(f.role='original' OR (f.role='result' AND NOT EXISTS(SELECT 1 FROM image_files o WHERE o.image_id=i.id AND o.role='original')))`

func (s *Store) StartExport(grant ExportSession, now time.Time) (string, []ExportEntry, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	completed, err := s.exportWindow(tx, grant, now)
	if err != nil {
		return "", nil, err
	}
	if completed >= exportLimit {
		return "", nil, ErrExportLimit
	}
	if _, err = tx.Exec("DELETE FROM export_attempts WHERE user_id=? AND state='active' AND lease_until<=?", grant.UserID, now.UnixMilli()); err != nil {
		return "", nil, err
	}
	var count int
	if err = tx.QueryRow("SELECT COUNT(*) FROM export_attempts WHERE user_id=? AND state='active'", grant.UserID).Scan(&count); err != nil {
		return "", nil, err
	}
	if count != 0 {
		return "", nil, ErrExportBusy
	}
	id, err := identity()
	if err != nil {
		return "", nil, err
	}
	rows, err := tx.Query("SELECT i.id,f.format,f.bytes"+exportFiles+" ORDER BY i.id", grant.UserID)
	if err != nil {
		return "", nil, err
	}
	files := []ExportEntry{}
	for rows.Next() {
		var f ExportEntry
		var format string
		if err = rows.Scan(&f.ID, &format, &f.Bytes); err != nil {
			rows.Close()
			return "", nil, err
		}
		f.Name = f.ID + "." + format
		files = append(files, f)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", nil, err
	}
	if _, err = tx.Exec("INSERT INTO export_attempts(id,user_id,session_hash,state,lease_until) VALUES(?,?,?,'active',?)", id, grant.UserID, grant.Hash, now.Add(exportIdle).UnixMilli()); err != nil {
		return "", nil, err
	}
	return id, files, tx.Commit()
}

func (s *Store) EndExport(grant ExportSession, id string, success bool, now time.Time) (int, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	completed, err := s.exportWindow(tx, grant, now)
	if err != nil {
		return 0, err
	}
	var state string
	var lease int64
	err = tx.QueryRow("SELECT state,lease_until FROM export_attempts WHERE id=? AND user_id=? AND session_hash=?", id, grant.UserID, grant.Hash).Scan(&state, &lease)
	if errors.Is(err, sql.ErrNoRows) && !success {
		return exportLimit - completed, nil
	}
	if err != nil {
		return 0, ErrExportUnavailable
	}
	if state == "complete" {
		return exportLimit - completed, nil
	}
	if !success {
		_, err = tx.Exec("DELETE FROM export_attempts WHERE id=?", id)
	} else if lease <= now.UnixMilli() || completed >= exportLimit {
		return 0, ErrExportUnavailable
	} else {
		_, err = tx.Exec("UPDATE export_attempts SET state='complete' WHERE id=?", id)
		if err == nil {
			_, err = tx.Exec("UPDATE account_deletions SET completed=completed+1 WHERE user_id=?", grant.UserID)
			completed++
		}
	}
	if err != nil {
		return 0, err
	}
	return exportLimit - completed, tx.Commit()
}

func (s *Store) ExportActive(ctx context.Context, grant ExportSession, attempt string, now time.Time) bool {
	var n int
	err := s.DB.QueryRowContext(ctx, "SELECT 1 FROM export_attempts a JOIN account_deletions d ON d.user_id=a.user_id JOIN users u ON u.id=a.user_id WHERE a.id=? AND a.user_id=? AND a.session_hash=? AND a.state='active' AND a.lease_until>? AND d.expires>? AND u.status='deleted'", attempt, grant.UserID, grant.Hash, now.UnixMilli(), now.UnixMilli()).Scan(&n)
	return err == nil
}

func (s *Store) ExportFile(ctx context.Context, grant ExportSession, attempt, id string, now time.Time) (ImageFile, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return ImageFile{}, err
	}
	defer tx.Rollback()
	if _, err = s.exportWindow(tx, grant, now); err != nil {
		return ImageFile{}, err
	}
	var lease int64
	if err = tx.QueryRow("SELECT lease_until FROM export_attempts WHERE id=? AND user_id=? AND session_hash=? AND state='active'", attempt, grant.UserID, grant.Hash).Scan(&lease); err != nil || lease <= now.UnixMilli() {
		return ImageFile{}, ErrExportUnavailable
	}
	var f ImageFile
	if err = tx.QueryRow("SELECT f.role,f.hash,f.bytes,f.format,f.width,f.height,f.frames"+exportFiles+" AND i.id=?", grant.UserID, id).Scan(&f.Role, &f.Hash, &f.Bytes, &f.Format, &f.Width, &f.Height, &f.Frames); err != nil {
		return f, err
	}
	if _, err = tx.Exec("UPDATE export_attempts SET lease_until=? WHERE id=?", now.Add(exportIdle).UnixMilli(), attempt); err != nil {
		return f, err
	}
	return f, tx.Commit()
}
