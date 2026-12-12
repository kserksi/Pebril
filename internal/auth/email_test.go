package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kserksi/Pebril/internal/store"
)

type emailFixture struct {
	codes   map[string]string
	message string
	fail    bool
}

func (mail *emailFixture) Send(_ context.Context, address, _, body string) error {
	if mail.fail {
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
	finish(EmailRecover, id, mail.codes[replacement], "", "third", nil)
	alice = login("third")

	if _, err := db.DB.Exec("DELETE FROM email_challenges WHERE purpose=?", EmailRecover); err != nil {
		t.Fatal(err)
	}
	id = begin(EmailRecover, "Alice", replacement, nil, false)
	oldCode := mail.codes[replacement]
	mail.fail = true
	if _, sent, err := service.ResetPasswordAndMail(ctx, admin.ID, alice.User.ID, "fourth"); err != nil || sent {
		t.Fatal("Password reset must report mail failure separately", sent, err)
	}
	_ = login("fourth")
	if _, err := service.FinishEmail(ctx, EmailRecover, id, oldCode, "", "overridden", nil); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Administrator reset left an older recovery verification active", err)
	}
	mail.fail = false
	if _, sent, err := service.ResetPasswordAndMail(ctx, admin.ID, alice.User.ID, "fifth"); err != nil || !sent || !strings.Contains(mail.message, "New password: fifth") || !strings.Contains(mail.message, "change this password promptly") {
		t.Fatal("Password notice must report successful delivery and prompt changing the password", sent, err)
	}
}

func TestEmailResendAndAttemptLimit(t *testing.T) {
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
	admin, err := service.Initialize("Admin", "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.Login(admin.Username, "admin-password")
	if err != nil {
		t.Fatal(err)
	}
	mail := &emailFixture{codes: make(map[string]string)}
	service.Mail = mail
	const address = "verified@example.test"
	start := func() (string, error) {
		t.Helper()
		id, _, err := service.StartEmail(ctx, EmailBindPrimary, "", address, "local", &session)
		return id, err
	}
	id, err := start()
	if err != nil {
		t.Fatal(err)
	}
	code := mail.codes[address]
	if _, err := start(); !errors.Is(err, ErrEmailLimit) {
		t.Fatal("Immediate resend was accepted", err)
	}
	if _, err = service.FinishEmail(ctx, EmailBindPrimary, id, code, "", "wrong-password", &session); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Existing account binding must verify its current password", err)
	}
	if _, err := db.DB.Exec("UPDATE email_challenges SET sent=? WHERE challenge=?", time.Now().Add(-emailResendDelay).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	resend, err := start()
	if err != nil || resend == id {
		t.Fatal("Resend did not issue a new challenge", err)
	}
	if _, err := service.FinishEmail(ctx, EmailBindPrimary, id, code, "", "admin-password", &session); !errors.Is(err, ErrEmailCode) {
		t.Fatal("Old challenge survived resend", err)
	}
	for i := 1; i < emailCodeAttempts; i++ {
		if _, err := service.FinishEmail(ctx, EmailBindPrimary, resend, "xxxxxx", "", "", &session); !errors.Is(err, ErrEmailCode) {
			t.Fatal("Unexpected wrong-code outcome", err)
		}
	}
	if _, err := service.FinishEmail(ctx, EmailBindPrimary, resend, mail.codes[address], "", "admin-password", &session); !errors.Is(err, ErrEmailLimit) {
		t.Fatal("Resend reset the attempt budget", err)
	}
}
