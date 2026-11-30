package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"weknora-tokendance/pkg/model"
)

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
	if first.ID == second.ID || first.DatabaseName == second.DatabaseName || !strings.HasPrefix(first.DatabaseName, "app_sample_app_") ||
		len(strings.TrimPrefix(first.DatabaseName, "app_sample_app_")) > 22 || prepare("sample-app").ID != first.ID {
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
		request := httptest.NewRequest(http.MethodPost, "/api/v1/apps/"+slug+"/migrate-data", strings.NewReader(
			`{"target_resource_id":"`+resource.ID+`","source_type":"postgres","sql_statements":["CREATE TABLE imported (id int)"]}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("managed migration returned HTTP %d", response.Code)
		}
		if _, err := conn.Exec(ctx, "INSERT INTO imported VALUES (1)"); err != nil {
			t.Fatalf("managed migration did not import into %s: %v", resource.DatabaseName, err)
		}
	}
}
