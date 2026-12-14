package store_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kserksi/Pebril/internal/config"
	"github.com/kserksi/Pebril/internal/store"
	"github.com/kserksi/Pebril/internal/testutil"
)

func TestAccountLifecycleSchemaUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			deploy := config.Deployment{DBDir: filepath.Join(t.TempDir(), "db")}
			if backend == "mysql" {
				deploy = testutil.MySQLDeployment(t, deploy, "lifecycle")
			}
			db, err := store.OpenDeployment(deploy)
			if err != nil {
				t.Fatal(err)
			}
			// Save the supported v6 layout with a legacy account and a stored reference.
			// On MySQL, retain one v7 table to exercise resuming partially applied DDL.
			for _, table := range []string{"expired_objects", "export_attempts", "export_sessions", "account_deletions", "email_challenges", "email_rate_limits", "account_emails"} {
				if backend == "mysql" && table == "account_emails" {
					continue
				}
				if _, err := db.DB.Exec("DROP TABLE " + table); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			const sql = "INSERT INTO users(id,username,password,admin,quota,used) VALUES(1,'owner',?,1,?,0),(2,'member',?,0,?,11),(3,'other',?,0,?,11)"
			if _, err := db.DB.Exec(sql, []byte("admin"), store.DefaultQuota, []byte("user"), store.DefaultQuota, []byte("other"), store.DefaultQuota); err != nil {
				db.Close()
				t.Fatal(err)
			}
			shared := strings.Repeat("a", 64)
			for i, id := range []string{strings.Repeat("1", 32), strings.Repeat("2", 32)} {
				if _, err := db.DB.Exec("INSERT INTO images(id,user_id,state,policy,created_at,error,hash) VALUES(?,?,'completed','{}',1,'',?)", id, i+2, shared); err != nil {
					db.Close()
					t.Fatal(err)
				}
				if _, err := db.DB.Exec("INSERT INTO image_files(image_id,role,hash,bytes,format,width,height,frames) VALUES(?,'original',?,11,'png',1,1,1)", id, shared); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			drop := "DROP INDEX images_hash"
			priorVersion := "DELETE FROM schema_migrations WHERE version>=7"
			if backend == "mysql" {
				drop += " ON images"
				priorVersion = "UPDATE schema_migrations SET version=6 WHERE version=8"
			}
			if _, err := db.DB.Exec(drop); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if _, err := db.DB.Exec(priorVersion); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()

			db, err = store.OpenDeployment(deploy)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version int
			if err = db.DB.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&version); err != nil || version != 8 {
				t.Fatalf("schema = %d, %v", version, err)
			}
			user, err := db.User(2)
			if err != nil || user.Username != "member" || user.Used != 11 {
				t.Fatalf("legacy account changed: %+v, %v", user, err)
			}
			now := time.Now()
			if _, err = db.BeginAccountDeletion(1, 2, now); err != nil {
				t.Fatal(err)
			}
			grant, err := db.CreateExportSession(2, []byte("user"), strings.Repeat("a", 64), strings.Repeat("a", 43), now)
			if err != nil {
				t.Fatal(err)
			}
			attempt, files, err := db.StartExport(grant, now)
			if err != nil || len(files) != 1 || files[0].Bytes != 11 {
				t.Fatalf("export inventory = %v, %v", files, err)
			}
			if remaining, err := db.EndExport(grant, attempt, true, now); err != nil || remaining != 4 {
				t.Fatalf("remaining = %d, %v", remaining, err)
			}
			expired := now.Add(store.DeletionWindow)
			users, err := db.ClaimExpiredAccounts(expired)
			if err != nil || len(users) != 1 || users[0] != 2 {
				t.Fatalf("expired = %v, %v", users, err)
			}
			if err := db.RestoreAccount(1, 2, expired); !errors.Is(err, store.ErrExportUnavailable) {
				t.Fatal("Expired account was restorable", err)
			}
			if err := db.DropExpiredAccountImages(2); err != nil {
				t.Fatal(err)
			}
			queue, err := db.ExpiredObjects(2)
			if err != nil || len(queue) != 1 || queue[0].Hash != shared {
				t.Fatalf("outbox = %v, %v", queue, err)
			}
			sharedStillOwned, err := db.HasObjectReferences(shared)
			if err != nil || !sharedStillOwned {
				t.Fatal("other account's stored bytes lost their reference", err)
			}
			if err = db.ForgetExpiredObject(2, queue[0]); err != nil {
				t.Fatal(err)
			}
			if err = db.FinishExpiredAccount(2); err != nil {
				t.Fatal(err)
			}
			if _, err = db.User(2); err == nil {
				t.Fatal("expired account still exists")
			}
		})
	}
}
