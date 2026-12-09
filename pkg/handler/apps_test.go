package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/deploy"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/storage"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupTestAppHandler(t *testing.T) (*Handler, *gin.Engine) {
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", uuid.New().String())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite in-memory db: %v", err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)

	if err := db.AutoMigrate(&model.AppRuntimeOperation{}, &model.DeployedApp{}, &model.AppDeliveryRevision{}); err != nil {
		t.Fatalf("auto migrate failed: %v", err)
	}

	cfg := &config.Config{
		AppDeploy: config.AppDeployConfig{
			IntranetRootDomain: "apps.opc.intra",
			OnlineResources: []config.OnlineResourceConfig{
				{
					ID:          "pg-test",
					Name:        "Test PostgreSQL",
					Type:        "postgres",
					Description: "Test DB",
					EnvVars: map[string]string{
						"DATABASE_URL": "postgresql://usr:pwd@10.0.0.1:5432/db",
						"PGHOST":       "10.0.0.1",
					},
				},
			},
		},
	}

	storageInstance := storage.NewStorageWithDB(db)
	h := NewHandler(cfg, nil, nil, nil, nil, storageInstance)
	h.SetArtifactStore(deploy.NewArtifactStore(deploy.ArtifactStoreConfig{
		Bucket:   "opc-apps",
		LocalDir: t.TempDir(),
	}))

	r := gin.New()
	apps := r.Group("/api/v1/apps")
	{
		apps.POST("/check-slug", h.CheckSlug)
		apps.GET("/resources", h.ListResources)
		apps.GET("/dockerfile-templates", h.GetDockerfileTemplates)
		apps.POST("/publish", h.PublishApp)
		apps.GET("", h.ListApps)
		apps.GET("/:slug", h.GetApp)
		apps.GET("/:slug/logs", h.GetAppLogs)
		apps.GET("/:slug/requests/:request_id", h.GetAppPublishRequest)
		apps.GET("/:slug/versions", h.ListAppVersions)
		apps.GET("/:slug/versions/:version/artifacts/:filename", h.DownloadAppVersionArtifact)
		apps.POST("/:slug/rollback", h.RollbackAppVersion)
		apps.PUT("/:slug", h.AdminUpdateDeployApp)
		apps.DELETE("/:slug", h.AdminDeleteDeployApp)
		apps.PUT("/:slug/config", h.UpdateAppConfig)
		apps.POST("/:slug/migrate-data", h.MigrateAppData)
		apps.GET("/admin/resources", h.AdminListDeployResources)
		apps.POST("/admin/resources", h.AdminUpsertDeployResource)
		apps.GET("/admin/storage", h.AdminGetGlobalStorage)
		apps.GET("/:slug/storage", h.GetAppStorageDetails)
		apps.GET("/:slug/storage/backup", h.DownloadAppStorageBackup)
		apps.POST("/:slug/recheck", h.RecheckAppHealth)
		apps.POST("/admin/storage/orphan-volumes/purge", h.AdminPurgeOrphanVolumes)
		apps.DELETE("/admin/storage/volumes/:name", h.AdminDeleteVolume)
		apps.DELETE("/admin/resources/:id", h.AdminDeleteDeployResource)
		apps.GET("/admin/dockerfile-templates", h.AdminListDockerfileTemplates)
		apps.POST("/admin/dockerfile-templates", h.AdminUpsertDockerfileTemplate)
		apps.DELETE("/admin/dockerfile-templates/:id", h.AdminDeleteDockerfileTemplate)
	}

	return h, r
}

func TestHandler_CheckSlug(t *testing.T) {
	_, r := setupTestAppHandler(t)

	// 1. Valid and available
	body, _ := json.Marshal(map[string]string{"slug": "test-app"})
	req := httptest.NewRequest("POST", "/api/v1/apps/check-slug", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp CheckSlugResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.Available || resp.AppURL != "http://test-app.apps.opc.intra" {
		t.Errorf("unexpected check-slug resp: %+v", resp)
	}

	// 2. Invalid format
	body, _ = json.Marshal(map[string]string{"slug": "INVALID_SLUG!"})
	req = httptest.NewRequest("POST", "/api/v1/apps/check-slug", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid slug, got %d", w.Code)
	}
}

func TestHandler_ListResources(t *testing.T) {
	_, r := setupTestAppHandler(t)

	req := httptest.NewRequest("GET", "/api/v1/apps/resources", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var result struct {
		Resources []model.ResourceSummary `json:"resources"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if len(result.Resources) != 1 || result.Resources[0].ID != "pg-test" {
		t.Fatalf("unexpected resources: %+v", result)
	}
	if len(result.Resources[0].EnvKeys) != 2 {
		t.Errorf("expected 2 env keys, got %v", result.Resources[0].EnvKeys)
	}
}

func TestHandler_PublishAndList(t *testing.T) {
	_, r := setupTestAppHandler(t)

	// Publish multipart
	buf := &bytes.Buffer{}
	writer := multipart.NewWriter(buf)
	_ = writer.WriteField("name", "报销系统")
	_ = writer.WriteField("slug", "expense-app")
	_ = writer.WriteField("description", "报销管理系统")
	_ = writer.WriteField("container_port", "8080")
	_ = writer.WriteField("app_config", `[{"key":"MAX_SIZE","value":"100"}]`)
	_ = writer.WriteField("resource_ids", `["pg-test"]`)

	part1, _ := writer.CreateFormFile("app_tar", "app.tar")
	part1.Write([]byte("mock-tar"))
	part2, _ := writer.CreateFormFile("skill_zip", "skill.zip")
	part2.Write([]byte("mock-zip"))
	writer.Close()

	req := httptest.NewRequest("POST", "/api/v1/apps/publish", buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", w.Code, w.Body.String())
	}

	// GET /api/v1/apps
	listReq := httptest.NewRequest("GET", "/api/v1/apps", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, listReq)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var listResp struct {
		Apps []AppDetailResponse `json:"apps"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if len(listResp.Apps) != 1 || listResp.Apps[0].Slug != "expense-app" {
		t.Fatalf("expected 1 app, got %+v", listResp.Apps)
	}

	// GET /api/v1/apps/expense-app
	getReq := httptest.NewRequest("GET", "/api/v1/apps/expense-app", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, getReq)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	// PUT /api/v1/apps/expense-app/config
	updatePayload, _ := json.Marshal(UpdateAppConfigRequest{
		ContainerPort: 9000,
		AppConfig: []model.AppConfigItem{
			{Key: "MAX_SIZE", Value: "200"},
		},
		ResourceIDs: []string{"pg-test"},
	})
	putReq := httptest.NewRequest("PUT", "/api/v1/apps/expense-app/config", bytes.NewReader(updatePayload))
	putReq.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, putReq)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected deployment service unavailable without a controller, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandler_DockerfileTemplatesAndAutoLearn(t *testing.T) {
	h, r := setupTestAppHandler(t)

	// 1. Query matched template for python 3.11
	req := httptest.NewRequest("GET", "/api/v1/apps/dockerfile-templates?language=python&version=3.11", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		MatchedTemplate *model.DockerfileTemplate  `json:"matched_template"`
		Templates       []model.DockerfileTemplate `json:"templates"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.MatchedTemplate == nil || resp.MatchedTemplate.BaseImage != "python:3.11-slim" {
		t.Fatalf("expected matched template python:3.11-slim, got %+v", resp.MatchedTemplate)
	}

	// 2. Test AutoSaveDockerfileTemplateFromApp for a new language+version (ruby 3.3)
	app := &model.DeployedApp{
		Name:              "Ruby App",
		Slug:              "ruby-demo",
		Language:          "ruby",
		RuntimeVersion:    "3.3",
		DockerfileContent: "FROM ruby:3.3-slim\nWORKDIR /app\nCOPY . .\nCMD [\"ruby\", \"app.rb\"]",
	}
	if err := h.storage.AutoSaveDockerfileTemplateFromApp(req.Context(), app); err != nil {
		t.Fatalf("AutoSaveDockerfileTemplateFromApp failed: %v", err)
	}

	req2 := httptest.NewRequest("GET", "/api/v1/apps/dockerfile-templates?language=ruby&version=3.3", nil)
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, req2)
	if err := json.Unmarshal(w2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal ruby template: %v", err)
	}
	if resp.MatchedTemplate == nil || resp.MatchedTemplate.BaseImage != "ruby:3.3-slim" || resp.MatchedTemplate.SourceAppSlug != "ruby-demo" {
		t.Fatalf("expected auto-learned ruby 3.3 template, got %+v", resp.MatchedTemplate)
	}
}

func TestHandler_MigrateAppDataAndAdminCRUD(t *testing.T) {
	h, r := setupTestAppHandler(t)

	// 0. SQLite must NOT be migrated/converted to server PostgreSQL (uses persistent volume instead)
	sqliteReq := MigrateAppDataRequest{
		SourceType: "sqlite",
		TargetType: "postgres",
	}
	sqliteBody, _ := json.Marshal(sqliteReq)
	reqSQLite := httptest.NewRequest("POST", "/api/v1/apps/crm-portal/migrate-data", bytes.NewReader(sqliteBody))
	reqSQLite.Header.Set("Content-Type", "application/json")
	wSQLite := httptest.NewRecorder()
	r.ServeHTTP(wSQLite, reqSQLite)
	if wSQLite.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting sqlite->postgres migration, got %d: %s", wSQLite.Code, wSQLite.Body.String())
	}

	// 1. Migrate local Postgres table & rows to server DB
	migReq := MigrateAppDataRequest{
		SourceType: "postgres",
		TargetType: "postgres",
		Tables: []MigratedTableSpec{
			{
				Name: "users",
				Columns: []MigratedColumnSpec{
					{Name: "id", Type: "INTEGER", PrimaryKey: true},
					{Name: "username", Type: "TEXT", NotNull: true},
				},
				Rows: []map[string]interface{}{
					{"id": 1, "username": "admin"},
					{"id": 2, "username": "operator"},
				},
			},
		},
	}
	body, _ := json.Marshal(migReq)
	req := httptest.NewRequest("POST", "/api/v1/apps/crm-portal/migrate-data", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "APP_POSTGRES_REQUIRED") {
		t.Fatalf("expected migration to require a reserved application, got %d: %s", w.Code, w.Body.String())
	}
	existing := model.DeployResource{ID: "db-crm-portal", Name: "Legacy PostgreSQL", Type: "postgres", DatabaseName: "app_crm_portal", Enabled: true}
	if err := h.storage.UpsertDeployResource(t.Context(), &existing); err != nil {
		t.Fatal(err)
	}

	// 2. Admin CRUD for resources
	newRes := model.DeployResource{
		ID:          "redis-local-test",
		Name:        "Test Redis",
		Type:        "redis",
		Host:        "10.0.0.2",
		Port:        6379,
		Description: "Redis cache",
		Enabled:     true,
	}
	resBody, _ := json.Marshal(newRes)
	resReq := httptest.NewRequest("POST", "/api/v1/apps/admin/resources", bytes.NewReader(resBody))
	resReq.Header.Set("Content-Type", "application/json")
	wRes := httptest.NewRecorder()
	r.ServeHTTP(wRes, resReq)
	if wRes.Code != http.StatusOK {
		t.Fatalf("expected 200 creating resource, got %d: %s", wRes.Code, wRes.Body.String())
	}

	// 3. Verify GET /api/v1/apps/resources filters out db-crm-portal by default and sets is_default per type
	wListRes := httptest.NewRecorder()
	r.ServeHTTP(wListRes, httptest.NewRequest("GET", "/api/v1/apps/resources", nil))
	if wListRes.Code != http.StatusOK {
		t.Fatalf("expected 200 listing resources, got %d", wListRes.Code)
	}
	var listResResp struct {
		Resources []model.ResourceSummary `json:"resources"`
	}
	if err := json.Unmarshal(wListRes.Body.Bytes(), &listResResp); err != nil {
		t.Fatalf("unmarshal resources: %v", err)
	}
	for _, item := range listResResp.Resources {
		if item.ID == "db-crm-portal" {
			t.Fatalf("expected app-specific db-crm-portal to be hidden from global /api/v1/apps/resources")
		}
		if (item.ID == "pg-test" || item.ID == "redis-local-test") && !item.IsDefault {
			t.Fatalf("expected %s to be marked is_default=true, got %+v", item.ID, item)
		}
	}

	// 4. Verify adding another redis resource with is_default=true switches the default for redis
	newRes2 := model.DeployResource{
		ID:          "redis-main",
		Name:        "Main Redis",
		Type:        "redis",
		IsDefault:   true,
		Host:        "10.0.0.3",
		Port:        6379,
		Description: "Primary Redis",
		Enabled:     true,
	}
	resBody2, _ := json.Marshal(newRes2)
	resReq2 := httptest.NewRequest("POST", "/api/v1/apps/admin/resources", bytes.NewReader(resBody2))
	resReq2.Header.Set("Content-Type", "application/json")
	wRes2 := httptest.NewRecorder()
	r.ServeHTTP(wRes2, resReq2)
	if wRes2.Code != http.StatusOK {
		t.Fatalf("expected 200 creating second redis resource, got %d", wRes2.Code)
	}

	wListRes2 := httptest.NewRecorder()
	r.ServeHTTP(wListRes2, httptest.NewRequest("GET", "/api/v1/apps/resources?slug=crm-portal", nil))
	if err := json.Unmarshal(wListRes2.Body.Bytes(), &listResResp); err != nil {
		t.Fatalf("unmarshal resources with slug: %v", err)
	}
	foundOwnDB := false
	for _, item := range listResResp.Resources {
		if item.ID == "db-crm-portal" {
			foundOwnDB = true
			if item.IsDefault {
				t.Fatalf("expected db-crm-portal to have is_default=false")
			}
		}
		if item.ID == "redis-main" && !item.IsDefault {
			t.Fatalf("expected redis-main to be default")
		}
		if item.ID == "redis-local-test" && item.IsDefault {
			t.Fatalf("expected redis-local-test to no longer be default")
		}
	}
	if !foundOwnDB {
		t.Fatalf("expected ?slug=crm-portal to include db-crm-portal")
	}
}

func makeTestSkillZip(t *testing.T, slug string, apiPaths []string, pagePaths []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	fSkill, _ := zw.Create("SKILL.md")
	_, _ = fSkill.Write([]byte(fmt.Sprintf("---\nname: app-%s\n---\n# %s\n", slug, slug)))

	apis := make([]map[string]interface{}, 0, len(apiPaths))
	for i, p := range apiPaths {
		apis = append(apis, map[string]interface{}{
			"id":      fmt.Sprintf("op-%d", i+1),
			"method":  "GET",
			"path":    p,
			"purpose": "Query " + p,
			"effect":  "read",
		})
	}
	pages := make([]map[string]interface{}, 0, len(pagePaths))
	for _, p := range pagePaths {
		pages = append(pages, map[string]interface{}{
			"path":    p,
			"purpose": "View " + p,
		})
	}
	opsJSON, _ := json.Marshal(map[string]interface{}{
		"slug":  slug,
		"apis":  apis,
		"pages": pages,
	})
	fOps, _ := zw.Create("references/operations.json")
	_, _ = fOps.Write(opsJSON)
	_ = zw.Close()
	return buf.Bytes()
}

func TestHandler_AppVersionsUpgradeDownloadAndRollback(t *testing.T) {
	h, r := setupTestAppHandler(t)

	publishVersion := func(tarContent string, zipBytes []byte, requestID string) int {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		_ = writer.WriteField("name", "Order Portal")
		_ = writer.WriteField("slug", "order-portal")
		_ = writer.WriteField("description", "Order Management")
		_ = writer.WriteField("container_port", "8080")
		_ = writer.WriteField("language", "python")
		_ = writer.WriteField("runtime_version", "3.11")
		_ = writer.WriteField("dockerfile_content", "FROM python:3.11-slim\nCMD [\"python\", \"app.py\"]")
		_ = writer.WriteField("request_id", requestID)
		_ = writer.WriteField("app_config", `[{"key":"APP_ENV","value":"prod"}]`)
		_ = writer.WriteField("resource_ids", `["pg-test"]`)

		partTar, _ := writer.CreateFormFile("app_tar", "app.tar")
		_, _ = partTar.Write([]byte(tarContent))
		partZip, _ := writer.CreateFormFile("skill_zip", "skill.zip")
		_, _ = partZip.Write(zipBytes)
		_ = writer.Close()

		req := httptest.NewRequest("POST", "/api/v1/apps/publish", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("publish failed (%d): %s", w.Code, w.Body.String())
		}
		var res struct {
			Version int `json:"version"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		return res.Version
	}

	zipV1 := makeTestSkillZip(t, "order-portal", []string{"/api/orders"}, []string{"/orders"})
	for i := 1; i <= 3; i++ {
		requestID := fmt.Sprintf("try-%d", i)
		if got := publishVersion(fmt.Sprintf("tar-attempt-%d", i), zipV1, requestID); got != 1 {
			t.Fatalf("failed attempt %d: candidate v%d, want v1", i, got)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/apps/order-portal/requests/"+requestID, nil))
		var receipt struct {
			AttemptID uuid.UUID `json:"attempt_id"`
			Version   int       `json:"published_version"`
			Status    string    `json:"status"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil || w.Code != 200 || receipt.AttemptID == uuid.Nil || receipt.Version != 0 || receipt.Status != model.AppStatusFailed {
			t.Fatalf("unexpected failed request receipt: %s, %v", w.Body.String(), err)
		}
		got, _, err := h.resolveArtifactStore(t.Context()).GetObject(t.Context(), fmt.Sprintf("apps/order-portal/attempts/%s/app.tar", receipt.AttemptID))
		if err != nil || string(got) != fmt.Sprintf("tar-attempt-%d", i) {
			t.Fatalf("attempt %s lost its own artifact: %q, %v", requestID, got, err)
		}
	}

	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, httptest.NewRequest("GET", "/api/v1/apps/order-portal/versions", nil))
	var history struct {
		CurrentVersion int                        `json:"current_version"`
		Versions       []AppVersionDetailResponse `json:"versions"`
		Attempts       []json.RawMessage          `json:"attempts"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &history); err != nil || wList.Code != 200 || history.CurrentVersion != 0 || len(history.Versions) != 0 || len(history.Attempts) != 3 {
		t.Fatalf("failed attempts should only appear in attempt history: %s, %v", wList.Body.String(), err)
	}

	// Seed successfully deployed releases for the download and rollback checks.
	for number, tar := range []string{"tar-bytes-v1", "tar-bytes-v2"} {
		version := number + 1
		release := &model.AppDeploymentVersion{
			AppSlug: "order-portal", Version: version, Status: model.AppStatusRunning,
			ContainerPort: 8080, CaproverVersion: version, DeployedImageName: fmt.Sprintf("img-captain-order-portal:%d", version),
			APIsSummaryJSON: "[]", PagesSummaryJSON: "[]", DeliveryRevision: uuid.New(),
			AppConfigJSON: fmt.Sprintf(`[{"key":"DB_NAME","value":"orders"},{"key":"APP_MODE","value":"v%d"}]`, version),
		}
		if err := h.archivePublishArtifacts(t.Context(), h.resolveArtifactStore(t.Context()), release, fmt.Sprintf("apps/order-portal/v%d", version), nil, []byte(tar), []byte(`{"format":1,"contract":{}}`)); err != nil {
			t.Fatal(err)
		}
		if version == 1 {
			release.SkillZipObjectKey = "historical/missing-skill.zip"
			release.SkillZipSHA256 = fmt.Sprintf("%x", sha256.Sum256(zipV1))
		}
		if err := h.storage.CreateAppVersion(t.Context(), release); err != nil {
			t.Fatal(err)
		}
		if err := h.storage.ActivateAppVersion(t.Context(), release, "", "", false); err != nil {
			t.Fatal(err)
		}
	}
	wTar := httptest.NewRecorder()
	r.ServeHTTP(wTar, httptest.NewRequest("GET", "/api/v1/apps/order-portal/versions/1/artifacts/app.tar", nil))
	if wTar.Code != http.StatusOK || wTar.Body.String() != "tar-bytes-v1" {
		t.Fatalf("download v1 app.tar mismatch: code=%d body=%q", wTar.Code, wTar.Body.String())
	}
	rbBody, _ := json.Marshal(RollbackAppVersionRequest{TargetVersion: 1, Reason: "rollback test"})
	reqRB := httptest.NewRequest("POST", "/api/v1/apps/order-portal/rollback", bytes.NewReader(rbBody))
	reqRB.Header.Set("Content-Type", "application/json")
	wRB := httptest.NewRecorder()
	r.ServeHTTP(wRB, reqRB)
	if wRB.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured deployment must not fake rollback: %d", wRB.Code)
	}

	h.SetDockerSocketPath(filepath.Join(t.TempDir(), "missing-docker.sock"))
	wMissingStorage := httptest.NewRecorder()
	r.ServeHTTP(wMissingStorage, httptest.NewRequest("GET", "/api/v1/apps/admin/storage", nil))
	if wMissingStorage.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when docker socket is missing, got %d", wMissingStorage.Code)
	}

	appProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"order-portal","ok":true}`))
	}))
	defer appProbeSrv.Close()
	_ = h.storage.UpdateAppMetadata(t.Context(), "order-portal", map[string]interface{}{"app_url": appProbeSrv.URL})

	var imageMissing, rebuilt atomic.Bool
	capSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/api/v2/login":
			_, _ = w.Write([]byte(`{"status":100,"data":{"token":"tok"}}`))
		case strings.HasPrefix(req.URL.Path, "/api/v2/user/apps/appData/"):
			if req.Method == "GET" {
				_, _ = w.Write([]byte(`{"status":100,"data":{"isAppBuilding":false,"isBuildFailed":false,"logs":{"lines":["ready"]}}}`))
			} else if imageMissing.Load() && req.Header.Get("Content-Type") == "application/json" {
				_, _ = w.Write([]byte(`{"status":1100,"description":"fixture historical image is missing"}`))
			} else {
				if imageMissing.Load() && strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/form-data") {
					file, _, err := req.FormFile("sourceFile")
					if err != nil {
						t.Errorf("rollback must upload app.tar: %v", err)
					} else {
						data, err := io.ReadAll(file)
						_ = file.Close()
						if err != nil || string(data) != "tar-bytes-v1" {
							t.Errorf("unexpected historical tar: %q (%v)", data, err)
						} else {
							rebuilt.Store(true)
						}
					}
				}
				_, _ = w.Write([]byte(`{"status":100,"data":{}}`))
			}
		default:
			if writeRunningAppFixture(w, req, "order-portal", 1) {
				return
			}
			_, _ = w.Write([]byte(`{"status":100,"data":{}}`))
		}
	}))
	defer capSrv.Close()
	capClient := deploy.NewCapRoverClient(capSrv.URL, "pass", "apps.opc.intra")
	capClient.PollInterval = 10 * time.Millisecond
	capClient.ProbeInterval = 10 * time.Millisecond
	h.SetCapRoverClient(capClient)

	reqRB2 := httptest.NewRequest("POST", "/api/v1/apps/order-portal/rollback", bytes.NewReader(rbBody))
	reqRB2.Header.Set("Content-Type", "application/json")
	wRB2 := httptest.NewRecorder()
	r.ServeHTTP(wRB2, reqRB2)
	if wRB2.Code != http.StatusOK {
		t.Fatalf("expected 200 on rollback with CapRover, got %d: %s", wRB2.Code, wRB2.Body.String())
	}
	var rbResp struct {
		OK             bool   `json:"ok"`
		CurrentVersion int    `json:"current_version"`
		RollbackMode   string `json:"rollback_mode"`
	}
	_ = json.Unmarshal(wRB2.Body.Bytes(), &rbResp)
	if !rbResp.OK || rbResp.CurrentVersion != 1 || rbResp.RollbackMode != "image_switch" {
		t.Fatalf("unexpected rollback response: %+v", rbResp)
	}

	newer, err := h.storage.GetAppVersion(t.Context(), "order-portal", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.storage.ActivateAppVersion(t.Context(), newer, "", "", false); err != nil {
		t.Fatal(err)
	}
	imageMissing.Store(true)
	reqRebuild := httptest.NewRequest(http.MethodPost, "/api/v1/apps/order-portal/rollback", bytes.NewReader(rbBody))
	reqRebuild.Header.Set("Content-Type", "application/json")
	wRebuild := httptest.NewRecorder()
	r.ServeHTTP(wRebuild, reqRebuild)
	if err := json.Unmarshal(wRebuild.Body.Bytes(), &rbResp); err != nil || wRebuild.Code != http.StatusOK ||
		!rebuilt.Load() || rbResp.CurrentVersion != 1 || rbResp.RollbackMode != "minio_tar_rebuild" {
		t.Fatalf("rebuild rollback requires only the historical app archive: %s (%v)", wRebuild.Body, err)
	}
	if err := h.storage.ActivateAppVersion(t.Context(), newer, "", "", false); err != nil {
		t.Fatal(err)
	}
	if err := h.storage.UpdateAppMetadata(t.Context(), "order-portal", map[string]interface{}{
		"app_config_json": `[{"key":"DB_NAME","value":"replacement_orders"}]`,
	}); err != nil {
		t.Fatal(err)
	}
	reqDifferentData := httptest.NewRequest(http.MethodPost, "/api/v1/apps/order-portal/rollback", bytes.NewReader(rbBody))
	reqDifferentData.Header.Set("Content-Type", "application/json")
	wDifferentData := httptest.NewRecorder()
	r.ServeHTTP(wDifferentData, reqDifferentData)
	if wDifferentData.Code != http.StatusConflict || !strings.Contains(wDifferentData.Body.String(), "DB_NAME") {
		t.Fatalf("rollback must preserve the current database binding: %d %s", wDifferentData.Code, wDifferentData.Body)
	}
	imageMissing.Store(false)

	// 6. Test Storage Endpoints with simulated Docker unix socket
	sockDir, err := os.MkdirTemp("/tmp", "opc-sock-")
	if err != nil {
		t.Fatalf("mkdir temp sock dir: %v", err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()
	dockerSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.URL.Path, "/system/df"):
			_, _ = w.Write([]byte(`{"Volumes":[{"Name":"opc-vol-order-portal-data","Driver":"local","UsageData":{"Size":2048,"RefCount":1}},{"Name":"opc-vol-orphan-old","Driver":"local","UsageData":{"Size":512,"RefCount":0}}]}`))
		case strings.Contains(req.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"cid123","Names":["/srv-captain--order-portal.1"],"State":"running"}]`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})}
	go func() { _ = dockerSrv.Serve(ln) }()
	defer dockerSrv.Close()
	h.SetDockerSocketPath(sockPath)

	wAdminStorage := httptest.NewRecorder()
	r.ServeHTTP(wAdminStorage, httptest.NewRequest("GET", "/api/v1/apps/admin/storage", nil))
	if wAdminStorage.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/apps/admin/storage failed (%d): %s", wAdminStorage.Code, wAdminStorage.Body.String())
	}
	var globalStorage model.GlobalStorageSummary
	if err := json.Unmarshal(wAdminStorage.Body.Bytes(), &globalStorage); err != nil {
		t.Fatalf("unmarshal global storage summary: %v", err)
	}
	if globalStorage.ServerDisk.TotalHuman == "" {
		t.Fatalf("expected non-empty ServerDisk.TotalHuman, got %+v", globalStorage.ServerDisk)
	}

	wAppStorage := httptest.NewRecorder()
	r.ServeHTTP(wAppStorage, httptest.NewRequest("GET", "/api/v1/apps/order-portal/storage", nil))
	if wAppStorage.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/apps/order-portal/storage failed (%d): %s", wAppStorage.Code, wAppStorage.Body.String())
	}
	var appStorage model.AppStorageOverview
	if err := json.Unmarshal(wAppStorage.Body.Bytes(), &appStorage); err != nil {
		t.Fatalf("unmarshal app storage detail: %v", err)
	}
	if appStorage.AppSlug != "order-portal" {
		t.Fatalf("expected app_slug order-portal, got %s", appStorage.AppSlug)
	}

	// 7. Test RecheckAppHealth
	wRecheck := httptest.NewRecorder()
	r.ServeHTTP(wRecheck, httptest.NewRequest("POST", "/api/v1/apps/order-portal/recheck", nil))
	if wRecheck.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/apps/order-portal/recheck failed (%d): %s", wRecheck.Code, wRecheck.Body.String())
	}
	var recheckResp map[string]interface{}
	if err := json.Unmarshal(wRecheck.Body.Bytes(), &recheckResp); err != nil {
		t.Fatalf("unmarshal recheck response: %v", err)
	}
	if recheckResp["status"] == "" {
		t.Fatalf("expected status field in recheck response, got %+v", recheckResp)
	}

	// 8. Test DownloadAppStorageBackup Whitelist Validation
	wBadBackup := httptest.NewRecorder()
	r.ServeHTTP(wBadBackup, httptest.NewRequest("GET", "/api/v1/apps/order-portal/storage/backup?path=/etc/shadow", nil))
	if wBadBackup.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unauthorized backup path /etc/shadow, got %d: %s", wBadBackup.Code, wBadBackup.Body.String())
	}

	// 9. Test Purge Orphan Volumes
	wPurge := httptest.NewRecorder()
	purgeBody, _ := json.Marshal(PurgeOrphanVolumesRequest{VolumeNames: []string{"bad-name"}})
	reqPurge := httptest.NewRequest("POST", "/api/v1/apps/admin/storage/orphan-volumes/purge", bytes.NewReader(purgeBody))
	reqPurge.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wPurge, reqPurge)
	if wPurge.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/apps/admin/storage/orphan-volumes/purge failed (%d): %s", wPurge.Code, wPurge.Body.String())
	}
}

func TestHandler_AdminDeleteDeployApp(t *testing.T) {
	h, r := setupTestAppHandler(t)
	ctx := context.Background()

	// 1. Create a dummy app
	app := &model.DeployedApp{
		Name:            "待删除应用",
		Slug:            "to-delete-app",
		Status:          model.AppStatusRunning,
		AppConfigJSON:   "[]",
		ResourceIDsJSON: "[]",
	}
	if err := h.storage.CreateOrUpdateApp(ctx, app); err != nil {
		t.Fatalf("failed to create app: %v", err)
	}

	// 2. Delete existing app with purge_volumes=true
	wDel := httptest.NewRecorder()
	r.ServeHTTP(wDel, httptest.NewRequest("DELETE", "/api/v1/apps/to-delete-app?purge_volumes=true", nil))
	if wDel.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete app, got %d: %s", wDel.Code, wDel.Body.String())
	}
	var delResp map[string]interface{}
	if err := json.Unmarshal(wDel.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("failed to unmarshal delResp: %v", err)
	}
	if delResp["code"].(float64) != 0 {
		t.Fatalf("expected code 0, got %v", delResp["code"])
	}

	// Verify app is removed from DB
	_, err := h.storage.GetAppBySlug(ctx, "to-delete-app")
	if err == nil {
		t.Fatalf("expected app to be deleted from DB")
	}

	// 3. Test idempotency: deleting the same app again should return 200 with code: 0
	wDelAgain := httptest.NewRecorder()
	r.ServeHTTP(wDelAgain, httptest.NewRequest("DELETE", "/api/v1/apps/to-delete-app?purge_volumes=true", nil))
	if wDelAgain.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent delete, got %d: %s", wDelAgain.Code, wDelAgain.Body.String())
	}
	var delAgainResp map[string]interface{}
	if err := json.Unmarshal(wDelAgain.Body.Bytes(), &delAgainResp); err != nil {
		t.Fatalf("failed to unmarshal delAgainResp: %v", err)
	}
	if delAgainResp["code"].(float64) != 0 {
		t.Fatalf("expected code 0 on idempotent delete, got %v", delAgainResp["code"])
	}
}

func TestDeleteApplicationLocalStorage(t *testing.T) {
	const slug = "local-app"
	const node = "012345678901234567890abcd"
	const root = "/data-vdc"
	for _, tc := range []struct {
		name   string
		query  string
		state  string
		status int
		calls  string
	}{
		{"retain", "", recoveryRetained, http.StatusOK, "service"},
		{"direct delete", "?volume_action=purge", recoveryPurged, http.StatusOK, "service,storage"},
		{"legacy purge flag", "?purge_volumes=true", recoveryPurged, http.StatusOK, "service,storage"},
		{"backup not downloaded", "?purge_volumes=true&export_mode=export_and_delete", "", http.StatusConflict, ""},
		{"backup downloaded", "?purge_volumes=true&export_mode=export_and_delete", recoveryPurged, http.StatusOK, "service,storage"},
		{"cleanup failure", "?purge_volumes=true", recoveryRetained, http.StatusBadGateway, "service,storage"},
		{"old recycle request", "?volume_action=recycle", "", http.StatusConflict, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, r := setupTestAppHandler(t)
			ctx := context.Background()
			id := uuid.New()
			folder := slug + "-" + id.String()
			mount := model.AppStorageMount{Name: "data", ContainerPath: "/app/data", HostPath: root + "/" + folder + "/data", StorageBackend: deploy.LocalDirectoryVolume, StorageNodeID: node, ResourceID: "disk"}
			mountJSON, err := json.Marshal([]model.AppStorageMount{mount})
			if err != nil {
				t.Fatal(err)
			}
			app := &model.DeployedApp{ID: id, Slug: slug, Name: slug, Status: model.AppStatusRunning, StorageMountsJSON: string(mountJSON)}
			if err := h.storage.CreateOrUpdateApp(ctx, app); err != nil {
				t.Fatal(err)
			}
			calls := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/api/v2/login":
					fmt.Fprint(w, `{"status":100,"data":{"token":"fixture"}}`)
				case "/api/v2/user/apps/appDefinitions/delete":
					calls <- "service"
					fmt.Fprint(w, `{"status":100}`)
				case "/api/v2/user/system/application-storage/paths/":
					calls <- "storage"
					if tc.name == "cleanup failure" {
						http.NotFound(w, req)
					} else {
						fmt.Fprint(w, `{"status":100}`)
					}
				default:
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			h.SetCapRoverClient(deploy.NewCapRoverClient(server.URL, "password", "apps.example.test"))
			url := "/api/v1/apps/" + slug + tc.query
			if strings.HasPrefix(tc.name, "backup ") {
				if err := h.storage.DeployDB().AutoMigrate(&model.AppVolumeBackup{}); err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				backup := &model.AppVolumeBackup{ID: uuid.New(), AppSlug: slug, AppName: slug, OwnerID: "fixture",
					ObjectKey: "fixture.tar.gz", Filename: "fixture.tar.gz", Status: "ready", ExpiresAt: now.Add(time.Hour)}
				if tc.name == "backup downloaded" {
					backup.DownloadedAt = &now
					if err := h.resolveArtifactStore(ctx).PutObject(ctx, backup.ObjectKey, []byte("fixture archive"), "application/gzip"); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.storage.CreateAppVolumeBackup(ctx, backup); err != nil {
					t.Fatal(err)
				}
				url += "&backup_id=" + backup.ID.String()
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, url, nil))
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			close(calls)
			var got []string
			for call := range calls {
				got = append(got, call)
			}
			want := tc.calls

			if strings.Join(got, ",") != want {
				t.Fatalf("got calls %v, want %s", got, want)
			}
			_, err = h.storage.GetAppBySlug(ctx, slug)
			if tc.status == http.StatusOK && !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("application still exists: %v", err)
			}
			if tc.status != http.StatusOK && err != nil {
				t.Fatalf("failed delete must leave application available for retry: %v", err)
			}
			if tc.state == "" {
				return
			}
			var record model.AppResourceRecovery
			if err := h.storage.DeployDB().First(&record, "application_id = ?", id).Error; err != nil ||
				record.State != tc.state || record.OriginalName != folder || record.NodeID != node {
				t.Fatalf("unexpected recovery record: %+v: %v", record, err)
			}
		})
	}
}

func TestDeleteRemoteSwarmNamedVolumeReportsUnsupportedBeforeStoppingService(t *testing.T) {
	h, router := setupTestAppHandler(t)
	const slug = "swarm-app"
	id := uuid.New()
	app := &model.DeployedApp{ID: id, Slug: slug, Name: "Fixture", Status: model.AppStatusRunning,
		StorageMountsJSON: `[{"container_path":"/app/data","storage_backend":"docker-volume","volume_name":"opc-vol-swarm-app-data"}]`}
	if err := h.storage.CreateOrUpdateApp(t.Context(), app); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/v2/login":
			fmt.Fprint(w, `{"status":100,"data":{"token":"fixture"}}`)
		case "/api/v2/user/apps/appDefinitions/delete":
			t.Error("must not stop the service if its volume cannot be deleted")
			fmt.Fprint(w, `{"status":100}`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	h.SetCapRoverClient(deploy.NewCapRoverClient(server.URL, "fixture", "apps.example.test"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/v1/apps/"+slug+"?purge_volumes=true", nil))
	if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), "Swarm") {
		t.Fatalf("expected an explicit unsupported-volume error: %d %s", w.Code, w.Body)
	}
	if _, err := h.storage.GetAppBySlug(t.Context(), slug); err != nil {
		t.Fatalf("application must stay available: %v", err)
	}
}
