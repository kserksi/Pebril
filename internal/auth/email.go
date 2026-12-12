package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	emailCodeLifetime = 10 * time.Minute
	emailResendDelay  = time.Minute
	emailCodeAttempts = 5
	emailRateWindow   = time.Hour
	emailSeparator    = string(rune(0))
)
const (
	EmailRegister      = "register"
	EmailRecover       = "recover"
	EmailPassword      = "password"
	EmailBindPrimary   = "bind-primary"
	EmailChangePrimary = "change-primary"
	EmailAddAuxiliary  = "add-auxiliary"
)

var (
	ErrEmailInput   = errors.New("Invalid email request")
	ErrEmailCode    = errors.New("Invalid or expired email verification")
	ErrEmailLimit   = errors.New("Too many email requests or incorrect codes. Wait before trying again")
	ErrEmailUsed    = errors.New("This email address is already bound")
	ErrEmailPrimary = errors.New("A verified primary email address is required")
)

type EmailAddress struct {
	Address string `json:"address"`
	Primary bool   `json:"primary"`
}
type emailChallenge struct {
	scope, id, purpose, username, session string
	user                                  sql.NullInt64
	first, second                         string
	firstDigest, secondDigest             string
	expires, sent                         int64
	attempts                              int
}

func (s *Service) Emails(session Session) ([]EmailAddress, error) {
	tx, err := s.DB.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.checkEmailSession(tx, session.User.ID, Digest(session.Token)); err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT address,primary_owner FROM account_emails WHERE user_id=? ORDER BY primary_owner IS NULL,address", session.User.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	emails := []EmailAddress{}
	for rows.Next() {
		var email EmailAddress
		var primary sql.NullInt64
		if err := rows.Scan(&email.Address, &primary); err != nil {
			return nil, err
		}
		email.Primary = primary.Valid
		emails = append(emails, email)
	}
	return emails, rows.Err()
}
func normalizeEmail(value string) (string, error) {
	address, err := mail.ParseAddress(value)
	if err != nil || address.Address != value || len(value) > 254 || strings.ContainsAny(value, " <>\"") {
		return "", ErrEmailInput
	}
	for _, char := range value {
		if char < 33 || char > 126 {
			return "", ErrEmailInput
		}
	}
	return strings.ToLower(value), nil
}
func primaryEmail(tx *sql.Tx, userID int64) (string, error) {
	var address string
	err := tx.QueryRow("SELECT address FROM account_emails WHERE primary_owner=?", userID).Scan(&address)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return address, err
}
func emailAvailable(tx *sql.Tx, address string) error {
	var exists int
	err := tx.QueryRow("SELECT 1 FROM account_emails WHERE address=?", address).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrEmailUsed
}
func (s *Service) checkEmailSession(tx *sql.Tx, userID int64, sessionHash string) error {
	var exists int
	err := tx.QueryRow("SELECT 1 FROM sessions s JOIN users u ON s.user_id=u.id WHERE s.hash=? AND s.user_id=? AND s.expires>? AND u.status='active'", sessionHash, userID, time.Now().UnixMilli()).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCredentials
	}
	return err
}
func (s *Service) codeDigest(challenge, slot, code string) string {
	mac := hmac.New(sha256.New, []byte(s.codeKey))
	_, _ = mac.Write([]byte(strings.Join([]string{challenge, slot, code}, emailSeparator)))
	return hex.EncodeToString(mac.Sum(nil))
}
func newEmailCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}
func emailRate(tx *sql.Tx, key string, now time.Time, maximum int) error {
	window := now.Truncate(emailRateWindow).UnixMilli()
	key = Digest(key)
	var attempts int
	err := tx.QueryRow("SELECT attempts FROM email_rate_limits WHERE subject=? AND window_start=?", key, window).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = tx.Exec("INSERT INTO email_rate_limits(subject,window_start,attempts) VALUES(?,?,1)", key, window)
		return err
	}
	if err != nil {
		return err
	}
	if attempts >= maximum {
		return ErrEmailLimit
	}
	_, err = tx.Exec("UPDATE email_rate_limits SET attempts=attempts+1 WHERE subject=? AND window_start=?", key, window)
	return err
}

func (s *Service) StartEmail(ctx context.Context, purpose, username, address, remote string, session *Session) (string, bool, error) {
	if s.Mail == nil {
		return "", false, ErrMailUnavailable
	}
	if address != "" {
		normalized, err := normalizeEmail(address)
		if err != nil {
			return "", false, err
		}
		address = normalized
	}
	if session != nil {
		if purpose == EmailPassword && address != "" && username != session.User.Username {
			return "", false, ErrEmailInput
		}
		username = session.User.Username
	}
	if !valid(username, "x") {
		return "", false, ErrInput
	}
	id, err := Secret()
	if err != nil {
		return "", false, err
	}
	now := time.Now().UTC()
	tx, err := s.DB.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM email_challenges WHERE expires<=?", now.UnixMilli()); err != nil {
		return "", false, err
	}
	if _, err := tx.Exec("DELETE FROM email_rate_limits WHERE window_start<?", now.Add(-2*emailRateWindow).UnixMilli()); err != nil {
		return "", false, err
	}
	challenge := emailChallenge{id: id, purpose: purpose, username: username, sent: now.UnixMilli(), expires: now.Add(emailCodeLifetime).UnixMilli()}
	challenge.scope = Digest(purpose + emailSeparator + username)
	if purpose == EmailRecover {
		// An unrecognized address must not replace a legitimate recovery request.
		challenge.scope = Digest(purpose + emailSeparator + username + emailSeparator + address)
	}
	if err := s.emailTargets(tx, &challenge, address, session); err != nil {
		return "", false, err
	}
	var old emailChallenge
	err = tx.QueryRow("SELECT expires,sent,attempts FROM email_challenges WHERE scope_hash=?", challenge.scope).
		Scan(&old.expires, &old.sent, &old.attempts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if err == nil {
		if old.attempts >= emailCodeAttempts || now.UnixMilli()-old.sent < emailResendDelay.Milliseconds() {
			return "", false, ErrEmailLimit
		}
		challenge.attempts, challenge.expires = old.attempts, old.expires
		if _, err := tx.Exec("DELETE FROM email_challenges WHERE scope_hash=?", challenge.scope); err != nil {
			return "", false, err
		}
	}
	if err := emailRate(tx, "remote:"+remote, now, 30); err != nil {
		return "", false, err
	}
	if err := emailRate(tx, "user:"+username, now, 12); err != nil {
		return "", false, err
	}
	for _, target := range []string{challenge.first, challenge.second} {
		if target != "" {
			if err := emailRate(tx, "address:"+target, now, 12); err != nil {
				return "", false, err
			}
		}
	}
	firstCode, err := newEmailCode()
	if err != nil {
		return "", false, err
	}
	challenge.firstDigest = s.codeDigest(id, "first", firstCode)
	var secondCode string
	if challenge.second != "" {
		secondCode, err = newEmailCode()
		if err != nil {
			return "", false, err
		}
		challenge.secondDigest = s.codeDigest(id, "second", secondCode)
	}
	_, err = tx.Exec("INSERT INTO email_challenges(scope_hash,challenge,purpose,username,user_id,session_hash,first_address,second_address,first_digest,second_digest,expires,sent,attempts) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		challenge.scope, challenge.id, challenge.purpose, challenge.username, challenge.user, challenge.session,
		challenge.first, challenge.second, challenge.firstDigest, challenge.secondDigest, challenge.expires, challenge.sent, challenge.attempts)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	for _, recipient := range []struct{ address, code string }{{challenge.first, firstCode}, {challenge.second, secondCode}} {
		if recipient.address != "" {
			message := fmt.Sprintf("Your Pebril verification code is %s.\r\n\r\nUse it to complete your Pebril request. If you did not request this code, ignore this email.\r\n", recipient.code)
			if err := s.Mail.Send(ctx, recipient.address, "Pebril verification code", message); err != nil {
				return "", false, ErrMailDelivery
			}
		}
	}
	return challenge.id, secondCode != "", nil
}

func (s *Service) emailTargets(tx *sql.Tx, challenge *emailChallenge, address string, session *Session) error {
	switch challenge.purpose {
	case EmailRegister:
		if session != nil || address == "" {
			return ErrEmailInput
		}
		var admins int
		if err := tx.QueryRow("SELECT count(*) FROM users WHERE admin=1").Scan(&admins); err != nil {
			return err
		}
		if admins != 1 {
			return ErrNotInitialized
		}
		challenge.first = address
		return emailAvailable(tx, address)
	case EmailRecover:
		if session != nil || address == "" {
			return ErrEmailInput
		}
		var userID int64
		err := tx.QueryRow("SELECT u.id FROM users u JOIN account_emails e ON e.primary_owner=u.id WHERE u.username=? AND e.address=? AND u.status='active'", challenge.username, address).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		challenge.user = sql.NullInt64{Int64: userID, Valid: true}
		challenge.first = address
		return nil
	}
	if session == nil {
		return ErrCredentials
	}
	challenge.user = sql.NullInt64{Int64: session.User.ID, Valid: true}
	challenge.session = Digest(session.Token)
	if err := s.checkEmailSession(tx, challenge.user.Int64, challenge.session); err != nil {
		return err
	}
	primary, err := primaryEmail(tx, challenge.user.Int64)
	if err != nil {
		return err
	}
	switch challenge.purpose {
	case EmailBindPrimary:
		if primary != "" || address == "" {
			return ErrEmailInput
		}
		challenge.first = address
		return emailAvailable(tx, address)
	case EmailChangePrimary, EmailAddAuxiliary:
		if primary == "" {
			return ErrEmailPrimary
		}
		if address == "" {
			return ErrEmailInput
		}
		challenge.first, challenge.second = primary, address
		return emailAvailable(tx, address)
	case EmailPassword:
		if primary == "" {
			return ErrEmailPrimary
		}
		challenge.first = primary
		if address == "" {
			return nil
		}
		err := tx.QueryRow("SELECT address FROM account_emails WHERE address=? AND user_id=? AND primary_owner IS NULL", address, challenge.user.Int64).Scan(&challenge.first)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEmailInput
		}
		return err
	default:
		return ErrEmailInput
	}
}

func (s *Service) FinishEmail(ctx context.Context, purpose, id, firstCode, secondCode, password string, session *Session) (string, error) {
	if len(id) != 43 || len(firstCode) > 6 || len(secondCode) > 6 {
		return "", ErrEmailCode
	}
	tx, err := s.DB.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var challenge emailChallenge
	err = tx.QueryRow("SELECT username,user_id,session_hash,first_address,second_address,first_digest,second_digest,attempts FROM email_challenges WHERE challenge=? AND purpose=? AND expires>?", id, purpose, time.Now().UnixMilli()).
		Scan(&challenge.username, &challenge.user, &challenge.session, &challenge.first, &challenge.second, &challenge.firstDigest, &challenge.secondDigest, &challenge.attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrEmailCode
	}
	if err != nil {
		return "", err
	}
	if challenge.session != "" {
		if session == nil || challenge.session != Digest(session.Token) || challenge.user.Int64 != session.User.ID {
			return "", ErrCredentials
		}
		if err := s.checkEmailSession(tx, challenge.user.Int64, challenge.session); err != nil {
			return "", err
		}
	}
	if challenge.attempts >= emailCodeAttempts {
		return "", ErrEmailLimit
	}
	validFirst := hmac.Equal([]byte(s.codeDigest(id, "first", firstCode)), []byte(challenge.firstDigest))
	validSecond := challenge.second == "" || hmac.Equal([]byte(s.codeDigest(id, "second", secondCode)), []byte(challenge.secondDigest))
	if validFirst && validSecond && purpose == EmailBindPrimary {
		var hash []byte
		if err := tx.QueryRow("SELECT password FROM users WHERE id=?", challenge.user.Int64).Scan(&hash); err != nil {
			return "", err
		}
		validFirst = valid(challenge.username, password) && bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil
	}
	if !validFirst || !validSecond || challenge.first == "" {
		if _, err := tx.Exec("UPDATE email_challenges SET attempts=attempts+1 WHERE challenge=?", id); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return "", ErrEmailCode
	}
	if _, err := tx.Exec("DELETE FROM email_challenges WHERE challenge=?", id); err != nil {
		return "", err
	}
	if err := s.applyEmail(tx, purpose, challenge, password); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return challenge.username, nil
}

func (s *Service) applyEmail(tx *sql.Tx, purpose string, challenge emailChallenge, password string) error {
	userID := challenge.user.Int64
	switch purpose {
	case EmailRegister:
		if !valid(challenge.username, password) {
			return ErrInput
		}
		if err := emailAvailable(tx, challenge.first); err != nil {
			return err
		}
		hash, err := passwordHash(password)
		if err != nil {
			return err
		}
		userID, err = registerAccount(tx, challenge.username, hash)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", challenge.first, userID, userID)
		return err
	case EmailPassword, EmailRecover:
		var address string
		query := "SELECT e.address FROM account_emails e JOIN users u ON u.id=e.user_id WHERE u.status='active' AND e.user_id=? AND e.address=?"
		if purpose == EmailRecover {
			query += " AND e.primary_owner=u.id"
		}
		err := tx.QueryRow(query, userID, challenge.first).Scan(&address)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEmailCode
		}
		if err != nil {
			return err
		}
		hash, err := passwordHash(password)
		if err != nil {
			return err
		}
		return replacePassword(tx, userID, hash)
	case EmailBindPrimary, EmailChangePrimary, EmailAddAuxiliary:
		primary, err := primaryEmail(tx, userID)
		if err != nil {
			return err
		}
		address := challenge.second
		var primaryOwner any = userID
		if purpose == EmailBindPrimary {
			if primary != "" {
				return ErrEmailCode
			}
			address = challenge.first
		} else if primary != challenge.first {
			return ErrEmailCode
		}
		if err := emailAvailable(tx, address); err != nil {
			return err
		}
		if purpose == EmailChangePrimary {
			if _, err := tx.Exec("DELETE FROM account_emails WHERE primary_owner=?", userID); err != nil {
				return err
			}
		} else if purpose == EmailAddAuxiliary {
			primaryOwner = nil
		}
		if _, err := tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", address, userID, primaryOwner); err != nil {
			return err
		}
		if purpose != EmailAddAuxiliary {
			_, err = tx.Exec("DELETE FROM email_challenges WHERE user_id=?", userID)
		}
		return err
	default:
		return ErrEmailInput
	}
}
