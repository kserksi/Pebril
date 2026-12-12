package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kserksi/Pebril/internal/store"
	"golang.org/x/crypto/bcrypt"
)

var ErrNotInitialized = errors.New("Initialize the administrator before registering")
var ErrUsernameTaken = errors.New("Username is already registered")

func (s *Service) Register(username, password string) (store.User, error) {
	if !valid(username, password) {
		return store.User{}, ErrInput
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), PasswordCost)
	if err != nil {
		return store.User{}, err
	}
	tx, err := s.DB.DB.Begin()
	if err != nil {
		return store.User{}, err
	}
	defer tx.Rollback()
	id, err := registerAccount(tx, username, hash)
	if err != nil {
		return store.User{}, err
	}
	if err = tx.Commit(); err != nil {
		return store.User{}, err
	}
	return s.DB.User(id)
}

func registerAccount(tx *sql.Tx, username string, hash []byte) (int64, error) {
	var admins int
	if err := tx.QueryRow("SELECT count(*) FROM users WHERE admin=1").Scan(&admins); err != nil {
		return 0, err
	}
	if admins != 1 {
		return 0, ErrNotInitialized
	}
	result, err := tx.Exec("INSERT INTO users(username,password,quota) VALUES(?,?,?)", username, hash, store.DefaultQuota)
	if err != nil {
		if store.IsUnique(err) {
			return 0, ErrUsernameTaken
		}
		return 0, err
	}
	return result.LastInsertId()
}

func passwordHash(password string) ([]byte, error) {
	if len(password) < 1 || len(password) > 72 {
		return nil, ErrInput
	}
	return bcrypt.GenerateFromPassword([]byte(password), PasswordCost)
}

func (s *Service) ResetPassword(actor, target int64, password string) (store.User, error) {
	user, _, err := s.resetPassword(actor, target, password, false)
	return user, err
}

func (s *Service) ResetPasswordAndMail(ctx context.Context, actor, target int64, password string) (store.User, bool, error) {
	if s.Mail == nil {
		return store.User{}, false, ErrMailUnavailable
	}
	user, recipient, err := s.resetPassword(actor, target, password, true)
	if err != nil {
		return store.User{}, false, err
	}
	emailErr := s.Mail.Send(ctx, recipient, "Pebril password reset", "Your Pebril administrator reset your password.\r\n\r\nNew password: "+password+"\r\n\r\nSign in and change this password promptly.\r\n")
	return user, emailErr == nil, nil
}

func (s *Service) resetPassword(actor, target int64, password string, email bool) (store.User, string, error) {
	hash, err := passwordHash(password)
	if err != nil {
		return store.User{}, "", err
	}
	tx, err := s.DB.DB.Begin()
	if err != nil {
		return store.User{}, "", err
	}
	defer tx.Rollback()
	user, err := store.ManagedUser(tx, actor, target)
	if err != nil {
		return store.User{}, "", err
	}
	var recipient string
	if email {
		recipient, err = primaryEmail(tx, target)
		if err != nil {
			return store.User{}, "", err
		}
		if recipient == "" {
			return store.User{}, "", ErrEmailPrimary
		}
	}
	if err = replacePassword(tx, user.ID, hash); err != nil {
		return store.User{}, "", err
	}
	if err = tx.Commit(); err != nil {
		return store.User{}, "", err
	}
	return user, recipient, nil
}

// ResetAdministrator is only called by the offline, database-locked recovery command.
func (s *Service) ResetAdministrator(password string) (store.User, error) {
	hash, err := passwordHash(password)
	if err != nil {
		return store.User{}, err
	}
	tx, err := s.DB.DB.Begin()
	if err != nil {
		return store.User{}, err
	}
	defer tx.Rollback()
	var user store.User
	err = tx.QueryRow("SELECT id,username,admin,status,quota,used FROM users WHERE admin=1").Scan(&user.ID, &user.Username, &user.Admin, &user.Status, &user.Quota, &user.Used)
	if errors.Is(err, sql.ErrNoRows) {
		return store.User{}, store.ErrAccountNotFound
	}
	if err != nil {
		return store.User{}, err
	}
	if err = replacePassword(tx, user.ID, hash); err != nil {
		return store.User{}, err
	}
	if err = tx.Commit(); err != nil {
		return store.User{}, err
	}
	return user, nil
}

func replacePassword(tx *sql.Tx, user int64, hash []byte) error {
	if _, err := tx.Exec("UPDATE users SET password=? WHERE id=?", hash, user); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE user_id=?", user); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM upload_tokens WHERE user_id=?", user); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM email_challenges WHERE user_id=?", user)
	return err
}
