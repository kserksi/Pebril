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

// FinishEmail serializes expensive password work without holding the only
// business connection. A queued duplicate must re-read the challenge before
// spending CPU, and cancellation while waiting must not consume an attempt.
func (s *Service) FinishEmail(ctx context.Context, purpose, id, firstCode, secondCode, password string, session *Session) (string, error) {
	if len(id) != 43 || len(firstCode) > 6 || len(secondCode) > 6 {
		return "", ErrEmailCode
	}
	request := emailSubmission{
		id: id, purpose: purpose, session: session,
		first: s.codeDigest(id, "first", firstCode), second: s.codeDigest(id, "second", secondCode),
	}
	var prepared *emailCheck
	var hash []byte
	validPassword := true
	switch purpose {
	case EmailRegister, EmailRecover, EmailPassword, EmailBindPrimary:
		select {
		case s.emailWork <- struct{}{}:
			defer func() { <-s.emailWork }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
		check, err := s.prepareEmail(ctx, request)
		if err != nil {
			return "", err
		}
		prepared = &check
		if purpose == EmailBindPrimary {
			validPassword = valid(check.challenge.username, password) && bcrypt.CompareHashAndPassword(check.verifier, []byte(password)) == nil
		} else {
			if purpose == EmailRegister && !valid(check.challenge.username, password) {
				return "", ErrInput
			}
			hash, err = passwordHash(password)
			if err != nil {
				return "", err
			}
		}
	}
	return s.completeEmail(ctx, request, prepared, hash, validPassword)
}

type emailSubmission struct {
	id, purpose, first, second string
	session                    *Session
}

type emailCheck struct {
	challenge emailChallenge
	verifier  []byte
}

func (s *Service) prepareEmail(ctx context.Context, request emailSubmission) (emailCheck, error) {
	tx, err := s.DB.DB.BeginTx(ctx, nil)
	if err != nil {
		return emailCheck{}, err
	}
	defer tx.Rollback()
	return s.checkEmail(tx, request)
}

func (s *Service) completeEmail(ctx context.Context, request emailSubmission, prepared *emailCheck, hash []byte, validPassword bool) (string, error) {
	tx, err := s.DB.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	current, err := s.checkEmail(tx, request)
	if err != nil {
		return "", err
	}
	// A resend, expiry, changed mailbox, reset, revocation or deletion while
	// bcrypt ran invalidates the original operation.
	if prepared != nil && (prepared.challenge != current.challenge || !hmac.Equal(prepared.verifier, current.verifier)) {
		return "", ErrEmailCode
	}
	if !validPassword {
		return "", failEmailAttempt(tx, request.id)
	}
	if _, err := tx.Exec("DELETE FROM email_challenges WHERE challenge=?", request.id); err != nil {
		return "", err
	}
	if err := s.applyEmail(tx, request.purpose, current.challenge, hash); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return current.challenge.username, nil
}

func failEmailAttempt(tx *sql.Tx, id string) error {
	if _, err := tx.Exec("UPDATE email_challenges SET attempts=attempts+1 WHERE challenge=?", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return ErrEmailCode
}

// An invalid submission commits just its attempt. Valid submissions leave the
// transaction open so the caller can apply all credential changes atomically.
func (s *Service) checkEmail(tx *sql.Tx, request emailSubmission) (emailCheck, error) {
	challenge := emailChallenge{id: request.id, purpose: request.purpose}
	err := tx.QueryRow("SELECT username,user_id,session_hash,first_address,second_address,first_digest,second_digest,attempts,expires FROM email_challenges WHERE challenge=? AND purpose=? AND expires>?", request.id, request.purpose, time.Now().UnixMilli()).
		Scan(&challenge.username, &challenge.user, &challenge.session, &challenge.first, &challenge.second, &challenge.firstDigest, &challenge.secondDigest, &challenge.attempts, &challenge.expires)
	if errors.Is(err, sql.ErrNoRows) {
		return emailCheck{}, ErrEmailCode
	}
	if err != nil {
		return emailCheck{}, err
	}
	if challenge.session != "" {
		session := request.session
		if session == nil || challenge.session != Digest(session.Token) || challenge.user.Int64 != session.User.ID {
			return emailCheck{}, ErrCredentials
		}
		if err := s.checkEmailSession(tx, challenge.user.Int64, challenge.session); err != nil {
			return emailCheck{}, err
		}
	}
	if challenge.attempts >= emailCodeAttempts {
		return emailCheck{}, ErrEmailLimit
	}
	validFirst := hmac.Equal([]byte(request.first), []byte(challenge.firstDigest))
	validSecond := challenge.second == "" || hmac.Equal([]byte(request.second), []byte(challenge.secondDigest))
	if !validFirst || !validSecond || challenge.first == "" {
		return emailCheck{}, failEmailAttempt(tx, request.id)
	}
	check := emailCheck{challenge: challenge}
	switch request.purpose {
	case EmailRegister:
		err = emailAvailable(tx, challenge.first)
	case EmailPassword, EmailRecover:
		query := "SELECT u.password FROM account_emails e JOIN users u ON u.id=e.user_id WHERE u.status='active' AND u.username=? AND e.user_id=? AND e.address=?"
		if request.purpose == EmailRecover {
			query += " AND e.primary_owner=u.id"
		}
		err = tx.QueryRow(query, challenge.username, challenge.user.Int64, challenge.first).Scan(&check.verifier)
	case EmailBindPrimary:
		if err = emailAvailable(tx, challenge.first); err != nil {
			return emailCheck{}, err
		}
		err = tx.QueryRow("SELECT password FROM users WHERE id=? AND username=? AND status='active' AND NOT EXISTS (SELECT 1 FROM account_emails WHERE primary_owner=users.id)", challenge.user.Int64, challenge.username).Scan(&check.verifier)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return emailCheck{}, ErrEmailCode
	}
	return check, err
}

func (s *Service) applyEmail(tx *sql.Tx, purpose string, challenge emailChallenge, hash []byte) error {
	userID := challenge.user.Int64
	switch purpose {
	case EmailRegister:
		id, err := registerAccount(tx, challenge.username, hash)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", challenge.first, id, id)
		return err
	case EmailPassword, EmailRecover:
		return replacePassword(tx, userID, hash)
	case EmailBindPrimary:
		if _, err := tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", challenge.first, userID, userID); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM email_challenges WHERE user_id=?", userID)
		return err
	case EmailChangePrimary, EmailAddAuxiliary:
		primary, err := primaryEmail(tx, userID)
		if err != nil {
			return err
		}
		if primary != challenge.first {
			return ErrEmailCode
		}
		if err := emailAvailable(tx, challenge.second); err != nil {
			return err
		}
		if purpose == EmailAddAuxiliary {
			_, err = tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,NULL)", challenge.second, userID)
			return err
		}
		if _, err = tx.Exec("DELETE FROM account_emails WHERE primary_owner=?", userID); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", challenge.second, userID, userID); err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM email_challenges WHERE user_id=?", userID)
		return err
	default:
		return ErrEmailInput
	}
}
