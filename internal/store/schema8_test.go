package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kserksi/Pebril/internal/config"
	"github.com/kserksi/Pebril/internal/objectstore"
	"github.com/kserksi/Pebril/internal/testutil"
)

func TestImageHashUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			deploy := config.Deployment{DBDir: t.TempDir()}
			driver, dsn := "sqlite3", filepath.Join(deploy.DBDir, "pebril.db")
			drop := "DROP INDEX images_hash"
			if backend == "mysql" {
				deploy = testutil.MySQLDeployment(t, deploy, "index")
				driver, dsn = "mysql", deploy.MySQLDSN
				drop += " ON images"
			}
			open := func() *Store {
				t.Helper()
				db, err := OpenDeployment(deploy)
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			reject := func() {
				t.Helper()
				if db, err := OpenDeployment(deploy); err == nil {
					db.Close()
					t.Fatal("Invalid database accepted")
				}
			}

			db := open()
			ns := db.Namespace()
			hash := strings.Repeat("c", 64)
			id := strings.Repeat("a", 32)
			testImage(t, db, id, testUser(t, db, "member", false), 123)
			if _, err := db.DB.Exec("UPDATE images SET hash=? WHERE id=?", hash, id); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()

			control, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			exec := func(q string) {
				t.Helper()
				if _, err := control.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			version := func(want int) {
				t.Helper()
				var got int
				if err := control.QueryRow("SELECT MAX(version) FROM schema_migrations").Scan(&got); err != nil || got != want {
					t.Fatalf("schema = %d, want %d, %v", got, want, err)
				}
			}
			check := func() {
				t.Helper()
				db := open()
				defer db.Close()
				version(8)
				image, err := db.Image(id)
				if err != nil || image.Hash != hash || db.Namespace() != ns {
					t.Fatal("Upgrade changed the stored image or deployment", err)
				}
			}
			legacy := "DELETE FROM schema_migrations WHERE version=8"
			if backend == "mysql" {
				legacy = "UPDATE schema_migrations SET version=7 WHERE version=8"
			}
			version(8)
			exec(drop)
			reject() // A marked v8 database must already have the right index.
			version(8)
			exec(legacy)
			check() // Populated schema 7.
			check() // Restart.

			if backend == "mysql" {
				legacy = "DELETE FROM schema_migrations WHERE version=8" // The first upgrade kept row 7.
				// Simulate an interruption between successful DDL and the version insert.
				exec(legacy)
				check()
			}
			exec(legacy)
			exec(drop)
			for _, definition := range []string{"(hash,id)", "(id,hash)", "(hash DESC)"} {
				exec("CREATE INDEX images_hash ON images" + definition)
				reject()
				version(7)
				exec(drop)
			}
			if backend == "mysql" {
				exec("CREATE INDEX images_hash ON images(hash(16))")
				reject()
				version(7)
				exec(drop)
			} else {
				// A failed marker write must roll back the entire SQLite migration.
				exec("CREATE TRIGGER block_upgrade BEFORE INSERT ON schema_migrations WHEN NEW.version=8 BEGIN SELECT RAISE(ABORT,'interrupted'); END")
				reject()
				version(7)
				exec("DROP TRIGGER block_upgrade")
			}
			check()
			exec("INSERT INTO schema_migrations VALUES(9,0)")
			reject()
			version(9)
		})
	}
}

func TestObjectReferenceSourcesAndCleanup(t *testing.T) {
	eachStore(t, mysqlTestLane, func(t *testing.T, db *Store) {
		ctx := context.Background()
		dir := t.TempDir()
		objects, err := objectstore.New(ctx, dir, config.Storage{Backend: "local"}, db.Namespace(), db)
		if err != nil {
			t.Fatal(err)
		}
		user := testUser(t, db, "member", false)
		imageOnly, fileOnly := strings.Repeat("1", 64), strings.Repeat("2", 64)
		shared, absent := strings.Repeat("3", 64), strings.Repeat("4", 64)
		for i, role := range []string{fileOnly, shared, shared} {
			id := strings.Repeat(string(rune('a'+i)), 32)
			testImage(t, db, id, user, 1)
			hash := shared
			if i == 0 {
				hash = imageOnly
			}
			if _, err := db.DB.Exec("UPDATE images SET hash=? WHERE id=?", hash, id); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB.Exec("INSERT INTO image_files(image_id,role,hash,bytes,format,width,height,frames) VALUES(?,'original',?,1,'png',1,1,1)", id, role); err != nil {
				t.Fatal(err)
			}
		}
		for _, h := range []string{imageOnly, fileOnly, shared, absent} {
			want := h != absent
			if got, err := db.HasObjectReferences(h); err != nil || got != want || db.ObjectReferenced(h) != want {
				t.Fatalf("reference %s = %v, want %v, %v", h, got, want, err)
			}
			if err := os.WriteFile(filepath.Join(dir, h), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := db.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.Exec("UPDATE images SET hash=? WHERE hash=?", absent, imageOnly); err != nil {
			t.Fatal(err)
		}
		if got, err := objectReferences(tx, absent); err != nil || !got {
			t.Fatal("Missed uncommitted reference", err)
		}
		if err = tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err = objects.Reconcile(ctx, db.ObjectReferenced); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(filepath.Join(dir, absent)); !os.IsNotExist(err) {
			t.Fatal("Unreferenced object retained", err)
		}

		// Fail the query without closing the store or changing its ownership.
		if _, err = db.DB.Exec("ALTER TABLE image_files RENAME TO unavailable_files"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if _, err := db.DB.Exec("ALTER TABLE unavailable_files RENAME TO image_files"); err != nil {
				t.Error(err)
			}
		}()
		if _, err = db.HasObjectReferences(fileOnly); err == nil {
			t.Fatal("Reference lookup failure was hidden")
		}
		if err = objects.Reconcile(ctx, db.ObjectReferenced); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{imageOnly, fileOnly, shared} {
			if _, err = os.Stat(filepath.Join(dir, h)); err != nil {
				t.Fatal("Lost a referenced or uncertain object", err)
			}
		}
	})
}
