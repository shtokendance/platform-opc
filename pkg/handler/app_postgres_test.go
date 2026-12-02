package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"weknora-tokendance/pkg/deploy"
	"weknora-tokendance/pkg/model"
)

func TestApplicationPostgresUpgradeAndRecycle(t *testing.T) {
	port := os.Getenv("OPC_TEST_APP_POSTGRES_PORT")
	if port == "" {
		t.Skip("requires an isolated PostgreSQL fixture")
	}
	h, router := setupTestAppHandler(t)
	ctx := t.Context()
	router.GET("/recovery", h.AdminListAppResourceRecovery)
	router.POST("/recovery/:id", h.AdminUpdateAppResourceRecovery)
	captain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/login":
			_, _ = w.Write([]byte(`{"status":100,"data":{"token":"test"}}`))
		case "/api/v2/user/apps/appDefinitions/delete":
			_, _ = w.Write([]byte(`{"status":100}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer captain.Close()
	h.SetCapRoverClient(deploy.NewCapRoverClient(captain.URL, "test", "apps.example.test"))
	source := model.DeployResource{ID: "pg-recovery", Name: "Local PostgreSQL fixture", Type: "postgres", Enabled: true, IsDefault: true,
		EnvVars: map[string]string{"DATABASE_URL": "postgresql://platform_fixture@127.0.0.1:" + port + "/postgres?sslmode=disable"}}
	if err := h.storage.UpsertDeployResource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	app := model.DeployedApp{ID: uuid.New(), Slug: "recycle-app", Name: "Recycle fixture", Status: model.AppStatusRunning}
	if err := h.storage.CreateOrUpdateApp(ctx, &app); err != nil {
		t.Fatal(err)
	}
	resource, err := newApplicationPostgres(app.Slug, app.CreatedBy, "", app.ID, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
		t.Fatal(err)
	}
	populated, err := pgx.Connect(ctx, resource.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := populated.Exec(ctx, "CREATE TABLE version_fixture (value int); INSERT INTO version_fixture VALUES (7)"); err != nil {
		t.Fatal(err)
	}
	if err := populated.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
		t.Fatalf("second publish: %v", err)
	}
	populated, err = pgx.Connect(ctx, resource.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	var value int
	if err := populated.QueryRow(ctx, "SELECT value FROM version_fixture").Scan(&value); err != nil || value != 7 {
		t.Fatalf("second publish lost existing data: %d (%v)", value, err)
	}
	if err := populated.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.storage.UpsertDeployResource(ctx, &resource); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	removed := request(http.MethodDelete, "/api/v1/apps/"+app.Slug+"?app_id="+app.ID.String()+"&database_action=recycle", "", http.StatusOK)
	var entries struct{ Resources []model.AppResourceRecovery }
	if err := json.Unmarshal(request(http.MethodGet, "/recovery", "", http.StatusOK).Body.Bytes(), &entries); err != nil || len(entries.Resources) != 1 {
		t.Fatalf("invalid recovery inventory: %+v (%v)", entries, err)
	}
	entry := entries.Resources[0]
	if entry.State != "quarantined" || entry.RecoveryName == resource.DatabaseName || entry.AvailableAt == nil {
		t.Fatalf("database was not quarantined: %+v, delete response: %s", entry, removed.Body)
	}
	originalID := app.ID
	app.ID = uuid.New()
	replacement, err := newApplicationPostgres(app.Slug, app.CreatedBy, "", app.ID, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ensureApplicationPostgres(ctx, replacement); err != nil {
		t.Fatalf("same-slug replacement failed: %v", err)
	}
	admin, err := pgx.Connect(ctx, source.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	if marker, err := applicationPostgresMarker(ctx, admin, entry.RecoveryName); err != nil || marker != "opc:application:"+originalID.String() {
		t.Fatalf("recovery database marker: %q (%v)", marker, err)
	}
	path := "/recovery/" + entry.ID.String()
	request(http.MethodPost, path, `{"action":"purge","confirm":"`+entry.RecoveryName+`"}`, http.StatusConflict)
	if err := h.storage.DeployDB().Model(&entry).Update("available_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, path, `{"action":"purge","confirm":"`+entry.RecoveryName+`"}`, http.StatusOK)
	if _, err := applicationPostgresMarker(ctx, admin, entry.RecoveryName); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("quarantined database still exists: %v", err)
	}
	if marker, err := applicationPostgresMarker(ctx, admin, replacement.DatabaseName); err != nil || marker != "opc:application:"+app.ID.String() {
		t.Fatalf("replacement database was changed: %q (%v)", marker, err)
	}
}

func TestUpgradeKeepsUnmarkedDatabaseFromActiveManualConfiguration(t *testing.T) {
	port := os.Getenv("OPC_TEST_APP_POSTGRES_PORT")
	if port == "" {
		t.Skip("requires an isolated PostgreSQL fixture")
	}
	h, _ := setupTestAppHandler(t)
	ctx := t.Context()
	source := model.DeployResource{ID: "pg-existing", Name: "PostgreSQL fixture", Type: "postgres", Enabled: true, IsDefault: true,
		EnvVars: map[string]string{"DATABASE_URL": "postgresql://platform_fixture@127.0.0.1:" + port + "/postgres?sslmode=disable"}}
	if err := h.storage.UpsertDeployResource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	app := model.DeployedApp{ID: uuid.New(), Slug: "legacy-manual", Name: "Legacy fixture", Status: model.AppStatusRunning, CurrentVersion: 1}
	if err := h.storage.CreateOrUpdateApp(ctx, &app); err != nil {
		t.Fatal(err)
	}
	name := applicationPostgresName(app.Slug)
	configs := []model.AppConfigItem{{Key: "DATABASE_URL", ValueSource: "manual",
		Value: strings.Replace(source.EnvVars["DATABASE_URL"], "/postgres?", "/"+name+"?", 1)}}
	raw, err := json.Marshal(configs)
	if err != nil {
		t.Fatal(err)
	}
	active := model.AppDeploymentVersion{ID: uuid.New(), AppSlug: app.Slug, Version: 1, Status: model.AppStatusRunning,
		IsActive: true, AppConfigJSON: string(raw), ResourceIDsJSON: "[]"}
	if err := h.storage.CreateAppVersion(ctx, &active); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, source.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if err := h.ensureManualApplicationPostgres(ctx, app.Slug, configs, nil); err != nil {
		t.Fatalf("unchanged database was blocked: %v", err)
	}
	if marker, err := applicationPostgresMarker(ctx, conn, name); err != nil || marker != "" {
		t.Fatalf("legacy database was unexpectedly claimed: %q (%v)", marker, err)
	}
}

func TestPublishCreatesMissingApplicationPostgresWithManualConfiguration(t *testing.T) {
	port := os.Getenv("OPC_TEST_APP_POSTGRES_PORT")
	if port == "" {
		t.Skip("requires an isolated PostgreSQL fixture")
	}
	h, router := setupTestAppHandler(t)
	ctx := t.Context()
	source := model.DeployResource{ID: "pg-fixture", Name: "PostgreSQL fixture", Type: "postgres", Enabled: true, IsDefault: true,
		EnvVars: map[string]string{"DATABASE_URL": "postgresql://platform_fixture@127.0.0.1:" + port + "/postgres?sslmode=disable"}}
	if err := h.storage.UpsertDeployResource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(ctx, source.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	for _, tc := range []struct {
		slug    string
		configs []model.AppConfigItem
		created bool
	}{
		{"manual-app", []model.AppConfigItem{{Key: "DB_HOST", Value: "127.0.0.1"}, {Key: "DB_PORT", Value: port}, {Key: "DB_USER", Value: "platform_fixture"}, {Key: "DB_NAME", Value: "app_manual_app"}}, true},
		{"manual-url", []model.AppConfigItem{{Key: "DATABASE_URL", Value: strings.Replace(source.EnvVars["DATABASE_URL"], "/postgres?", "/app_manual_url?", 1)}}, true},
		{"external-db", []model.AppConfigItem{{Key: "DB_HOST", Value: "external.example.invalid"}, {Key: "DB_PORT", Value: port}, {Key: "DB_USER", Value: "platform_fixture"}, {Key: "DB_NAME", Value: "app_external_db"}}, false},
		{"other-name", []model.AppConfigItem{{Key: "DB_HOST", Value: "127.0.0.1"}, {Key: "DB_PORT", Value: port}, {Key: "DB_USER", Value: "platform_fixture"}, {Key: "DB_NAME", Value: "custom_fixture_db"}}, false},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			for i := range tc.configs {
				tc.configs[i].ValueSource = "manual"
			}
			config, err := json.Marshal(tc.configs)
			if err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			for key, value := range map[string]string{"slug": tc.slug, "name": tc.slug, "app_config": string(config)} {
				if err := writer.WriteField(key, value); err != nil {
					t.Fatal(err)
				}
			}
			for field, filename := range map[string]string{"app_tar": "app.tar", "skill_zip": "skill.zip"} {
				part, err := writer.CreateFormFile(field, filename)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := part.Write([]byte("test fixture")); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/apps/publish", &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != http.StatusAccepted {
				t.Fatalf("publish returned %d: %s", res.Code, res.Body)
			}
			name := "app_" + strings.ReplaceAll(tc.slug, "-", "_")
			var exists bool
			if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil || exists != tc.created {
				t.Fatalf("database %s exists=%v, want %v: %v", name, exists, tc.created, err)
			}
			if tc.slug == "other-name" {
				if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'custom_fixture_db')").Scan(&exists); err != nil || exists {
					t.Fatalf("custom database must remain unmanaged: exists=%v, err=%v", exists, err)
				}
			}
			if tc.created {
				app, err := h.storage.GetAppBySlug(ctx, tc.slug)
				if err != nil {
					t.Fatal(err)
				}
				resource, err := h.storage.GetDeployResourceByID(ctx, "appdb-"+tc.slug+"--"+strings.ReplaceAll(app.ID.String(), "-", ""))
				if err != nil || resource.DatabaseName != name {
					t.Fatalf("manually provisioned database has no resource record: %v", err)
				}
			}
		})
	}
	t.Run("archived delivery before build", func(t *testing.T) {
		const slug, name = "manual-archive", "app_manual_archive"
		sourceDSN := strings.Replace(source.EnvVars["DATABASE_URL"], "/postgres?", "/"+name+"?", 1)
		configs, err := json.Marshal([]model.AppConfigItem{{Key: "DATABASE_URL", Value: sourceDSN, ValueSource: "manual"}})
		if err != nil {
			t.Fatal(err)
		}
		app := model.DeployedApp{ID: uuid.New(), Slug: slug, Name: slug, Status: model.AppStatusBuilding}
		attempt := model.AppDeploymentVersion{ID: uuid.New(), AppSlug: slug, RequestID: uuid.NewString(),
			Status: model.AppStatusBuilding, DeliveryRevision: uuid.New(), DeliveryStep: deliveryDomainBuildQueued,
			AppConfigJSON: string(configs), ResourceIDsJSON: "[]", APIsSummaryJSON: "[]", PagesSummaryJSON: "[]"}
		store := h.resolveArtifactStore(ctx)
		if err := h.archivePublishArtifacts(ctx, store, &attempt, "apps/"+slug+"/attempts/"+attempt.ID.String(), nil,
			[]byte("approved archive"), []byte("approved skill"), []byte(`{"format":1,"contract":{}}`)); err != nil {
			t.Fatal(err)
		}
		if err := h.storage.SavePublishedAppAndVersion(ctx, &app, &attempt); err != nil {
			t.Fatal(err)
		}
		var registered atomic.Bool
		cap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/login":
				_, _ = w.Write([]byte(`{"status":100,"data":{"token":"test"}}`))
			case "/api/v2/user/system/application-storage/":
				_, _ = w.Write([]byte(`{"status":100,"data":{"volumeRoots":[]}}`))
			case "/api/v2/user/apps/appDefinitions/register-candidate":
				conn, err := pgx.Connect(r.Context(), sourceDSN)
				if err != nil {
					t.Errorf("Deploy reached before the application database was ready: %v", err)
				} else {
					_ = conn.Close(r.Context())
					registered.Store(true)
				}
				_, _ = w.Write([]byte(`{"status":1000}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer cap.Close()
		h.SetCapRoverClient(deploy.NewCapRoverClient(cap.URL, "test", "apps.example.test"))
		h.executeAppDelivery(ctx, attempt)
		if !registered.Load() {
			t.Fatal("Deploy did not observe a ready application database before registration")
		}
	})
}

func TestPrepareApplicationPostgresKeepsSharedCredentialsAndAllocatesDistinctNames(t *testing.T) {
	h, router := setupTestAppHandler(t)
	router.POST("/postgres/:slug", func(c *gin.Context) {
		c.Set(appOwnerKey, c.GetHeader("X-Test-Subject"))
		h.PrepareApplicationPostgres(c)
	})
	prepare := func(slug string) model.ResourceSummary {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/postgres/"+slug, strings.NewReader(`{"resource_id":"pg-test"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Test-Subject", "fixture-owner")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var result model.ResourceSummary
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.ID == "" {
			t.Fatalf("prepare failed: %d %s", response.Code, response.Body.String())
		}
		return result
	}
	first := prepare("sample-app")
	second := prepare("sample-beta")
	longSlug := "application-with-a-long-identifier-12345"
	if first.ID == second.ID || first.DatabaseName != "app_sample_app" || second.DatabaseName != "app_sample_beta" ||
		prepare("sample-app").ID != first.ID ||
		prepare(longSlug).DatabaseName != "app_application_with_a_long_identifier_12345" {
		t.Fatalf("application databases were not allocated independently: %q and %q", first.DatabaseName, second.DatabaseName)
	}
	resource, err := h.storage.GetDeployResourceByID(t.Context(), first.ID)
	if err != nil || !strings.Contains(resource.EnvVars["DATABASE_URL"], "usr:pwd@10.0.0.1:5432/"+first.DatabaseName) {
		t.Fatal("allocated PostgreSQL connection did not retain the shared credentials and the application database")
	}
}

func TestProvisionApplicationPostgresKeepsSameNamedTablesSeparate(t *testing.T) {
	port := os.Getenv("OPC_TEST_APP_POSTGRES_PORT")
	if port == "" {
		t.Skip("requires an isolated PostgreSQL fixture")
	}
	h, router := setupTestAppHandler(t)
	ctx := t.Context()
	source := model.DeployResource{ID: "pg-fixture", Name: "PostgreSQL fixture", Type: "postgres", Enabled: true,
		EnvVars: map[string]string{"DATABASE_URL": "postgresql://platform_fixture@127.0.0.1:" + port + "/postgres?sslmode=disable"}}
	if err := h.storage.UpsertDeployResource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"sample-app", "sample-beta"} {
		resource, err := newApplicationPostgres(slug, "fixture-owner", slug, uuid.New(), source)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.storage.UpsertDeployResource(ctx, &resource); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
				t.Fatal(err)
			}
		}
		replacement, err := newApplicationPostgres(slug, "fixture-owner", slug+"-replacement", uuid.New(), source)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.ensureApplicationPostgres(ctx, replacement); !errors.Is(err, errApplicationPostgresNameTaken) {
			t.Fatalf("replacement could claim a previous application's database: %v", err)
		}
		conn, err := pgx.Connect(ctx, resource.EnvVars["DATABASE_URL"])
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "CREATE TABLE orders (app text)"); err != nil {
			t.Fatalf("could not create an identically named table for %s: %v", slug, err)
		}
		if _, err := conn.Exec(ctx, "INSERT INTO orders VALUES ($1)", slug); err != nil {
			t.Fatal(err)
		}
		var actual string
		if err := conn.QueryRow(ctx, "SELECT app FROM orders").Scan(&actual); err != nil || actual != slug {
			t.Fatalf("application read unexpected data: %q, %v", actual, err)
		}
		appID, err := uuid.Parse(resource.ApplicationID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.storage.CreateOrUpdateApp(ctx, &model.DeployedApp{ID: appID, Slug: slug, Name: slug, Status: model.AppStatusRunning}); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+slug+"/migrate-data", strings.NewReader(
			`{"target_resource_id":"`+resource.ID+`","source_type":"postgres","sql_statements":["CREATE TABLE imported (id int)"]}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("managed migration returned HTTP %d: %s", response.Code, response.Body)
		}
		if _, err := conn.Exec(ctx, "INSERT INTO imported VALUES (1)"); err != nil {
			t.Fatalf("managed migration did not import into %s: %v", resource.DatabaseName, err)
		}
	}
	unmanaged, err := newApplicationPostgres("unmanaged-db", "fixture-owner", "unmanaged-db", uuid.New(), source)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, source.EnvVars["DATABASE_URL"])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{unmanaged.DatabaseName}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	if err := h.ensureApplicationPostgres(ctx, unmanaged); !errors.Is(err, errApplicationPostgresNameTaken) {
		t.Fatalf("pre-existing unmanaged database could be claimed: %v", err)
	}
	t.Run("retry resumes a database prepared before deployment failed", func(t *testing.T) {
		id := uuid.New()
		resource, err := newApplicationPostgres("retry-app", "fixture-owner", "retry-app", id, source)
		if err != nil {
			t.Fatal(err)
		}
		stagingName := "opc_provision_" + strings.ReplaceAll(id.String(), "-", "")
		stagingIdentifier := pgx.Identifier{stagingName}.Sanitize()
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+stagingIdentifier); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, "COMMENT ON DATABASE "+stagingIdentifier+" IS 'opc:application:"+id.String()+"'"); err != nil {
			t.Fatal(err)
		}
		var preparedOID uint32
		if err := conn.QueryRow(ctx, "SELECT oid FROM pg_database WHERE datname = $1", stagingName).Scan(&preparedOID); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
				t.Fatal(err)
			}
		}
		var finalOID uint32
		if err := conn.QueryRow(ctx, "SELECT oid FROM pg_database WHERE datname = $1", resource.DatabaseName).Scan(&finalOID); err != nil {
			t.Fatal(err)
		}
		if preparedOID != finalOID {
			t.Fatalf("retry created a different database: prepared OID %d, final OID %d", preparedOID, finalOID)
		}
	})
}
