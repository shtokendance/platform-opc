package handler

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"weknora-tokendance/pkg/model"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestInitialAppReservationAndVisibility(t *testing.T) {
	h, router := setupTestAppHandler(t)
	asOwner := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Set(appOwnerKey, c.GetHeader("X-Test-Owner"))
			handler(c)
		}
	}
	router.POST("/reserve", asOwner(h.CheckSlug))
	router.GET("/visible", asOwner(h.ListApps))
	router.GET("/visible/:slug", asOwner(h.GetApp))
	router.POST("/submit", asOwner(h.PublishApp))
	router.POST("/archive", asOwner(h.SaveAppDeliveryRevision))
	router.DELETE("/discard/:slug", asOwner(h.AdminDeleteDeployApp))

	request := func(method, path, owner, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Test-Owner", owner)
		req.Header.Set("Content-Type", "application/json")
		if path == "/submit" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}

	owners := []string{"first", "second"}
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	reserve := func(i int) *httptest.ResponseRecorder {
		return request(http.MethodPost, "/reserve", owners[i], fmt.Sprintf(
			`{"slug":"same-app","name":"Draft","reservation_id":%q}`, ids[i].String()))
	}
	available := func(resp *httptest.ResponseRecorder) bool {
		t.Helper()
		var result struct{ Available bool }
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &result) != nil {
			t.Fatalf("reservation returned %d: %s", resp.Code, resp.Body.String())
		}
		return result.Available
	}
	var all sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 2)
	for i := range owners {
		all.Go(func() { results[i] = reserve(i) })
	}
	all.Wait()
	first, second := available(results[0]), available(results[1])
	if first == second {
		t.Fatalf("expected exactly one reservation, responses: %s %s", results[0].Body, results[1].Body)
	}
	winner, loser := 0, 1
	if second {
		winner, loser = 1, 0
	}
	app, err := h.storage.GetAppBySlug(t.Context(), "same-app")
	if err != nil || app.Status != "draft" || app.CreatedBy != owners[winner] || app.ID == ids[winner] || !available(reserve(winner)) {
		t.Fatalf("unexpected draft: %#v, %v", app, err)
	}
	if resp := request(http.MethodGet, "/visible/same-app", owners[loser], ""); resp.Code != http.StatusNotFound {
		t.Fatalf("draft detail visible to another user: %d", resp.Code)
	}
	if resp := request(http.MethodGet, "/visible", owners[loser], ""); strings.Contains(resp.Body.String(), "same-app") {
		t.Fatal("draft listed for another user")
	}
	if resp := request(http.MethodGet, "/visible/same-app", owners[winner], ""); resp.Code != http.StatusOK {
		t.Fatalf("draft hidden from creator: %d", resp.Code)
	}
	if resp := request(http.MethodPost, "/submit", owners[winner], "slug=same-app&name=Draft"); resp.Code != http.StatusConflict {
		t.Fatalf("publish without matching reservation returned %d: %s", resp.Code, resp.Body.String())
	}
	for _, status := range []string{model.AppStatusBuilding, model.AppStatusFailed, model.AppStatusRunning} {
		updates := map[string]any{"status": status}
		if status == model.AppStatusRunning {
			updates["current_version"] = 1
		}
		if err := h.storage.DeployDB().Model(&model.DeployedApp{}).Where("id = ?", app.ID).Updates(updates).Error; err != nil {
			t.Fatal(err)
		}
		resp := request(http.MethodGet, "/visible/same-app", owners[loser], "")
		if status == model.AppStatusRunning && resp.Code != http.StatusOK || status != model.AppStatusRunning && resp.Code != http.StatusNotFound {
			t.Fatalf("status %s yielded visibility response %d", status, resp.Code)
		}
	}
	if resp := request(http.MethodDelete, "/discard/same-app?draft_id="+app.ID.String(), owners[winner], ""); resp.Code != http.StatusConflict {
		t.Fatalf("a stale draft deletion reached the active app: %d", resp.Code)
	}

	const slug = "reserved-release"
	reservation := uuid.NewString()
	resp := request(http.MethodPost, "/reserve", owners[winner],
		fmt.Sprintf(`{"slug":%q,"name":"Ready","reservation_id":%q}`, slug, reservation))
	if !available(resp) {
		t.Fatal("could not reserve the application for publishing")
	}
	draft, err := h.storage.GetAppBySlug(t.Context(), slug)
	if err != nil {
		t.Fatal(err)
	}
	var source bytes.Buffer
	archive := tar.NewWriter(&source)
	dockerfile := []byte("FROM scratch\n")
	if err := archive.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0644, Size: int64(len(dockerfile))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(dockerfile); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	plan := fmt.Sprintf(`{"format":1,"slug":%q,"base_version":0,"summary":"delivery","contract":{"slug":%q,"runtime":{"port":8080},"storage_mounts":[],"data_plan":{"strategy":"initialize","summary":"empty app","recovery":"no initial data"}},"files":[]}`, slug, slug)
	revision := uuid.NewString()
	submit := func(path string, fields map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var payload bytes.Buffer
		writer := multipart.NewWriter(&payload)
		fields["slug"], fields["reservation_id"] = slug, reservation
		artifacts := map[string][]byte{"app_tar": source.Bytes(), "skill_zip": []byte("test skill")}
		if path == "/archive" {
			artifacts["delivery_plan"] = []byte(plan)
		} else {
			fields["delivery_plan"] = plan
		}
		for key, value := range fields {
			if err := writer.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
		for field, data := range artifacts {
			part, err := writer.CreateFormFile(field, field)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, &payload)
		req.Header.Set("X-Test-Owner", owners[winner])
		req.Header.Set("Content-Type", writer.FormDataContentType())
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	if resp := submit("/archive", map[string]string{"revision": revision}); resp.Code != http.StatusCreated {
		t.Fatalf("archive rejected the assigned draft: %d %s", resp.Code, resp.Body)
	}
	resp = submit("/submit", map[string]string{"name": "Ready", "container_port": "8080", "delivery_revision": revision, "storage_mounts": "[]"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("publish rejected the assigned draft: %d %s", resp.Code, resp.Body)
	}
	published, err := h.storage.GetAppBySlug(t.Context(), slug)
	if err != nil || published.ID != draft.ID {
		t.Fatalf("first publish did not retain the reserved app identity: %#v %v", published, err)
	}
}

func TestExpiredAppReservationCanBeReclaimed(t *testing.T) {
	h, _ := setupTestAppHandler(t)
	first := &model.DeployedApp{ID: uuid.New(), Slug: "same-app", Name: "First", CreatedBy: "first", ReservationID: uuid.NewString(), Status: model.AppStatusDraft}
	second := &model.DeployedApp{ID: uuid.New(), Slug: first.Slug, Name: "Second", CreatedBy: "second", ReservationID: uuid.NewString(), Status: model.AppStatusDraft}
	old := time.Now().Add(-8 * 24 * time.Hour)
	now := time.Now()
	if ok, err := h.storage.ReserveAppSlug(t.Context(), first, old); !ok || err != nil {
		t.Fatalf("first reservation failed: %v", err)
	}
	if err := h.storage.DeployDB().AutoMigrate(&model.DeployResource{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.storage.ReserveAppSlug(t.Context(), second, now); !ok || err != nil {
		t.Fatalf("expired reservation was not reclaimed: %v", err)
	}
	app, err := h.storage.GetAppBySlug(t.Context(), first.Slug)
	if err != nil || app.ID != second.ID || app.ID == first.ID {
		t.Fatalf("reclaimed draft has wrong identity: %#v %v", app, err)
	}
}
