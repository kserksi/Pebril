package auth

import (
	"database/sql"
	"errors"
	"time"

	"github.com/kserksi/Pebril/internal/store"
	"golang.org/x/crypto/bcrypt"
)

func (s *Service) LoginExport(username, password string, now time.Time) (string, store.ExportSession, error) {
	var id int64
	var verifier []byte
	err := s.DB.DB.QueryRow("SELECT id,password FROM users WHERE username=? AND status='deleted'", username).Scan(&id, &verifier)
	if errors.Is(err, sql.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(s.dummy, []byte(password))
		return "", store.ExportSession{}, ErrCredentials
	}
	if err != nil {
		return "", store.ExportSession{}, err
	}
	if bcrypt.CompareHashAndPassword(verifier, []byte(password)) != nil {
		return "", store.ExportSession{}, ErrCredentials
	}
	token, err := Secret()
	if err != nil {
		return "", store.ExportSession{}, err
	}
	csrf, err := Secret()
	if err != nil {
		return "", store.ExportSession{}, err
	}
	grant, err := s.DB.CreateExportSession(id, verifier, Digest(token), csrf, now)
	return token, grant, err
}
