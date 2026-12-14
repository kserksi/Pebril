package auth

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kserksi/Pebril/internal/config"
	"github.com/kserksi/Pebril/internal/store"
	"github.com/kserksi/Pebril/internal/testutil"
	"golang.org/x/crypto/bcrypt"
)

func TestEmailFinishInterleavings(t *testing.T) {
	for _, backend := range []string{"sqlite", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			deploy := config.Deployment{DBDir: t.TempDir()}
			if backend == "mysql" {
				deploy = testutil.MySQLDeployment(t, deploy, "password")
			}
			db, err := store.OpenDeployment(deploy)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			service, err := New(db)
			if err != nil {
				t.Fatal(err)
			}
			mail := &emailFixture{codes: make(map[string]string)}
			service.Mail = mail
			admin, err := service.Initialize(randomText(t), randomText(t))
			if err != nil {
				t.Fatal(err)
			}
			for _, scenario := range []string{"duplicate", "logout", "deletion", "admin reset", "verifier", "mailbox", "expiry", "attempts", "cancelled wait"} {
				t.Run(scenario, func(t *testing.T) {
					ctx := t.Context()
					must := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					username := randomText(t)
					result, err := db.DB.Exec("INSERT INTO users(username,password,quota) VALUES(?,?,?)", username, service.dummy, store.DefaultQuota)
					must(err)
					uid, err := result.LastInsertId()
					must(err)
					user, err := db.User(uid)
					must(err)
					address := username + "@example.test"
					_, err = db.DB.Exec("INSERT INTO account_emails(address,user_id,primary_owner) VALUES(?,?,?)", address, uid, uid)
					must(err)
					session, err := service.NewSession(user)
					must(err)
					token, err := service.IssueToken(session)
					must(err)
					purpose := EmailPassword
					signedIn := &session
					if scenario == "admin reset" || scenario == "mailbox" || scenario == "verifier" {
						purpose, signedIn = EmailRecover, nil
					}
					target := ""
					if signedIn == nil {
						target = address
					}
					id, _, err := service.StartEmail(ctx, purpose, username, target, "local", signedIn)
					must(err)
					code := mail.codes[address]
					password := randomText(t)
					finish := func(ctx context.Context, code string) error {
						_, err := service.FinishEmail(ctx, purpose, id, code, "", password, signedIn)
						return err
					}
					currentHash := func() []byte {
						var hash []byte
						must(db.DB.QueryRow("SELECT password FROM users WHERE id=?", uid).Scan(&hash))
						return hash
					}
					if scenario == "duplicate" {
						start := make(chan struct{})
						done := make(chan error, 2)
						for range 2 {
							go func() { <-start; done <- finish(ctx, code) }()
						}
						close(start)
						first, second := <-done, <-done
						if first != nil {
							first, second = second, first
						}
						if first != nil || !errors.Is(second, ErrEmailCode) {
							t.Fatal("Expected one winner", first, second)
						}
						hash := currentHash()
						cost, err := bcrypt.Cost(hash)
						if err != nil || cost != PasswordCost || bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
							t.Fatal("Incorrect password or cost", err)
						}
						if _, err = service.Session(session.Token); !errors.Is(err, ErrCredentials) {
							t.Fatal("Session retained", err)
						}
						if _, err = service.UploadUser(token); !errors.Is(err, ErrCredentials) {
							t.Fatal("Token retained", err)
						}
						return
					}
					if scenario == "cancelled wait" {
						service.emailWork <- struct{}{}
						cancelled, cancel := context.WithCancel(ctx)
						cancel()
						err = finish(cancelled, code)
						<-service.emailWork
						if !errors.Is(err, context.Canceled) {
							t.Fatal("Expected cancelled wait", err)
						}
						var attempts int
						must(db.DB.QueryRow("SELECT attempts FROM email_challenges WHERE challenge=?", id).Scan(&attempts))
						if attempts != 0 {
							t.Fatal("Cancellation consumed an attempt")
						}
						return
					}

					// Interleave a competing operation exactly between the two snapshots.
					// No wall-clock guess about how long bcrypt will take is required.
					request := emailSubmission{id: id, purpose: purpose, session: signedIn, first: service.codeDigest(id, "first", code)}
					checked, err := service.prepareEmail(ctx, request)
					must(err)
					want := ErrEmailCode
					switch scenario {
					case "logout":
						must(service.Logout(session.Token))
						want = ErrCredentials
					case "deletion":
						_, err = db.BeginAccountDeletion(admin.ID, uid, time.Now())
						must(err)
					case "admin reset":
						_, err = service.ResetPassword(admin.ID, uid, randomText(t))
						must(err)
					case "verifier":
						var replacement []byte
						must(db.DB.QueryRow("SELECT password FROM users WHERE id=?", admin.ID).Scan(&replacement))
						_, err = db.DB.Exec("UPDATE users SET password=? WHERE id=?", replacement, uid)
						must(err)
					case "mailbox":
						_, err = db.DB.Exec("DELETE FROM account_emails WHERE user_id=?", uid)
						must(err)
					case "expiry":
						_, err = db.DB.Exec("UPDATE email_challenges SET expires=0 WHERE challenge=?", id)
						must(err)
					case "attempts":
						for range emailCodeAttempts {
							if err = finish(ctx, "wrong"); !errors.Is(err, ErrEmailCode) {
								t.Fatal(err)
							}
						}
						want = ErrEmailLimit
					}
					before := currentHash()
					_, err = service.completeEmail(ctx, request, &checked, []byte("stale"), true)
					if !errors.Is(err, want) || !bytes.Equal(before, currentHash()) {
						t.Fatalf("stale completion returned %v, want %v and unchanged password", err, want)
					}
				})
			}
		})
	}
}
