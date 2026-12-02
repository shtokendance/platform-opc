package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"weknora-tokendance/pkg/model"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const appOwnerKey = "opc.app.owner"
const managedAppPrefix = "opc:"

func enterpriseAppOwner(organization, subject string) string {
	return fmt.Sprintf("%s%x", managedAppPrefix, sha256.Sum256([]byte(organization+"\n"+subject)))
}

func (h *Handler) EnterpriseAppsAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		session, ok := resolveAccessSession(h.cfg, h.storage, c)
		if !ok {
			c.Abort()
			return
		}
		if (session.claims["aud"] != audienceWork && session.claims["aud"] != audienceCodeBackend) || session.link.Status != "active" {
			writeErrorEnvelope(c, http.StatusForbidden, "APP_CLIENT_FORBIDDEN", "需要有效的企微登录")
			c.Abort()
			return
		}
		c.Set(appOwnerKey, enterpriseAppOwner(session.link.OrganizationID, session.link.ImmutableSubject))
		c.Next()
	}
}

func (h *Handler) isAppCreator(app *model.DeployedApp, owner string) bool {
	if owner == "" || app == nil || app.CreatedBy == "" {
		return true
	}
	return app.CreatedBy == owner
}

func (h *Handler) canManageApp(ctx context.Context, app *model.DeployedApp, owner string) bool {
	if h.isAppCreator(app, owner) {
		return true
	}
	ok, err := h.storage.IsAppAdmin(ctx, app.Slug, owner)
	return err == nil && ok
}

func (h *Handler) canAccessAppSlug(ctx context.Context, slug, owner string) bool {
	if owner == "" {
		return true
	}
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil {
		return false
	}
	return h.canManageApp(ctx, app, owner)
}

func (h *Handler) requireAppOwner(c *gin.Context) {
	slug := strings.ToLower(strings.TrimSpace(c.Param("slug")))
	if !h.checkAppOwner(c, slug, false) {
		c.Abort()
	}
}

func (h *Handler) requireAppCreator(c *gin.Context) {
	slug := strings.ToLower(strings.TrimSpace(c.Param("slug")))
	if !h.checkAppCreator(c, slug) {
		c.Abort()
	}
}

func (h *Handler) requireAppVisibility(c *gin.Context) {
	app, err := h.storage.GetAppBySlug(c.Request.Context(), c.Param("slug"))
	if err != nil || !h.appVisibleTo(c.Request.Context(), *app, c.GetString(appOwnerKey)) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "app not found"})
	}
}

func (h *Handler) checkAppCreator(c *gin.Context, slug string) bool {
	app, err := h.storage.GetAppBySlug(c.Request.Context(), slug)
	if err != nil {
		writeErrorEnvelope(c, 404, "APP_NOT_FOUND", "应用不存在")
		return false
	}
	owner := c.GetString(appOwnerKey)
	if app.CreatedBy == "" && owner != "" {
		app.CreatedBy = owner
		_ = h.storage.UpdateAppMetadata(c.Request.Context(), slug, map[string]interface{}{
			"created_by": owner,
		})
	}
	if !h.isAppCreator(app, owner) {
		writeErrorEnvelope(c, 403, "APP_FORBIDDEN", "只有应用创建者可以删除该应用")
		return false
	}
	return true
}

func (h *Handler) checkAppOwner(c *gin.Context, slug string, creating bool) bool {
	app, err := h.storage.GetAppBySlug(c.Request.Context(), slug)
	if errors.Is(err, gorm.ErrRecordNotFound) && creating {
		return true
	}
	if err != nil {
		writeErrorEnvelope(c, 404, "APP_NOT_FOUND", "应用不存在")
		return false
	}
	owner := c.GetString(appOwnerKey)
	if app.CreatedBy == "" && owner != "" {
		app.CreatedBy = owner
		_ = h.storage.UpdateAppMetadata(c.Request.Context(), slug, map[string]interface{}{
			"created_by": owner,
		})
	}
	if !h.canManageApp(c.Request.Context(), app, owner) {
		writeErrorEnvelope(c, 403, "APP_FORBIDDEN", "只有创建人或管理员可以管理此应用")
		return false
	}
	return true
}

// Both desktop route prefixes enforce the same access rules.
func (h *Handler) RegisterEnterpriseAppRoutes(apps *gin.RouterGroup) {
	apps.Use(h.EnterpriseAppsAuth())
	apps.GET("", h.ListApps)
	apps.GET("/backups", h.ListAppVolumeBackups)
	apps.GET("/backups/:id/download", h.DownloadAppVolumeBackupFile)
	apps.DELETE("/backups/:id", h.DeleteAppVolumeBackup)
	apps.POST("/check-slug", h.CheckSlug)
	apps.GET("/resources", h.ListResources)
	apps.POST("/deliveries", h.SaveAppDeliveryRevision)
	apps.POST("/publish", func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256<<20)
		defer func() {
			if c.Request.MultipartForm != nil {
				_ = c.Request.MultipartForm.RemoveAll()
			}
		}()
		h.PublishApp(c)
	})
	apps.GET("/:slug", h.GetApp)
	apps.POST("/:slug/config-values", h.PreviewAppConfigValues)
	apps.POST("/:slug/postgres-resource", h.PrepareApplicationPostgres)
	apps.GET("/:slug/requests/:request_id", h.requireAppOwner, h.GetAppPublishRequest)
	apps.POST("/:slug/requests/:request_id/cancel", h.requireAppOwner, h.CancelAppPublishRequest)
	apps.POST("/:slug/requests/:request_id/assessment", h.requireAppOwner, h.AssessAppDelivery)
	apps.POST("/:slug/requests/:request_id/probe", h.requireAppOwner, h.ProbeAppDelivery)
	apps.GET("/:slug/requests/:request_id/probe", h.requireAppOwner, h.AppDeliveryCandidateLogs)
	apps.POST("/:slug/requests/:request_id/rehearsal", h.requireAppOwner, h.RehearseAppDelivery)
	apps.GET("/:slug/requests/:request_id/rehearsal", h.requireAppOwner, h.RehearseAppDelivery)
	apps.GET("/:slug/logs", h.requireAppVisibility, h.GetAppLogs)
	apps.GET("/:slug/versions", h.requireAppVisibility, h.ListAppVersions)
	apps.GET("/:slug/deliveries", h.ListAppDeliveryRevisions)
	apps.GET("/:slug/deliveries/:revision/artifacts/:filename", h.DownloadAppDeliveryRevision)
	apps.GET("/:slug/versions/:version/artifacts/:filename", h.requireAppOwner, h.DownloadAppVersionArtifact)
	apps.GET("/:slug/database-schema", h.requireAppOwner, h.GetAppDatabaseSchema)
	apps.GET("/:slug/storage", h.requireAppVisibility, h.GetAppStorageDetails)
	apps.GET("/:slug/metrics", h.requireAppVisibility, h.GetAppMetrics)
	apps.GET("/:slug/storage/backup", h.requireAppOwner, h.DownloadAppStorageBackup)
	apps.POST("/:slug/storage/backups", h.requireAppOwner, h.CreateAppVolumeBackup)
	apps.GET("/:slug/runtime-management", h.GetAppRuntimeManagement)
	apps.POST("/:slug/runtime-management", h.StartAppRuntimeManagement)
	apps.POST("/:slug/recheck", h.requireAppOwner, h.RecheckAppHealth)
	apps.POST("/:slug/verify", h.requireAppOwner, h.RecheckAppHealth)
	apps.POST("/:slug/sync-skill", h.requireAppOwner, h.SyncAppSkill)
	apps.POST("/:slug/rollback", h.requireAppOwner, h.RollbackAppVersion)
	apps.PUT("/:slug/config", h.requireAppOwner, h.UpdateAppConfig)
	apps.DELETE("/:slug", h.requireAppCreator, h.AdminDeleteDeployApp)
}

func (h *Handler) RegisterEnterpriseApps(v1 *gin.RouterGroup) {
	apps := v1.Group("/apps")
	apps.GET("/dockerfile-templates", h.EnterpriseAppsAuth(), h.GetDockerfileTemplates)
	h.RegisterEnterpriseAppRoutes(apps)
}
