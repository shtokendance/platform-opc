package handler

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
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
		fields["slug"] = slug
		actor := owners[winner]
		if fields["retry_app_id"] == "" {
			fields["reservation_id"] = reservation
		} else {
			actor = owners[loser]
		}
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
		req.Header.Set("X-Test-Owner", actor)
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
	admin := owners[loser]
	if err := h.storage.AddAppAdmin(t.Context(), &model.AppAdmin{AppSlug: slug, OwnerID: admin, UserID: admin}); err != nil {
		t.Fatal(err)
	}
	db := h.storage.DeployDB().WithContext(t.Context())
	if err := db.Model(&model.DeployedApp{}).Where("id = ?", draft.ID).Update("status", model.AppStatusFailed).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AppDeploymentVersion{}).Where("app_slug = ?", slug).
		Updates(map[string]any{"status": model.AppStatusFailed, "delivery_step": deliveryCleanup, "delivery_failure_kind": "build"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/visible", "/visible/" + slug} {
		v := request(http.MethodGet, route, admin, "")
		if v.Code != http.StatusOK || !strings.Contains(v.Body.String(), slug) || !strings.Contains(v.Body.String(), `"can_manage":true`) || !strings.Contains(v.Body.String(), `"can_delete":false`) ||
			strings.Contains(v.Body.String(), reservation) {
			t.Errorf("admin cannot find failed application or can see the creator's token: %d %s", v.Code, v.Body)
		}
	}
	if v := request(http.MethodGet, "/visible/"+slug, "ordinary-member", ""); v.Code != http.StatusNotFound {
		t.Fatalf("failed application visible to a member: %d %s", v.Code, v.Body)
	}
	if v := request(http.MethodPost, "/submit", "ordinary-member", "slug="+slug+"&name=Retry&retry_app_id="+draft.ID.String()); v.Code != http.StatusForbidden {
		t.Fatalf("ordinary member could submit retry: %d %s", v.Code, v.Body)
	}
	if v := request(http.MethodDelete, "/discard/"+slug, admin, ""); v.Code != http.StatusForbidden {
		t.Fatalf("administrator can delete the application: %d %s", v.Code, v.Body)
	}
	retryRevision := uuid.NewString()
	if v := submit("/archive", map[string]string{"revision": retryRevision, "retry_app_id": draft.ID.String()}); v.Code != http.StatusConflict ||
		!strings.Contains(v.Body.String(), "APP_DELIVERY_PENDING") {
		t.Errorf("retry archive must wait for cleanup: %d %s", v.Code, v.Body)
	}
	if err := db.Model(&model.AppDeploymentVersion{}).Where("app_slug = ?", slug).Update("delivery_step", "").Error; err != nil {
		t.Fatal(err)
	}
	if v := submit("/archive", map[string]string{"revision": retryRevision, "retry_app_id": uuid.NewString()}); v.Code != http.StatusConflict {
		t.Fatalf("stale application identity was not rejected: %d %s", v.Code, v.Body)
	}
	if v := submit("/archive", map[string]string{"revision": retryRevision, "retry_app_id": draft.ID.String()}); v.Code != http.StatusCreated {
		t.Fatalf("administrator could not archive a first retry: %d %s", v.Code, v.Body)
	}
	retryFields := map[string]string{"name": "Retry", "request_id": "admin-retry", "container_port": "8080",
		"delivery_revision": retryRevision, "storage_mounts": "[]", "retry_app_id": draft.ID.String()}
	if v := submit("/submit", retryFields); v.Code != http.StatusAccepted {
		t.Fatalf("administrator could not submit a first retry: %d %s", v.Code, v.Body)
	}
	if v := submit("/submit", retryFields); v.Code != http.StatusOK {
		t.Fatalf("retry request was not idempotent: %d %s", v.Code, v.Body)
	}
	published, err = h.storage.GetAppBySlug(t.Context(), slug)
	if err != nil || published.ID != draft.ID || published.CreatedBy != owners[winner] || published.ReservationID != reservation {
		t.Fatalf("admin retry changed original identity: %#v %v", published, err)
	}
	var attempted model.AppDeploymentVersion
	if err := db.Where("app_slug = ? AND request_id = ?", slug, "admin-retry").First(&attempted).Error; err != nil || attempted.CreatedBy != admin {
		t.Fatalf("retry was not attributed to the administrator: %#v %v", attempted, err)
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

func TestSaveAppDeliveryRevisionOptionalSkillZip(t *testing.T) {
	h, router := setupTestAppHandler(t)
	asOwner := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Set(appOwnerKey, "owner-1")
			handler(c)
		}
	}
	router.POST("/reserve", asOwner(h.CheckSlug))
	router.POST("/archive", asOwner(h.SaveAppDeliveryRevision))

	slug := "compat-app"
	reservationID := uuid.NewString()
	reserveReq := httptest.NewRequest(http.MethodPost, "/reserve", strings.NewReader(`{"slug":"`+slug+`","name":"Compat App","reservation_id":"`+reservationID+`"}`))
	reserveReq.Header.Set("Content-Type", "application/json")
	reserveResp := httptest.NewRecorder()
	router.ServeHTTP(reserveResp, reserveReq)
	if reserveResp.Code != http.StatusOK || !strings.Contains(reserveResp.Body.String(), `"available":true`) {
		t.Fatalf("reserve failed: %d %s", reserveResp.Code, reserveResp.Body)
	}

	var source bytes.Buffer
	tw := tar.NewWriter(&source)
	df := []byte("FROM node:20-alpine\nEXPOSE 8080\nCMD [\"node\",\"server.js\"]\n")
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0644, Size: int64(len(df))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(df); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	plan := fmt.Sprintf(`{"format":1,"slug":%q,"base_version":0,"summary":"delivery","contract":{"slug":%q,"runtime":{"port":8080},"storage_mounts":[],"data_plan":{"strategy":"initialize","summary":"empty app","recovery":"no initial data"}},"files":[]}`, slug, slug)

	postArchive := func(rev string, skill []byte) *httptest.ResponseRecorder {
		var payload bytes.Buffer
		writer := multipart.NewWriter(&payload)
		for k, v := range map[string]string{
			"slug":           slug,
			"revision":       rev,
			"reservation_id": reservationID,
		} {
			if err := writer.WriteField(k, v); err != nil {
				t.Fatal(err)
			}
		}
		files := map[string][]byte{
			"delivery_plan": []byte(plan),
			"app_tar":       source.Bytes(),
		}
		if skill != nil {
			files["skill_zip"] = skill
		}
		for field, data := range files {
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
		req := httptest.NewRequest(http.MethodPost, "/archive", &payload)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}

	legacySkill := []byte("legacy skill zip")
	expectedSkillSHA := fmt.Sprintf("%x", sha256.Sum256(legacySkill))
	legacyRev := uuid.NewString()
	resp1 := postArchive(legacyRev, legacySkill)
	if resp1.Code != http.StatusCreated {
		t.Fatalf("legacy archive failed: %d %s", resp1.Code, resp1.Body)
	}
	var receipt1 struct {
		SkillZipSHA256 string `json:"skill_zip_sha256"`
	}
	if err := json.Unmarshal(resp1.Body.Bytes(), &receipt1); err != nil {
		t.Fatal(err)
	}
	if receipt1.SkillZipSHA256 != expectedSkillSHA {
		t.Fatalf("expected skill_zip_sha256 %q, got %q", expectedSkillSHA, receipt1.SkillZipSHA256)
	}
	resp1Retry := postArchive(legacyRev, legacySkill)
	if resp1Retry.Code != http.StatusOK {
		t.Fatalf("legacy idempotent retry failed: %d %s", resp1Retry.Code, resp1Retry.Body)
	}

	modernRev := uuid.NewString()
	resp2 := postArchive(modernRev, nil)
	if resp2.Code != http.StatusCreated {
		t.Fatalf("modern archive failed: %d %s", resp2.Code, resp2.Body)
	}
	var receipt2 struct {
		SkillZipSHA256 string `json:"skill_zip_sha256"`
	}
	if err := json.Unmarshal(resp2.Body.Bytes(), &receipt2); err != nil {
		t.Fatal(err)
	}
	if receipt2.SkillZipSHA256 != "" {
		t.Fatalf("expected empty skill_zip_sha256 when omitted, got %q", receipt2.SkillZipSHA256)
	}
}
