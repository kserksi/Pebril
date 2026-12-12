package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kserksi/Pebril/internal/auth"
	"github.com/kserksi/Pebril/internal/config"
	"github.com/kserksi/Pebril/internal/nativeprobe"
	"github.com/kserksi/Pebril/internal/objectstore"
	"github.com/kserksi/Pebril/internal/store"
	"github.com/kserksi/Pebril/internal/testutil"
	"github.com/kserksi/Pebril/internal/uploads"
)

const deletionFixturePassword = "fixture-password"

func TestDeletedAccountExportHTTP(t *testing.T) {
	for _, database := range []string{"sqlite", "mysql"} {
		for _, storage := range []string{"local", "r2"} {
			t.Run(database+"/"+storage, func(t *testing.T) {
				env, objects := newDeletionHTTPEnv(t, database, storage)
				testDeletedAccountExport(t, env, objects)
			})
		}
	}
}

func newDeletionHTTPEnv(t *testing.T, database, backend string) (*visibilityHTTPEnv, *objectstore.Objects) {
	t.Helper()
	r2Config := os.Getenv("PEBRIL_TEST_R2_CONFIG")
	if backend == "r2" && r2Config == "" {
		t.Skip("Real Cloudflare R2 lane not configured")
	}
	d, err := config.LoadDeployment(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if database == "mysql" {
		lane := "deletionhttp"
		if backend == "r2" {
			lane += "r2"
		}
		d = testutil.MySQLDeployment(t, d, lane)
	}
	storage := config.Storage{Backend: "local"}
	if backend == "r2" {
		storage = deletionR2Storage(t, r2Config)
	}
	policy := config.Defaults()
	policy.AllowOriginalDownload = false
	data, err := json.Marshal(struct {
		config.Runtime
		Storage config.Storage `json:"storage"`
	}{policy, storage})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(d.Root, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := config.New(d, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := store.OpenDeployment(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	authentication, err := auth.New(db)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := authentication.Initialize("administrator", deletionFixturePassword)
	if err != nil {
		t.Fatal(err)
	}
	// Seed existing password-only accounts without traversing the new registration route.
	for _, username := range []string{"member", "other"} {
		if _, err = db.DB.Exec("INSERT INTO users(username,password,quota) SELECT ?,password,? FROM users WHERE id=?", username, store.DefaultQuota, admin.ID); err != nil {
			t.Fatal(err)
		}
	}
	session := func(username string) auth.Session {
		t.Helper()
		value, err := authentication.Login(username, deletionFixturePassword)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	upload, err := uploads.New(db, manager, d, "/bin/false", nativeprobe.Result{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(upload.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	objects, err := objectstore.New(ctx, filepath.Join(d.PublicDir, ".objects"), storage, db.Namespace(), db)
	if err != nil {
		t.Fatal("Cannot open the isolated test storage")
	}
	return &visibilityHTTPEnv{
		handler: HandlerWithUploads("0.0.12-test", manager, db, nativeprobe.Result{Ready: true}, authentication, upload),
		db:      db, manager: manager, deployment: d, authentication: authentication, upload: upload,
		admin: session("administrator"), member: session("member"), other: session("other"),
	}, objects
}

func deletionR2Storage(t *testing.T, configuration string) config.Storage {
	t.Helper()
	absolute, err := filepath.Abs(configuration)
	if err != nil {
		t.Fatal("Cannot locate the private R2 test configuration")
	}
	data, err := os.ReadFile(absolute)
	if err != nil {
		t.Fatal("Cannot read the private R2 test configuration")
	}
	var connection config.S3
	if err = json.Unmarshal(data, &connection); err != nil {
		t.Fatal("Invalid private R2 test configuration")
	}
	id, err := uploads.NewID()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(connection.Prefix, "/")
	if base == "" {
		base = "pebril-test"
	}
	connection.Prefix = base + "/deletion-" + id + "/"
	storage := config.Storage{Backend: "s3", S3: &connection}
	if err = storage.Validate(); err != nil {
		t.Fatal("Invalid private R2 configuration or isolated namespace")
	}
	run := func(operation string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "run", "./tests/integration/storage_fixture", "-config", absolute, "-prefix", connection.Prefix, operation)
		cmd.Dir = filepath.Join("..", "..")
		return cmd.Output()
	}
	before, err := run("count")
	var fixtureCount struct {
		Objects int `json:"objects"`
	}
	if err != nil || json.Unmarshal(before, &fixtureCount) != nil || fixtureCount.Objects != 0 {
		t.Fatal("R2 fixture namespace must be empty before the test")
	}
	t.Cleanup(func() {
		if _, err := run("cleanup"); err != nil {
			t.Error("Cannot clean the isolated R2 deletion fixture")
		}
	})
	return storage
}

func seedDeletionImage(t *testing.T, env *visibilityHTTPEnv, objects *objectstore.Objects, owner int64, original, converted, format, cover string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	publish := func(role, content, format string, size int) store.ImageFile {
		t.Helper()
		path := filepath.Join(t.TempDir(), "payload")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		hash, count, err := objects.Publish(ctx, path)
		if err != nil {
			t.Fatal("Cannot publish the test storage payload")
		}
		return store.ImageFile{Role: role, Hash: hash, Bytes: count, Format: format, Width: size, Height: size, Frames: 1}
	}
	result := publish("result", converted, format, 1)
	input := result
	files := []store.ImageFile{result}
	if original != "" {
		input = publish("original", original, "png", 2)
		files = append(files, input)
	}
	if cover != "" {
		files = append(files, publish("cover", cover, "webp", 1))
	}
	id, err := uploads.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if err = env.db.AcceptUpload(id, owner, env.manager.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if err = env.db.Received(id); err != nil {
		t.Fatal(err)
	}
	record := store.Image{ID: id, UserID: owner, State: "queued", Hash: input.Hash, Bytes: input.Bytes, Format: input.Format, Width: input.Width, Height: input.Height, Frames: input.Frames}
	if err = env.db.SaveUpload(record); err != nil {
		t.Fatal(err)
	}
	record, err = env.db.ClaimConversion(id)
	if err != nil {
		t.Fatal(err)
	}
	record.Hash, record.Bytes, record.Format = result.Hash, result.Bytes, result.Format
	record.Width, record.Height, record.Frames = result.Width, result.Height, result.Frames
	if err = env.db.FinishConversion(record, files); err != nil {
		t.Fatal(err)
	}
	return id
}

func testDeletedAccountExport(t *testing.T, env *visibilityHTTPEnv, objects *objectstore.Objects) {
	t.Helper()
	member := env.member
	memberID := member.User.ID
	uploadToken, err := env.authentication.IssueToken(member)
	if err != nil {
		t.Fatal(err)
	}

	originalBytes := strings.Repeat("original-sized image bytes", 4000)
	const publicBytes = "public converted bytes"
	const privateBytes = "resized private converted bytes"
	publicID := seedDeletionImage(t, env, objects, memberID, originalBytes, publicBytes, "png", "")
	privateID := seedDeletionImage(t, env, objects, memberID, "", privateBytes, "webp", "cover bytes excluded from export")
	if err = env.db.SetVisibility(context.Background(), privateID, store.VisibilityPrivate); err != nil {
		t.Fatal(err)
	}
	otherID := seedDeletionImage(t, env, objects, env.other.User.ID, "", "another owner's bytes", "png", "")

	privateKey := env.issuePrivateKey(t, privateID)
	grant, _ := privateGrantResponse(t, env.verifyKey(t, privateID, privateKey.Key))
	privateURL := "/p/" + privateID + "/content"
	privateContentCheck(t, env.contentRequest(t, http.MethodGet, privateURL, grant.Grant, nil), http.StatusOK)
	publicURL := "/image/" + publicID
	visibilityPublicBytes(t, env.request(http.MethodGet, publicURL, "", nil, nil), publicBytes)

	visibilityCheck(t, env.request(http.MethodGet, "/api/v1/images/"+publicID+"/original", "", &member, nil), http.StatusForbidden)

	for _, asset := range []string{"/account/export", "/export.js", "/export-zip.js"} {
		visibilityCheck(t, env.request(http.MethodGet, asset, "", nil, nil), http.StatusOK)
	}
	credentials, err := json.Marshal(map[string]string{"username": member.User.Username, "password": deletionFixturePassword})
	if err != nil {
		t.Fatal(err)
	}
	login := func() *httptest.ResponseRecorder {
		return env.request(http.MethodPost, exportAPI+"/login", string(credentials), nil, nil)
	}
	visibilityCheck(t, login(), http.StatusUnauthorized)

	accountURL := "/api/v1/users/" + strconv.FormatInt(memberID, 10) + "/account"
	visibilityCheck(t, env.request(http.MethodDelete, accountURL, "", &env.other, nil), http.StatusForbidden)
	visibilityNoContent(t, env.request(http.MethodDelete, accountURL, "", &env.admin, nil))
	visibilityCheck(t, env.request(http.MethodGet, publicURL, "", nil, nil), http.StatusNotFound)
	privateContentCheck(t, env.contentRequest(t, http.MethodGet, privateURL, grant.Grant, nil), http.StatusNotFound)
	visibilityCheck(t, env.request(http.MethodGet, "/api/v1/images", "", &member, nil), http.StatusUnauthorized)
	visibilityCheck(t, env.request(http.MethodPost, "/api/v1/uploads", "", nil, map[string]string{"Authorization": "Bearer " + uploadToken}), http.StatusUnauthorized)
	visibilityCheck(t, env.request(http.MethodPost, "/api/v1/login", string(credentials), nil, nil), http.StatusUnauthorized)

	type exportStatus struct {
		CSRF      string `json:"csrf"`
		ExpiresAt int64  `json:"expires_at"`
		Remaining int    `json:"remaining"`
	}
	signIn := func() (*http.Cookie, exportStatus) {
		t.Helper()
		response := login()
		visibilityCheck(t, response, http.StatusOK)
		var session exportStatus
		if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
			t.Fatal(err)
		}
		cookies := response.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != exportCookie || cookies[0].Path != exportAPI ||
			!cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode ||
			session.CSRF == "" || time.Until(time.UnixMilli(session.ExpiresAt)) < store.DeletionWindow-time.Minute {
			t.Fatal("Invalid export-only cookie or window", cookies, session)
		}
		return cookies[0], session
	}
	cookie, session := signIn()
	credential := cookie.Name + "=" + cookie.Value
	visibilityCheck(t, env.request(http.MethodGet, "/api/v1/images", "", nil, map[string]string{"Cookie": credential}), http.StatusUnauthorized)
	visibilityCheck(t, env.request(http.MethodGet, "/api/v1/images", "", nil, map[string]string{"Cookie": sessionCookie + "=" + cookie.Value}), http.StatusUnauthorized)

	exportRequest := func(method, path string) *httptest.ResponseRecorder {
		return env.request(method, exportAPI+path, "", nil, map[string]string{"Cookie": credential, "X-CSRF-Token": session.CSRF})
	}
	expectRemaining := func(response *httptest.ResponseRecorder, want int) {
		t.Helper()
		body := visibilityCheck(t, response, http.StatusOK)
		var value exportStatus
		if err := json.Unmarshal(body, &value); err != nil || value.Remaining != want {
			t.Fatalf("Expected %d attempts remaining, got %s: %v", want, body, err)
		}
	}
	expectRemaining(exportRequest(http.MethodGet, ""), 5)
	visibilityCheck(t, env.request(http.MethodPost, exportAPI+"/attempts", "", nil, map[string]string{"Cookie": credential}), http.StatusForbidden)

	expected := map[string]struct {
		format string
		bytes  string
	}{
		publicID:  {"png", originalBytes},
		privateID: {"webp", privateBytes},
	}
	start := func() string {
		t.Helper()
		body := visibilityCheck(t, exportRequest(http.MethodPost, "/attempts"), http.StatusCreated)
		var manifest struct {
			ID    string              `json:"id"`
			Files []store.ExportEntry `json:"files"`
		}
		if err := json.Unmarshal(body, &manifest); err != nil || manifest.ID == "" || len(manifest.Files) != len(expected) {
			t.Fatalf("Unexpected export file list %s: %v", body, err)
		}
		for _, item := range manifest.Files {
			want, ok := expected[item.ID]
			if !ok || item.Name != item.ID+"."+want.format || item.Bytes != int64(len(want.bytes)) {
				t.Fatalf("Unexpected archive entry %+v", item)
			}
		}
		return "/attempts/" + manifest.ID
	}
	first := start()
	visibilityCheck(t, exportRequest(http.MethodPost, "/attempts"), http.StatusConflict)
	visibilityCheck(t, exportRequest(http.MethodGet, first+"/files/"+otherID), http.StatusNotFound)
	expectRemaining(exportRequest(http.MethodDelete, first), 5)
	visibilityCheck(t, exportRequest(http.MethodGet, first+"/files/"+publicID), http.StatusNotFound)
	visibilityCheck(t, exportRequest(http.MethodPost, first+"/complete"), http.StatusNotFound)
	expectRemaining(exportRequest(http.MethodGet, ""), 5)

	for remaining := 4; remaining >= 0; remaining-- {
		attempt := start()
		for id, entry := range expected {
			response := exportRequest(http.MethodGet, attempt+"/files/"+id)
			body := visibilityCheck(t, response, http.StatusOK)
			if string(body) != entry.bytes || response.Header().Get("Content-Disposition") != "attachment" ||
				response.Header().Get("Content-Length") != strconv.Itoa(len(entry.bytes)) {
				t.Fatalf("Unexpected download headers or payload for %s: %v %q", id, response.Header(), body)
			}
		}
		expectRemaining(exportRequest(http.MethodPost, attempt+"/complete"), remaining)
		expectRemaining(exportRequest(http.MethodPost, attempt+"/complete"), remaining)
	}
	visibilityCheck(t, exportRequest(http.MethodPost, "/attempts"), http.StatusConflict)
	expectRemaining(exportRequest(http.MethodGet, ""), 0)

	visibilityCheck(t, env.request(http.MethodPost, accountURL+"/restore", "", &env.other, nil), http.StatusForbidden)
	visibilityNoContent(t, env.request(http.MethodPost, accountURL+"/restore", "", &env.admin, nil))
	visibilityCheck(t, exportRequest(http.MethodGet, ""), http.StatusUnauthorized)
	visibilityPublicBytes(t, env.request(http.MethodGet, publicURL, "", nil, nil), publicBytes)
	privateContentCheck(t, env.contentRequest(t, http.MethodGet, privateURL, grant.Grant, nil), http.StatusUnauthorized)
	privateError(t, env.verifyKey(t, privateID, privateKey.Key), http.StatusForbidden, "key_revoked")
	visibilityCheck(t, env.request(http.MethodPost, "/api/v1/uploads", "", nil, map[string]string{"Authorization": "Bearer " + uploadToken}), http.StatusUnauthorized)
	visibilityCheck(t, env.request(http.MethodPost, "/api/v1/login", string(credentials), nil, nil), http.StatusOK)

	if _, err = env.db.DB.Exec("UPDATE users SET status='banned' WHERE id=?", memberID); err != nil {
		t.Fatal(err)
	}
	visibilityNoContent(t, env.request(http.MethodDelete, accountURL, "", &env.admin, nil))
	cookie, session = signIn()
	credential = cookie.Name + "=" + cookie.Value
	expectRemaining(exportRequest(http.MethodGet, ""), 5)
	visibilityNoContent(t, env.request(http.MethodPost, accountURL+"/restore", "", &env.admin, nil))
	visibilityCheck(t, env.request(http.MethodPost, "/api/v1/login", string(credentials), nil, nil), http.StatusForbidden)
	visibilityPublicBytes(t, env.request(http.MethodGet, publicURL, "", nil, nil), publicBytes)

	visibilityNoContent(t, env.request(http.MethodDelete, accountURL, "", &env.admin, nil))
	cookie, session = signIn()
	credential = cookie.Name + "=" + cookie.Value
	expectRemaining(exportRequest(http.MethodGet, ""), 5)
	active := start()
	request := httptest.NewRequest(http.MethodGet, visibilityOrigin+exportAPI+active+"/files/"+publicID, nil)
	request.Header.Set("Cookie", credential)
	transfer := &exportExpiryRecorder{ResponseRecorder: httptest.NewRecorder(), afterFirstWrite: func() {
		if _, err = env.db.DB.Exec("UPDATE account_deletions SET expires=? WHERE user_id=?", time.Now().Add(-time.Second).UnixMilli(), memberID); err != nil {
			t.Fatal(err)
		}
		// The transfer checks durable authorization at intervals. Let the
		// current authorization check age out before the next read.
		time.Sleep(300 * time.Millisecond)
	}}
	env.handler.ServeHTTP(transfer, request)
	partial := visibilityCheck(t, transfer.ResponseRecorder, http.StatusOK)
	if transfer.afterFirstWrite != nil || len(partial) == 0 || len(partial) >= len(originalBytes) ||
		string(partial) != originalBytes[:len(partial)] {
		t.Fatalf("Expected a partial in-flight response after expiry, got %d of %d bytes", len(partial), len(originalBytes))
	}
	visibilityCheck(t, login(), http.StatusUnauthorized)
	visibilityCheck(t, exportRequest(http.MethodGet, ""), http.StatusUnauthorized)
	visibilityCheck(t, exportRequest(http.MethodPost, active+"/complete"), http.StatusUnauthorized)
	visibilityCheck(t, env.request(http.MethodPost, accountURL+"/restore", "", &env.admin, nil), http.StatusNotFound)
}

type exportExpiryRecorder struct {
	*httptest.ResponseRecorder
	afterFirstWrite func()
}

func (r *exportExpiryRecorder) Write(body []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(body)
	if after := r.afterFirstWrite; after != nil {
		r.afterFirstWrite = nil
		after()
	}
	return n, err
}
