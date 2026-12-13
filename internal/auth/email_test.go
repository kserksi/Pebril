package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kserksi/Pebril/internal/store"
)

type emailFixture struct {
	codes   map[string]string
	message string
	failTo  string
}

func (mail *emailFixture) Send(_ context.Context, address, _, body string) error {
	if mail.failTo != "" && address == mail.failTo {
		return ErrMailDelivery
	}
	mail.message = body
	if constPrefix := "Your Pebril verification code is "; strings.HasPrefix(body, constPrefix) {
		mail.codes[address] = body[len(constPrefix) : len(constPrefix)+6]
	}
	return nil
}
func TestEmailAccountLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	service, err := New(db)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := service.Initialize("Administrator", "password")
	if err != nil {
		t.Fatal(err)
	}
	const primary, secondary, replacement = "primary@example.test", "secondary@example.test", "replacement@example.test"
	if _, _, err := service.StartEmail(ctx, EmailRegister, "Alice", primary, "local", nil); !errors.Is(err, ErrMailUnavailable) {
		t.Fatal("Registration must require outgoing email", err)
	}
	mail := &emailFixture{codes: make(map[string]string)}
	service.Mail = mail
	begin := func(purpose, username, address string, session *Session, dual bool) string {
		t.Helper()
		id, second, err := service.StartEmail(ctx, purpose, username, address, "local", session)
		if err != nil || second != dual || id == "" {
			t.Fatalf("start %s: second=%v, err=%v", purpose, second, err)
		}
		return id
	}
	finish := func(purpose, id, code, second, password string, session *Session) {
		t.Helper()
		if _, err := service.FinishEmail(ctx, purpose, id, code, second, password, session); err != nil {
			t.Fatalf("finish %s: %v", purpose, err)
		}
	}
	login := func(password string) Session {
		t.Helper()
		session, err := service.Login("Alice", password)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	id := begin(EmailRegister, "Alice", "PRIMARY@example.test", nil, false)
	if _, err := service.Login("Alice", "first"); !errors.Is(err, ErrCredentials) {
		t.Fatal("Unverified signup created an account", err)
	}
	finish(EmailRegister, id, mail.codes[primary], "", "first", nil)
	if _, err := service.FinishEmail(ctx, EmailRegister, id, mail.codes[primary], "", "first", nil); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Consumed registration code could be replayed", err)
	}
	alice := login("first")
	id = begin(EmailAddAuxiliary, "", secondary, &alice, true)
	if _, err := service.FinishEmail(ctx, EmailAddAuxiliary, id, mail.codes[primary], "", "", &alice); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Auxiliary binding accepted only one mailbox verification", err)
	}
	finish(EmailAddAuxiliary, id, mail.codes[primary], mail.codes[secondary], "", &alice)
	if _, _, err := service.StartEmail(ctx, EmailPassword, "alice", secondary, "local", &alice); !errors.Is(err, ErrEmailInput) {
		t.Fatal("Auxiliary use did not match the signed-in username", err)
	}
	delete(mail.codes, secondary)
	id = begin(EmailRecover, "Alice", secondary, nil, false)
	if _, sent := mail.codes[secondary]; sent {
		t.Fatal("Signed-out recovery delivered to an auxiliary address")
	}
	if _, err := service.FinishEmail(ctx, EmailRecover, id, "000000", "", "forbidden", nil); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Auxiliary could recover a password", err)
	}
	token, err := service.IssueToken(alice)
	if err != nil {
		t.Fatal(err)
	}
	id = begin(EmailPassword, "Alice", secondary, &alice, false)
	finish(EmailPassword, id, mail.codes[secondary], "", "second", &alice)
	if _, err := service.Session(alice.Token); !errors.Is(err, ErrCredentials) {
		t.Fatal("Password change left old sessions active", err)
	}
	if _, err := service.UploadUser(token); !errors.Is(err, ErrCredentials) {
		t.Fatal("Password change left upload tokens active", err)
	}
	alice = login("second")
	id = begin(EmailChangePrimary, "", replacement, &alice, true)
	finish(EmailChangePrimary, id, mail.codes[primary], mail.codes[replacement], "", &alice)
	addresses, err := service.Emails(alice)
	if err != nil || len(addresses) != 2 || addresses[0] != (EmailAddress{Address: replacement, Primary: true}) || addresses[1] != (EmailAddress{Address: secondary}) {
		t.Fatal("Incorrect verified address roles", addresses, err)
	}
	id = begin(EmailRecover, "Alice", replacement, nil, false)
	recoveryCode := mail.codes[replacement]
	clear(mail.codes)
	begin(EmailRecover, "Alice", primary, nil, false)
	if len(mail.codes) != 0 {
		t.Fatal("Unmatched recovery delivered a message")
	}
	finish(EmailRecover, id, recoveryCode, "", "third", nil)
	alice = login("third")

	if _, err := db.DB.Exec("DELETE FROM email_challenges WHERE purpose=?", EmailRecover); err != nil {
		t.Fatal(err)
	}
	id = begin(EmailRecover, "Alice", replacement, nil, false)
	oldCode := mail.codes[replacement]
	mail.failTo = replacement
	if _, sent, err := service.ResetPasswordAndMail(ctx, admin.ID, alice.User.ID, "fourth"); err != nil || sent {
		t.Fatal("Password reset must report mail failure separately", sent, err)
	}
	_ = login("fourth")
	if _, err := service.FinishEmail(ctx, EmailRecover, id, oldCode, "", "overridden", nil); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Administrator reset left an older recovery verification active", err)
	}
	mail.failTo = ""
	if _, sent, err := service.ResetPasswordAndMail(ctx, admin.ID, alice.User.ID, "fifth"); err != nil || !sent || !strings.Contains(mail.message, "New password: fifth") || !strings.Contains(mail.message, "change this password promptly") {
		t.Fatal("Password notice must report successful delivery and prompt changing the password", sent, err)
	}
}

func TestEmailResendAndAttemptLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		service, admin, password := accountService(t)
		session, err := service.NewSession(admin)
		if err != nil {
			t.Fatal(err)
		}
		mail := &emailFixture{codes: make(map[string]string)}
		service.Mail = mail
		const address = "verified@example.test"
		if _, _, err := service.StartEmail(ctx, EmailPassword, "", "", "local", &session); !errors.Is(err, ErrEmailPrimary) || len(mail.codes) != 0 {
			t.Fatal("Password change without a primary must require binding", err)
		}
		start := func() (string, error) {
			id, _, err := service.StartEmail(ctx, EmailBindPrimary, "", address, "local", &session)
			return id, err
		}
		id, err := start()
		if err != nil {
			t.Fatal(err)
		}
		code := mail.codes[address]
		clear(mail.codes)
		time.Sleep(time.Minute - time.Millisecond)
		if _, err := start(); !errors.Is(err, ErrEmailLimit) || len(mail.codes) != 0 {
			t.Fatal("Resend was not throttled just before 60 seconds", err)
		}
		if _, err = service.FinishEmail(ctx, EmailBindPrimary, id, code, "", "wrong-password", &session); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Existing account binding must verify its current password", err)
		}
		time.Sleep(time.Millisecond)
		resend, err := start()
		if err != nil || resend == id || mail.codes[address] == "" {
			t.Fatal("Resend did not issue a new challenge at 60 seconds", err)
		}
		if _, err := service.FinishEmail(ctx, EmailBindPrimary, id, code, "", password, &session); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Old challenge survived resend", err)
		}
		for range 4 {
			if _, err := service.FinishEmail(ctx, EmailBindPrimary, resend, "xxxxxx", "", "", &session); !errors.Is(err, ErrEmailCode) {
				t.Fatal("Unexpected wrong-code outcome", err)
			}
		}
		if _, err := service.FinishEmail(ctx, EmailBindPrimary, resend, mail.codes[address], "", password, &session); !errors.Is(err, ErrEmailLimit) {
			t.Fatal("Resend reset the five-attempt budget", err)
		}
		time.Sleep(9*time.Minute - time.Millisecond)
		if _, err := start(); !errors.Is(err, ErrEmailLimit) {
			t.Fatal("Exhausted operation reopened before its deadline", err)
		}
		time.Sleep(time.Millisecond)
		if _, err := start(); err != nil {
			t.Fatal("Resend extended the original ten-minute deadline", err)
		}
	})
}

func TestEmailHourlyLimitPreservesRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, _, _ := accountService(t)
		mail := &emailFixture{codes: make(map[string]string)}
		service.Mail = mail
		const address = "registration@example.test"
		username := randomText(t)
		start := func() (string, error) {
			clear(mail.codes)
			id, _, err := service.StartEmail(t.Context(), EmailRegister, username, address, "local", nil)
			return id, err
		}
		var id string
		var err error
		for range 12 {
			id, err = start()
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
		}
		code := mail.codes[address]
		if _, err := start(); !errors.Is(err, ErrEmailLimit) || len(mail.codes) != 0 {
			t.Fatal("A completed cooldown must not bypass the hourly issuance limit", err)
		}
		if _, err := service.FinishEmail(t.Context(), EmailRegister, id, code, "", randomText(t), nil); err != nil {
			t.Fatal("Hourly limit invalidated an active registration code", err)
		}
	})
}

const testPrimary = "primary@example.test"

func verifiedEmailSession(t *testing.T) (*Service, *emailFixture, Session, string) {
	t.Helper()
	service, _, _ := accountService(t)
	mail := &emailFixture{codes: make(map[string]string)}
	service.Mail = mail
	username, password := randomText(t), randomText(t)
	id, _, err := service.StartEmail(t.Context(), EmailRegister, username, testPrimary, "local", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.FinishEmail(t.Context(), EmailRegister, id, mail.codes[testPrimary], "", password, nil); err != nil {
		t.Fatal(err)
	}
	session, err := service.Login(username, password)
	if err != nil {
		t.Fatal(err)
	}
	clear(mail.codes)
	return service, mail, session, password
}

func TestEmailPrimaryPassword(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, mail, session, password := verifiedEmailSession(t)
		token, err := service.IssueToken(session)
		if err != nil {
			t.Fatal(err)
		}
		start := func() (string, string) {
			t.Helper()
			clear(mail.codes)
			id, second, err := service.StartEmail(t.Context(), EmailPassword, "", "", "local", &session)
			if err != nil || id == "" || second || len(mail.codes) != 1 || len(mail.codes[testPrimary]) != 6 {
				t.Fatal("Default password change must deliver only to the primary", err)
			}
			return id, mail.codes[testPrimary]
		}
		finish := func(id, code, next string) error {
			_, err := service.FinishEmail(t.Context(), EmailPassword, id, code, "", next, &session)
			return err
		}
		id, code := start()
		wrong := "0" + code[1:]
		if wrong == code {
			wrong = "1" + code[1:]
		}
		if err := finish(id, wrong, randomText(t)); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Wrong password change code accepted", err)
		}
		time.Sleep(time.Minute)
		id, code = start()
		time.Sleep(9 * time.Minute)
		if err := finish(id, code, randomText(t)); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Password change accepted at the original deadline", err)
		}
		other, err := service.Login(session.User.Username, password)
		if err != nil {
			t.Fatal("Rejected verification changed the password", err)
		}
		if _, err := service.UploadUser(token); err != nil {
			t.Fatal("Rejected verification revoked the upload token", err)
		}
		id, code = start()
		clear(mail.codes)
		if _, _, err := service.StartEmail(t.Context(), EmailPassword, "", "", "local", &session); !errors.Is(err, ErrEmailLimit) || len(mail.codes) != 0 {
			t.Fatal("Immediate resend did not preserve the existing operation", err)
		}
		time.Sleep(10*time.Minute - time.Millisecond)
		next := randomText(t)
		if err := finish(id, code, next); err != nil {
			t.Fatal("Original code was unusable after throttling", err)
		}
		if err := finish(id, code, randomText(t)); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Consumed password change replayed", err)
		}
		for _, old := range []Session{session, other} {
			if _, err := service.Session(old.Token); !errors.Is(err, ErrCredentials) {
				t.Fatal("Old session still active", err)
			}
		}
		if _, err := service.UploadUser(token); !errors.Is(err, ErrCredentials) {
			t.Fatal("Old upload token still active", err)
		}
		if _, err := service.Login(session.User.Username, password); !errors.Is(err, ErrCredentials) {
			t.Fatal("Old password still active", err)
		}
		if _, err := service.Login(session.User.Username, next); err != nil {
			t.Fatal("New password unusable", err)
		}
	})
}

func TestEmailDualResendDeliveryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, mail, session, _ := verifiedEmailSession(t)
		const auxiliary = "auxiliary@example.test"
		start := func() (string, bool, error) {
			clear(mail.codes)
			return service.StartEmail(t.Context(), EmailAddAuxiliary, "", auxiliary, "local", &session)
		}
		id, second, err := start()
		if err != nil || !second || mail.codes[testPrimary] == "" || mail.codes[auxiliary] == "" {
			t.Fatal("Expected dual verification", err)
		}
		firstCode, secondCode := mail.codes[testPrimary], mail.codes[auxiliary]
		time.Sleep(time.Minute)
		mail.failTo = auxiliary
		if replacement, _, err := start(); !errors.Is(err, ErrMailDelivery) || replacement != "" || len(mail.codes) != 1 || mail.codes[testPrimary] == "" {
			t.Fatal("A failed second delivery must report uncertainty", err)
		}
		if _, err := service.FinishEmail(t.Context(), EmailAddAuxiliary, id, firstCode, secondCode, "", &session); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Previous challenge survived a committed replacement", err)
		}
		mail.failTo = ""
		if _, _, err := start(); !errors.Is(err, ErrEmailLimit) || len(mail.codes) != 0 {
			t.Fatal("Delivery failure bypassed resend delay", err)
		}
		time.Sleep(time.Minute)
		retry, second, err := start()
		if err != nil || !second || retry == id {
			t.Fatal("Explicit retry did not restore dual verification", err)
		}
		if _, err := service.FinishEmail(t.Context(), EmailAddAuxiliary, retry, mail.codes[testPrimary], mail.codes[auxiliary], "", &session); err != nil {
			t.Fatal("Dual verification failed after delivery recovered", err)
		}
	})
}
