package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/adminauth"
	"weknora-tokendance/pkg/deploy"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/storage"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var slugRegex = regexp.MustCompile(`^[a-z][a-z0-9-]{2,39}$`)

// CheckSlugRequest 校验标识请求体
type CheckSlugRequest struct {
	Slug          string `json:"slug" binding:"required"`
	Name          string `json:"name"`
	ReservationID string `json:"reservation_id"`
	Release       bool   `json:"release"`
	Renew         bool   `json:"renew"`
}

// CheckSlugResponse 校验标识响应体
type CheckSlugResponse struct {
	Available     bool   `json:"available"`
	Slug          string `json:"slug"`
	AppURL        string `json:"app_url"`
	SkillName     string `json:"skill_name"`
	Message       string `json:"message,omitempty"`
	ReservationID string `json:"reservation_id,omitempty"`
}

// AppDetailResponse 单个应用详情响应
type AppDetailResponse struct {
	ResourceRecovery     bool                    `json:"resource_recovery,omitempty"`
	RecoverableDatabases []string                `json:"recoverable_databases,omitempty"`
	ConfigFingerprint    string                  `json:"config_fingerprint,omitempty"`
	CanManage            bool                    `json:"can_manage"`
	CanDelete            bool                    `json:"can_delete"`
	ID                   uuid.UUID               `json:"id"`
	Name                 string                  `json:"name"`
	Slug                 string                  `json:"slug"`
	Description          string                  `json:"description"`
	AppURL               string                  `json:"app_url"`
	ContainerPort        int                     `json:"container_port"`
	Language             string                  `json:"language"`
	RuntimeVersion       string                  `json:"runtime_version"`
	DockerfileContent    string                  `json:"dockerfile_content"`
	CurrentVersion       int                     `json:"current_version"`
	Status               string                  `json:"status"`
	AppConfig            []model.AppConfigItem   `json:"app_config"`
	ResourceIDs          []string                `json:"resource_ids"`
	StorageMounts        []model.AppStorageMount `json:"storage_mounts"`
	SkillName            string                  `json:"skill_name"`
	SkillZipSHA256       string                  `json:"skill_zip_sha256,omitempty"`
	CatalogSkillID       string                  `json:"catalog_skill_id"`
	SkillSynced          bool                    `json:"skill_synced"`
	BuildLog             string                  `json:"build_log"`
	ErrorMessage         string                  `json:"error_message"`
	CreatedBy            string                  `json:"created_by"`
	Admins               []model.AppAdminSummary `json:"admins,omitempty"`
	CreatedAt            time.Time               `json:"created_at"`
	UpdatedAt            time.Time               `json:"updated_at"`
}

// UpdateAppConfigRequest 修改配置请求体
type UpdateAppConfigRequest struct {
	ContainerPort int                     `json:"container_port"`
	AppConfig     []model.AppConfigItem   `json:"app_config"`
	ResourceIDs   []string                `json:"resource_ids"`
	StorageMounts []model.AppStorageMount `json:"storage_mounts"`
}

// loadEffectiveDeployResources 优先从 deploy-opc 数据库读取启用的基础资源，若为空则回退至配置文件并自动入库
func (h *Handler) loadEffectiveDeployResources(ctx context.Context) []model.DeployResource {
	if h.storage != nil {
		h.ensureLocalDirectoryVolumesFromDeploy(ctx)
		list, err := h.storage.ListDeployResources(ctx, true)
		if err == nil && len(list) > 0 {
			return list
		}
		if h.cfg != nil && len(h.cfg.AppDeploy.OnlineResources) > 0 {
			_ = h.storage.BootstrapDeployDB(ctx, h.cfg.AppDeploy.OnlineResources, h.cfg.DeployDB)
			if seeded, err2 := h.storage.ListDeployResources(ctx, true); err2 == nil && len(seeded) > 0 {
				return seeded
			}
		}
	}
	if h.cfg == nil {
		return nil
	}
	out := make([]model.DeployResource, 0, len(h.cfg.AppDeploy.OnlineResources))
	hasDefaultByType := make(map[string]bool)
	for _, r := range h.cfg.AppDeploy.OnlineResources {
		if r.IsDefault && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.ID)), "db-") {
			hasDefaultByType[strings.ToLower(strings.TrimSpace(r.Type))] = true
		}
	}
	for _, r := range h.cfg.AppDeploy.OnlineResources {
		tKey := strings.ToLower(strings.TrimSpace(r.Type))
		isDef := r.IsDefault
		if !isDef && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.ID)), "db-") && !hasDefaultByType[tKey] {
			isDef = true
			hasDefaultByType[tKey] = true
		}
		out = append(out, model.DeployResource{
			ID:          r.ID,
			Name:        r.Name,
			Type:        r.Type,
			IsDefault:   isDef,
			Description: r.Description,
			EnvVars:     r.EnvVars,
			Enabled:     true,
		})
	}
	return out
}

func (h *Handler) loadEffectiveOnlineResources(ctx context.Context) []config.OnlineResourceConfig {
	dbList := h.loadEffectiveDeployResources(ctx)
	out := make([]config.OnlineResourceConfig, 0, len(dbList))
	for _, r := range dbList {
		out = append(out, config.OnlineResourceConfig{
			ID:          r.ID,
			Name:        r.Name,
			Type:        r.Type,
			IsDefault:   r.IsDefault,
			Description: r.Description,
			EnvVars:     r.EnvVars,
		})
	}
	return out
}

// CheckSlug 校验 slug 唯一性并分配内网访问地址
func (h *Handler) CheckSlug(c *gin.Context) {
	var req CheckSlugRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request parameters"})
		return
	}

	slug := strings.TrimSpace(strings.ToLower(req.Slug))
	if !slugRegex.MatchString(slug) {
		c.JSON(http.StatusBadRequest, CheckSlugResponse{
			Available: false,
			Slug:      slug,
			Message:   "slug 必须以小写字母开头，只包含小写字母、数字和连字符，长度在 3 到 40 个字符之间",
		})
		return
	}

	ctx := c.Request.Context()
	response := CheckSlugResponse{Slug: slug, AppURL: h.assignedAppURL(slug), SkillName: "app-" + slug}
	if req.ReservationID != "" {
		owner := c.GetString(appOwnerKey)
		id, err := uuid.Parse(req.ReservationID)
		name := strings.TrimSpace(req.Name)
		if owner == "" || err != nil || id == uuid.Nil || req.Release && req.Renew ||
			(!req.Release && !req.Renew && (name == "" || len([]rune(name)) > 128)) {
			writeErrorEnvelope(c, http.StatusBadRequest, "APP_RESERVATION_INVALID", "应用草稿信息无效")
			return
		}
		if req.Release {
			if !h.tryLockDeploySlug(slug) {
				writeErrorEnvelope(c, http.StatusConflict, "APP_BUSY", "应用正在执行部署或管理操作")
				return
			}
			defer h.unlockDeploySlug(slug)
			existing, err := h.storage.GetAppBySlug(ctx, slug)
			if errors.Is(err, gorm.ErrRecordNotFound) || (existing != nil &&
				(existing.CreatedBy != owner || existing.ReservationID != id.String() || existing.Status != model.AppStatusDraft)) {
				c.JSON(http.StatusOK, gin.H{})
				return
			}
			if err == nil {
				err = h.storage.DeleteAppDraft(ctx, existing)
			}
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法释放应用标识")
				return
			}
			c.JSON(http.StatusOK, gin.H{})
			return
		}
		if req.Renew {
			if h.checkInitialAppReservation(c, slug, id.String()) {
				response.Available = true
				response.ReservationID = id.String()
				c.JSON(http.StatusOK, response)
			}
			return
		}
		response.Available, err = h.storage.ReserveAppSlug(ctx, &model.DeployedApp{
			ID: uuid.New(), Slug: slug, Name: name, CreatedBy: owner, Status: model.AppStatusDraft,
			AppURL: response.AppURL, SkillName: response.SkillName, ReservationID: id.String(),
		}, time.Now())
		if err != nil {
			writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法占用应用标识")
			return
		}
		if response.Available {
			response.ReservationID = id.String()
		}
		c.JSON(http.StatusOK, response)
		return
	}
	available, err := h.storage.CheckSlugAvailable(ctx, slug)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("check slug: %v", err)})
		return
	}

	response.Available = available
	c.JSON(http.StatusOK, response)
}

func (h *Handler) checkInitialAppReservation(c *gin.Context, slug, reservationID string) bool {
	ctx := c.Request.Context()
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if errors.Is(err, gorm.ErrRecordNotFound) && reservationID == "" {
		return true
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法核对应用草稿")
		return false
	}
	if app != nil && reservationID == "" && (app.CurrentVersion > 0 || app.ReservationID == "") {
		return true
	}
	if app != nil && reservationID != "" && app.ReservationID == reservationID && app.CreatedBy == c.GetString(appOwnerKey) {
		if app.Status != model.AppStatusDraft {
			return true
		}
		if err := h.storage.RenewAppDraft(ctx, app); err == nil {
			return true
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法续期应用草稿")
			return false
		}
	}
	writeErrorEnvelope(c, http.StatusConflict, "APP_RESERVATION_CHANGED", "应用标识占用已失效或属于其他交付任务，请回到第一步重新占用")
	return false
}

func (h *Handler) firstDeploymentRetryApp(c *gin.Context, slug, id string) *model.DeployedApp {
	ctx := c.Request.Context()
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && app.ID.String() != id) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_CHANGED", "应用已变化，请刷新后重新部署")
		return nil
	}
	if err != nil {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法核对应用")
		return nil
	}
	if !h.appVisibleTo(ctx, *app, c.GetString(appOwnerKey)) || !h.canManageApp(ctx, app, c.GetString(appOwnerKey)) {
		writeErrorEnvelope(c, http.StatusForbidden, "APP_FORBIDDEN", "只有创建人或管理员可以重新部署此应用")
		return nil
	}
	return app
}

func (h *Handler) allowFirstDeploymentRetry(c *gin.Context, app *model.DeployedApp) bool {
	if app.CurrentVersion != 0 || (app.Status != model.AppStatusFailed && app.Status != model.AppStatusDraft) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_CHANGED", "应用已变化，请刷新后重新部署")
		return false
	}
	if !h.allowAppChange(c, app.Slug) {
		return false
	}
	var attempt model.AppDeploymentVersion
	err := h.storage.DeployDB().WithContext(c.Request.Context()).Where("app_slug = ?", app.Slug).
		Order("created_at DESC, id DESC").First(&attempt).Error
	if err == nil && attempt.DeliveryRevision != uuid.Nil && !deliveryProgress(attempt, time.Now()).RetrySafe {
		writeErrorEnvelope(c, http.StatusConflict, "APP_RETRY_NOT_READY", "上一轮部署尚未完成清理或需要恢复，请先查看部署日志")
		return false
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RESERVATION_UNAVAILABLE", "暂时无法核对上一次部署")
		return false
	}
	return true
}

func (h *Handler) assignedAppURL(slug string) string {
	domain := h.cfg.AppDeploy.IntranetRootDomain
	if domain == "" {
		domain = "apps.opc.intra"
	}
	return fmt.Sprintf("http://%s.%s", slug, domain)
}

func (h *Handler) isEnterpriseResourceAllowed(slug, resID string) bool {
	idLower := strings.ToLower(strings.TrimSpace(resID))
	if strings.HasPrefix(idLower, "appdb-") {
		return isDedicatedDeliveryResource(slug, idLower)
	}
	if strings.HasPrefix(idLower, "db-") && slug != "" && idLower == "db-"+slug {
		return true
	}
	if h.cfg != nil && len(h.cfg.AppDeploy.EnterpriseDeployResources) > 0 {
		return slices.Contains(h.cfg.AppDeploy.EnterpriseDeployResources, resID)
	}
	return idLower != "minio-knowledge"
}

// ListResources 返回脱敏后的线上现有可用资源列表（从 deploy-opc 数据库动态读取）
func (h *Handler) ListResources(c *gin.Context) {
	slug := strings.TrimSpace(strings.ToLower(c.Query("slug")))
	if slug != "" && c.GetString(appOwnerKey) != "" {
		app, err := h.storage.GetAppBySlug(c.Request.Context(), slug)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "application resource scope could not be read"})
			return
		}
		if app != nil && !h.canManageApp(c.Request.Context(), app, c.GetString(appOwnerKey)) {
			slug = ""
		}
	}
	deployResources := h.loadEffectiveDeployResources(c.Request.Context())
	resources := make([]model.ResourceSummary, 0, len(deployResources))
	for _, res := range deployResources {
		if c.GetString(appOwnerKey) != "" && !h.isEnterpriseResourceAllowed(slug, res.ID) {
			continue
		}
		if res.SourceResourceID != "" && (slug == "" || !h.canUseApplicationPostgres(c.Request.Context(), slug, c.GetString(appOwnerKey), res)) {
			continue
		}
		idLower := strings.ToLower(strings.TrimSpace(res.ID))
		// 过滤其他应用迁移生成的专属数据库记录 (db-<slug>)，防止干扰新应用分析
		if strings.HasPrefix(idLower, "db-") && (slug == "" || idLower != "db-"+slug) {
			continue
		}
		if res.ID == "shared-oss-minio" {
			continue
		}
		if res.Type == objectStorageResourceType {
			resources = append(resources, model.ResourceSummary{ID: res.ID, Name: res.Name, Type: res.Type, IsDefault: res.IsDefault, Description: res.Description, EnvKeys: objectStorageConfigKeys})
			continue
		}
		if isVolumeResource(res.Type) {
			resources = append(resources, model.ResourceSummary{ID: res.ID, Name: res.Name, Type: res.Type, IsDefault: res.IsDefault, Description: res.Description})
			continue
		}
		keys := make([]string, 0, len(res.EnvVars))
		for k := range res.EnvVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		tLower := strings.ToLower(res.Type)
		supportsAutoMigrate := isDedicatedDeliveryResource(slug, res.ID) && (tLower == "postgres" || tLower == "postgresql")

		resources = append(resources, model.ResourceSummary{
			ID:                      res.ID,
			Name:                    res.Name,
			Type:                    res.Type,
			IsDefault:               res.IsDefault,
			Host:                    res.Host,
			Port:                    res.Port,
			DatabaseName:            res.DatabaseName,
			Description:             res.Description,
			EnvKeys:                 keys,
			EnvPreview:              resourcePreview(res.EnvVars),
			SupportsAutoMigration:   supportsAutoMigrate,
			ProvisionPerApplication: applicationPostgresTemplate(res),
		})
	}

	c.JSON(http.StatusOK, gin.H{"resources": resources, "delivery_format": 1, "config_format": 1, "visible_config_values": true, "isolated_candidate": true, "domain_deployment_check": true})
}

// GetDockerfileTemplates GET /api/v1/apps/dockerfile-templates?language=&version=
// 为 AI 改造第二步提供同语言+同版本的 Dockerfile 模板与基础镜像
func (h *Handler) GetDockerfileTemplates(c *gin.Context) {
	ctx := c.Request.Context()
	if h.storage != nil && h.cfg != nil {
		_ = h.storage.BootstrapDeployDB(ctx, h.cfg.AppDeploy.OnlineResources, h.cfg.DeployDB)
	}
	lang := strings.TrimSpace(c.Query("language"))
	ver := strings.TrimSpace(c.Query("version"))

	var matched *model.DockerfileTemplate
	if lang != "" && h.storage != nil {
		if tpl, err := h.storage.MatchDockerfileTemplate(ctx, lang, ver); err == nil {
			matched = tpl
		}
	}

	var list []model.DockerfileTemplate
	if h.storage != nil {
		list, _ = h.storage.ListDockerfileTemplates(ctx, lang, "")
		if len(list) == 0 && lang != "" {
			list, _ = h.storage.ListDockerfileTemplates(ctx, "", "")
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"matched_template": matched,
		"templates":        list,
	})
}

// PublishApp 接收应用包与配置并触发异步部署
func (h *Handler) PublishApp(c *gin.Context) {
	h.storageResourcesMu.RLock()
	defer h.storageResourcesMu.RUnlock()
	ctx := c.Request.Context()
	name := strings.TrimSpace(c.PostForm("name"))
	slug := strings.TrimSpace(strings.ToLower(c.PostForm("slug")))
	description := strings.TrimSpace(c.PostForm("description"))
	portStr := strings.TrimSpace(c.PostForm("container_port"))
	appConfigStr := strings.TrimSpace(c.PostForm("app_config"))
	resourceIDsStr := strings.TrimSpace(c.PostForm("resource_ids"))
	language := strings.TrimSpace(c.PostForm("language"))
	runtimeVersion := strings.TrimSpace(c.PostForm("runtime_version"))
	dockerfileContent := strings.TrimSpace(c.PostForm("dockerfile_content"))
	versionNote := strings.TrimSpace(c.PostForm("version_note"))
	requestID := strings.TrimSpace(c.PostForm("request_id"))
	if len(requestID) > 128 {
		c.JSON(400, gin.H{"error": "invalid request_id"})
		return
	}

	if name == "" || slug == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name and slug are required"})
		return
	}
	if !slugRegex.MatchString(slug) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid slug format"})
		return
	}

	if !h.tryLockDeploySlug(slug) {
		if !h.allowAppChange(c, slug) {
			return
		}
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("应用 '%s' 正在执行部署或回退中，请稍候再试", slug)})
		return
	}
	reservationID := c.PostForm("reservation_id")
	var retryApp *model.DeployedApp
	if retryID := c.PostForm("retry_app_id"); retryID != "" {
		retryApp = h.firstDeploymentRetryApp(c, slug, retryID)
		if retryApp == nil {
			h.unlockDeploySlug(slug)
			return
		}
		reservationID = retryApp.ReservationID
	} else if !h.checkAppOwner(c, slug, true) || !h.checkInitialAppReservation(c, slug, reservationID) {
		h.unlockDeploySlug(slug)
		return
	}

	attemptID := uuid.New()
	if requestID == "" {
		requestID = attemptID.String()
	} else {
		var prior model.AppDeploymentVersion
		if h.storage.DeployDB().WithContext(ctx).Where("app_slug = ? AND request_id = ?", slug, requestID).First(&prior).Error == nil {
			h.unlockDeploySlug(slug)
			domain := h.cfg.AppDeploy.IntranetRootDomain
			if domain == "" {
				domain = "apps.opc.intra"
			}
			receipt := appPublishReceipt(prior)
			receipt["slug"] = slug
			receipt["app_url"] = fmt.Sprintf("http://%s.%s", slug, domain)
			c.JSON(http.StatusOK, receipt)
			return
		}
	}

	if retryApp != nil && !h.allowFirstDeploymentRetry(c, retryApp) {
		h.unlockDeploySlug(slug)
		return
	}

	port := 8080
	if portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 && p <= 65535 {
			port = p
		} else {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid container_port"})
			return
		}
	}

	if appConfigStr == "" {
		appConfigStr = "[]"
	}
	if resourceIDsStr == "" {
		resourceIDsStr = "[]"
	}

	var parsedAppConfig []model.AppConfigItem
	if err := json.Unmarshal([]byte(appConfigStr), &parsedAppConfig); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid app_config json"})
		return
	}

	var parsedResourceIDs []string
	if err := json.Unmarshal([]byte(resourceIDsStr), &parsedResourceIDs); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid resource_ids json"})
		return
	}

	effectiveResources := h.loadEffectiveOnlineResources(ctx)
	var applicationDatabases []model.DeployResource
	if c.GetString(appOwnerKey) != "" {
		for _, id := range parsedResourceIDs {
			if !h.isEnterpriseResourceAllowed(slug, id) || (id == "shared-oss-minio" && !h.appUsesResource(ctx, slug, id)) {
				h.unlockDeploySlug(slug)
				writeErrorEnvelope(c, 403, "DEPLOY_RESOURCE_FORBIDDEN", "所选资源未对企业应用开放")
				return
			}
			resource, err := h.storage.GetDeployResourceByID(ctx, id)
			if err != nil {
				continue
			}
			if resource.SourceResourceID != "" {
				if !h.canUseApplicationPostgres(ctx, slug, c.GetString(appOwnerKey), *resource) {
					h.unlockDeploySlug(slug)
					writeErrorEnvelope(c, http.StatusForbidden, "APP_POSTGRES_FORBIDDEN", "应用专属数据库不属于当前应用")
					return
				}
				applicationDatabases = append(applicationDatabases, *resource)
			} else if applicationPostgresTemplate(*resource) && !h.keepsExistingSharedPostgres(ctx, slug, id) {
				h.unlockDeploySlug(slug)
				writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_REQUIRED", "使用默认 PostgreSQL 前请分配应用专属数据库")
				return
			}
		}
	}
	appURL := h.assignedAppURL(slug)
	if existingApp, appErr := h.storage.GetAppBySlug(ctx, slug); appErr == nil && existingApp != nil {
		parsedAppConfig = preservePreviousSecrets(existingApp.AppConfigJSON, parsedAppConfig)
		if existingApp.AppURL != "" {
			appURL = existingApp.AppURL
		}
	}
	if err := h.checkObjectStorageChange(ctx, slug, parsedResourceIDs); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := validateObjectResourceBinding(effectiveResources, parsedResourceIDs, parsedAppConfig); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if _, err := h.runtimeAppEnvironment(effectiveResources, parsedResourceIDs, parsedAppConfig); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// 读取上传的 app.tar
	appTarFile, err := c.FormFile("app_tar")
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "app_tar file is required"})
		return
	}
	tarReader, err := appTarFile.Open()
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "open app_tar file failed"})
		return
	}
	defer tarReader.Close()
	tarBytes, err := io.ReadAll(tarReader)
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "read app_tar file failed"})
		return
	}

	// 优先从 app.tar 提取真实构建的 Dockerfile，确保种子保护校验与实际构建内容一致
	if tarDf := extractDockerfileFromTar(tarBytes); tarDf != "" {
		dockerfileContent = tarDf
	}
	if dockerfileContent != "" && (language == "" || runtimeVersion == "") {
		infLang, infVer, _ := storage.InferLanguageAndVersionFromDockerfile(dockerfileContent)
		if language == "" {
			language = infLang
		}
		if runtimeVersion == "" {
			runtimeVersion = infVer
		}
	}
	language = storage.NormalizeLanguage(language)

	// 读取上传的 skill.zip
	skillZipFile, err := c.FormFile("skill_zip")
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "skill_zip file is required"})
		return
	}
	zipReader, err := skillZipFile.Open()
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "open skill_zip file failed"})
		return
	}
	defer zipReader.Close()
	zipBytes, err := io.ReadAll(zipReader)
	if err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "read skill_zip file failed"})
		return
	}
	clientSkillSHA := strings.ToLower(strings.TrimSpace(c.PostForm("skill_zip_sha256")))
	actualSkillSHA := fmt.Sprintf("%x", sha256.Sum256(zipBytes))
	if clientSkillSHA != "" && clientSkillSHA != actualSkillSHA {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("skill_zip_sha256 mismatch: expected %s, got %s", clientSkillSHA, actualSkillSHA)})
		return
	}

	deliveryPlan := []byte(c.PostForm("delivery_plan"))
	if c.GetString(appOwnerKey) != "" && len(deliveryPlan) == 0 {
		h.unlockDeploySlug(slug)
		writeErrorEnvelope(c, http.StatusBadRequest, "DELIVERY_PLAN_REQUIRED", "请由所选 AI 生成并归档结构化交付稿后再发布")
		return
	}
	deliveryRevisionID := uuid.Nil
	configRevision, dataBindingDigests := "", ""
	if len(deliveryPlan) > 0 {
		owner := c.GetString(appOwnerKey)
		if owner != "" {
			var err error
			deliveryRevisionID, err = uuid.Parse(c.PostForm("delivery_revision"))
			if err != nil || deliveryRevisionID == uuid.Nil {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusBadRequest, gin.H{"error": "an archived delivery revision is required"})
				return
			}
			db := h.storage.DeployDB().WithContext(ctx)
			var saved appDeliveryRevision
			if err := db.Where("owner = ? AND slug = ? AND id = ?", owner, slug, deliveryRevisionID).First(&saved).Error; err != nil ||
				saved.AppSHA != fmt.Sprintf("%x", sha256.Sum256(tarBytes)) || saved.SkillSHA != actualSkillSHA ||
				saved.PlanSHA != fmt.Sprintf("%x", sha256.Sum256(deliveryPlan)) {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusConflict, gin.H{"error": "deployment artifacts do not match the archived delivery revision"})
				return
			}
			dataPlan, err := readDeliveryDataPlan(deliveryPlan)
			if err == nil && dataPlan.Strategy == "postgres_copy" && c.PostForm("migration_approved") != "true" {
				err = fmt.Errorf("the PostgreSQL migration and write-hold window require explicit approval")
			}
			if err == nil {
				err = h.validateDataTargets(ctx, slug, dataPlan, parsedResourceIDs)
			}
			if err != nil {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
		}
		var currentVersion int
		var previousConfig, currentRevision string
		var activeVersion *model.AppDeploymentVersion
		if app, err := h.storage.GetAppBySlug(ctx, slug); err == nil {
			currentVersion = app.CurrentVersion
			if currentVersion > 0 {
				previousConfig = app.AppConfigJSON
			}
			if active, err := h.storage.GetActiveAppVersion(ctx, slug); err == nil {
				activeVersion = active
				currentVersion = active.Version
				currentRevision = active.ConfigRevision
				previousConfig = active.AppConfigJSON
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "active application version cannot be read"})
				return
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "existing application state cannot be read"})
			return
		}
		if err := validateDeliveryPlan(deliveryPlan, slug, port, currentVersion, tarBytes); err != nil {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		var configPlan confirmedConfigContract
		if err := json.Unmarshal(deliveryPlan, &configPlan); err != nil || configPlan.Format < 0 || configPlan.Format > 1 {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid deployment configuration format"})
			return
		}
		if currentRevision != "" && configPlan.Format != 1 {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusConflict, gin.H{"error": "a confirmed configuration contract is required for this application"})
			return
		}
		if configPlan.Format == 1 {
			if configPlan.BaseRevision != currentRevision {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusConflict, gin.H{"error": "active configuration changed; prepare and confirm against the current revision"})
				return
			}
			dataPlan, configErr := readDeliveryDataPlan(deliveryPlan)
			if configErr == nil && activeVersion != nil {
				var priorItems []model.AppConfigItem
				configErr = json.Unmarshal([]byte(activeVersion.AppConfigJSON), &priorItems)
				if configErr == nil {
					configErr = checkDataResourceDigests(activeVersion, priorItems, effectiveResources)
				}
			}
			if configErr == nil {
				configErr = configPlan.apply(parsedAppConfig)
			}
			if configErr == nil {
				configErr = h.protectDeclaredDataConfig(previousConfig, parsedAppConfig, dataPlan)
			}
			if configErr == nil {
				_, configErr = h.runtimeAppEnvironment(effectiveResources, parsedResourceIDs, parsedAppConfig)
			}
			if configErr == nil {
				configErr = h.verifyConfirmedConfigValues(configPlan, parsedAppConfig, effectiveResources, parsedResourceIDs)
			}
			if configErr == nil {
				_, configErr = resolveDeliveryBuildInputs(deliveryPlan, parsedAppConfig, extractDockerfileFromTar(tarBytes))
			}
			if configErr == nil {
				parsedAppConfig, configErr = h.protectAppConfig(parsedAppConfig, true)
			}
			if configErr != nil {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusBadRequest, gin.H{"error": configErr.Error()})
				return
			}
			configBytes, _ := json.Marshal(parsedAppConfig)
			appConfigStr = string(configBytes)
			configRevision = uuid.NewString()
			dataBindingDigests = declaredDataResourceDigests(parsedAppConfig, effectiveResources)
		}
	}
	if len(deliveryPlan) == 0 {
		if active, err := h.storage.GetActiveAppVersion(ctx, slug); err == nil && active.ConfigRevision != "" {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusConflict, gin.H{"error": "a confirmed configuration contract is required for this application"})
			return
		}
	}
	if retryApp != nil && deliveryRevisionID == uuid.Nil {
		h.unlockDeploySlug(slug)
		writeErrorEnvelope(c, http.StatusConflict, "APP_DELIVERY_REQUIRED", "请在当前应用下重新核对交付内容后发布")
		return
	}
	if deliveryRevisionID == uuid.Nil && !h.allowChangeAfterMigration(c, slug) {
		h.unlockDeploySlug(slug)
		return
	}

	skillName := fmt.Sprintf("app-%s", slug)

	nextVersion, verErr := h.storage.NextAppVersionNumber(ctx, slug)
	if verErr != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "next application version could not be read"})
		return
	}

	if !h.allowAppChange(c, slug) {
		h.unlockDeploySlug(slug)
		return
	}

	// 从 skill.zip 中提取 API 清单、页面清单与持久化存储挂载目录
	apisSummary, pagesSummary := extractSkillContractSummaries(zipBytes)
	apisSummaryJSON, _ := json.Marshal(apisSummary)
	pagesSummaryJSON, _ := json.Marshal(pagesSummary)

	var storageMounts []model.AppStorageMount
	rawMounts := strings.TrimSpace(c.PostForm("storage_mounts"))
	explicitStorageMounts := rawMounts != ""
	if len(deliveryPlan) > 0 && !strings.HasPrefix(rawMounts, "[") {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "delivery_plan requires explicit storage_mounts, use [] for no mounts"})
		return
	}
	if explicitStorageMounts {
		if err := json.Unmarshal([]byte(rawMounts), &storageMounts); err != nil {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid storage_mounts json"})
			return
		}
	}
	if len(deliveryPlan) == 0 && len(storageMounts) == 0 {
		storageMounts = extractSkillStorageMounts(zipBytes)
	}
	if c.GetString(appOwnerKey) != "" {
		for _, mount := range storageMounts {
			if mount.HostPath != "" {
				h.unlockDeploySlug(slug)
				writeErrorEnvelope(c, 400, "HOST_MOUNT_FORBIDDEN", "enterprise applications cannot choose host paths")
				return
			}
		}
	}
	if len(deliveryPlan) == 0 && len(storageMounts) == 0 {
		storageMounts = deploy.InferStorageMountsFromTar(slug, dockerfileContent, tarBytes)
	}
	mountCount := len(storageMounts)
	storageMounts = deploy.NormalizeStorageMounts(slug, storageMounts)
	if len(deliveryPlan) > 0 && len(storageMounts) != mountCount {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": "storage_mounts contains an invalid or duplicate target"})
		return
	}
	if len(deliveryPlan) > 0 {
		if err := validateDeliveryMounts(deliveryPlan, storageMounts); err != nil {
			h.unlockDeploySlug(slug)
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	var previousMounts []model.AppStorageMount
	var prevCatalogSkillID string
	var prevSkillSynced bool
	var prevCreatedBy string
	var previousAppExists bool
	appID := uuid.New()
	if previous, err := h.storage.GetAppBySlug(ctx, slug); err == nil {
		if (retryApp != nil && previous.ID != retryApp.ID) ||
			((reservationID != "" || previous.CurrentVersion == 0) && previous.ReservationID != reservationID) {
			h.unlockDeploySlug(slug)
			writeErrorEnvelope(c, http.StatusConflict, "APP_RESERVATION_CHANGED", "应用草稿已变化，请回到第一步重新占用")
			return
		}
		previousAppExists = true
		appID = previous.ID
		prevCatalogSkillID = previous.CatalogSkillID
		prevSkillSynced = previous.SkillSynced
		prevCreatedBy = previous.CreatedBy
		if previous.StorageMountsJSON != "" {
			if err := json.Unmarshal([]byte(previous.StorageMountsJSON), &previousMounts); err != nil {
				h.unlockDeploySlug(slug)
				c.JSON(http.StatusConflict, gin.H{"error": "existing storage bindings cannot be read"})
				return
			}
		}
		if !explicitStorageMounts && len(previousMounts) > 0 {
			seenPaths := make(map[string]bool, len(storageMounts))
			for _, m := range storageMounts {
				seenPaths[m.ContainerPath] = true
			}
			for _, old := range previousMounts {
				if !seenPaths[old.ContainerPath] {
					storageMounts = append(storageMounts, old)
					seenPaths[old.ContainerPath] = true
				}
			}
			storageMounts = deploy.NormalizeStorageMounts(slug, storageMounts)
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "existing application state cannot be read"})
		return
	}
	if len(applicationDatabases) > 0 && !previousAppExists {
		appID, _ = uuid.Parse(applicationDatabases[0].ApplicationID)
	}
	for _, resource := range applicationDatabases {
		if resource.ApplicationID != appID.String() || appID == uuid.Nil {
			h.unlockDeploySlug(slug)
			writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_CHANGED", "应用专属数据库分配已变化，请重新确认")
			return
		}
		if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
			h.unlockDeploySlug(slug)
			if errors.Is(err, errApplicationPostgresNameTaken) {
				writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_NAME_TAKEN", err.Error())
				return
			}
			writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_POSTGRES_UNAVAILABLE", err.Error())
			return
		}
	}
	if err := h.resolveVolumeResources(ctx, slug, appID, c.GetString(appOwnerKey) != "", storageMounts, previousMounts, effectiveResources); err != nil {
		h.unlockDeploySlug(slug)
		writeErrorEnvelope(c, http.StatusBadRequest, "STORAGE_RESOURCE_UNAVAILABLE", err.Error())
		return
	}
	storageMounts, mountErr := deploy.ReconcileStorageMounts(slug, previousMounts, storageMounts)
	if mountErr != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusBadRequest, gin.H{"error": mountErr.Error()})
		return
	}
	if len(deliveryPlan) == 0 {
		if err := deploy.ValidateSeedProtection(dockerfileContent, storageMounts); err != nil {
			h.unlockDeploySlug(slug)
			c.JSON(400, gin.H{"error": err.Error()})
			return
		}
	}
	if err := h.checkRecoveryVolumeReservations(ctx, appID, storageMounts); err != nil {
		h.unlockDeploySlug(slug)
		writeErrorEnvelope(c, http.StatusConflict, "APP_STORAGE_RESERVED", err.Error())
		return
	}
	if h.caproverClient != nil && deliveryRevisionID == uuid.Nil {
		if err := h.caproverClient.CreateVolumePaths(ctx, storageMounts, previousMounts); err != nil {
			h.unlockDeploySlug(slug)
			writeErrorEnvelope(c, http.StatusBadRequest, "STORAGE_RESOURCE_UNAVAILABLE", err.Error())
			return
		}
	}
	storageMountsJSONBytes, _ := json.Marshal(storageMounts)
	storageMountsJSON := string(storageMountsJSONBytes)

	appCreatedBy := c.GetString(appOwnerKey)
	if prevCreatedBy != "" {
		appCreatedBy = prevCreatedBy
	}

	deployedApp := &model.DeployedApp{
		ID:                appID,
		CreatedBy:         appCreatedBy,
		Name:              name,
		Slug:              slug,
		Description:       description,
		AppURL:            appURL,
		ContainerPort:     port,
		Language:          language,
		RuntimeVersion:    runtimeVersion,
		DockerfileContent: dockerfileContent,
		Status:            model.AppStatusBuilding,
		ReservationID:     reservationID,
		AppConfigJSON:     appConfigStr,
		ResourceIDsJSON:   resourceIDsStr,
		StorageMountsJSON: storageMountsJSON,
		SkillName:         skillName,
		CatalogSkillID:    prevCatalogSkillID,
		SkillSynced:       prevSkillSynced,
		BuildLog:          "Deployment job received. Initializing build...",
	}

	// 记录本次发布的版本快照到 app_deployment_versions 并与主表 deployed_apps 原子落库
	verRecord := &model.AppDeploymentVersion{
		ID:                     attemptID,
		RequestID:              requestID,
		DeliveryRevision:       deliveryRevisionID,
		ConfigRevision:         configRevision,
		DataBindingDigestsJSON: dataBindingDigests,
		PreparedName:           name,
		PreparedDescription:    description,
		CreatedBy:              c.GetString(appOwnerKey),
		AppSlug:                slug,
		ProposedVersion:        nextVersion,
		VersionNote:            versionNote,
		Status:                 model.AppStatusBuilding,
		IsActive:               false,
		ContainerPort:          port,
		Language:               language,
		RuntimeVersion:         runtimeVersion,
		DockerfileContent:      dockerfileContent,
		AppConfigJSON:          appConfigStr,
		ResourceIDsJSON:        resourceIDsStr,
		StorageMountsJSON:      storageMountsJSON,
		AppTarSize:             int64(len(tarBytes)),
		SkillZipSize:           int64(len(zipBytes)),
		APIsSummaryJSON:        string(apisSummaryJSON),
		PagesSummaryJSON:       string(pagesSummaryJSON),
		BuildLog:               "Deployment job received. Initializing build...",
	}
	if deliveryRevisionID != uuid.Nil {
		verRecord.DeliveryStep = deliveryBuildQueued
		if c.PostForm("deployment_check") == "domain" {
			verRecord.DeliveryStep = deliveryDomainBuildQueued
		}
	}
	attemptPrefix := fmt.Sprintf("apps/%s/attempts/%s", slug, attemptID)
	if err := h.archivePublishArtifacts(ctx, h.resolveArtifactStore(ctx), verRecord, attemptPrefix, effectiveResources, tarBytes, zipBytes, deliveryPlan); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment artifacts could not be archived"})
		return
	}
	saveDeployment := h.storage.SavePublishedAppAndVersion
	if retryApp != nil {
		if deployedApp.ID != retryApp.ID {
			h.unlockDeploySlug(slug)
			writeErrorEnvelope(c, http.StatusConflict, "APP_CHANGED", "请在当前应用下重新核对交付内容后发布")
			return
		}
		saveDeployment = h.storage.SaveRetriedFirstAppDeployment
	}
	if err := saveDeployment(ctx, deployedApp, verRecord); err != nil {
		h.unlockDeploySlug(slug)
		c.JSON(503, gin.H{"error": fmt.Sprintf("version record could not be saved: %v", err)})
		return
	}

	// 启动部署流程（当未配置 CapRover 客户端时同步标记状态，避免测试或离线模式下产生异步竞态）
	if h.caproverClient == nil {
		h.runDeploymentAsync(verRecord, port, appURL, parsedAppConfig, parsedResourceIDs, storageMounts, tarBytes, zipBytes, deliveryPlan)
	} else {
		go h.runDeploymentAsync(verRecord, port, appURL, parsedAppConfig, parsedResourceIDs, storageMounts, tarBytes, zipBytes, deliveryPlan)
	}

	receipt := gin.H{
		"slug":                 slug,
		"version":              nextVersion,
		"published_version":    0,
		"attempt_id":           attemptID,
		"request_id":           requestID,
		"status":               model.AppStatusBuilding,
		"app_url":              appURL,
		"skill_name":           skillName,
		"app_tar_sha256":       verRecord.AppTarSHA256,
		"skill_zip_sha256":     verRecord.SkillZipSHA256,
		"delivery_plan_sha256": verRecord.DeliveryPlanSHA256,
		"language":             language,
		"runtime_version":      runtimeVersion,
		"storage_mounts":       storageMounts,
	}
	if verRecord.DeliveryRevision != uuid.Nil {
		receipt["progress"] = deliveryProgress(*verRecord, time.Now().UTC())
	}
	c.JSON(http.StatusAccepted, receipt)
}

// runDeploymentAsync 在后台执行部署至 deploy-opc 并同步技能至 knowledge-opc
func (h *Handler) runDeploymentAsync(attempt *model.AppDeploymentVersion, port int, appURL string, appConfigs []model.AppConfigItem, resourceIDs []string, storageMounts []model.AppStorageMount, tarBytes []byte, zipBytes []byte, deliveryPlan ...[]byte) {
	slug := attempt.AppSlug
	defer h.unlockDeploySlug(slug)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if attempt.DeliveryRevision != uuid.Nil {
		h.buildArchivedDelivery(ctx, attempt, tarBytes)
		return
	}
	buildTarBytes := buildDeploymentArchive(attempt, tarBytes, storageMounts)
	artifactReceipt := fmt.Sprintf("[Artifact] app.tar:%x\n[Artifact] skill.zip:%x\n", sha256.Sum256(tarBytes), sha256.Sum256(zipBytes))
	if attempt.DeliveryPlanSHA256 != "" {
		artifactReceipt += fmt.Sprintf("[Artifact] delivery.json:%s\n", attempt.DeliveryPlanSHA256)
	}
	if !bytes.Equal(buildTarBytes, tarBytes) {
		artifactReceipt += fmt.Sprintf("[Artifact-Build] build_app.tar:%x (server_seed_protection=rewritten)\n", sha256.Sum256(buildTarBytes))
	}

	handleDeployFailure := func(finalLog, errMsg string) {
		recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer recoveryCancel()
		activeVer, _ := h.storage.GetActiveAppVersion(recoveryCtx, slug)
		isUpgrade := activeVer != nil && activeVer.ID != attempt.ID
		if err := h.storage.FailAppDeployment(recoveryCtx, attempt.ID, finalLog, errMsg); err != nil {
			log.Printf("[DeployJob][%s][%s] Failed to record deployment failure: %v", slug, attempt.ID, err)
		}
		if isUpgrade && h.caproverClient != nil {
			var oldConfig []model.AppConfigItem
			var oldResources []string
			var oldMounts []model.AppStorageMount
			_ = json.Unmarshal([]byte(activeVer.AppConfigJSON), &oldConfig)
			_ = json.Unmarshal([]byte(activeVer.ResourceIDsJSON), &oldResources)
			_ = json.Unmarshal([]byte(activeVer.StorageMountsJSON), &oldMounts)
			resources := h.loadEffectiveOnlineResources(recoveryCtx)
			env, restoreErr := h.applicationEnvironment(recoveryCtx, slug, resources, oldResources, oldConfig, activeVer.DeliveryPlanSHA256 != "")
			if activeVer.DeliveryPlanSHA256 == "" {
				env = appendStorageMountEnvVars(slug, env, oldMounts, resources)
			}
			if restoreErr == nil && activeVer.DeployedImageName == "" && activeVer.AppTarObjectKey == "" {
				restoreErr = fmt.Errorf("previous image identity unavailable")
			}
			recovered := false
			if restoreErr == nil && activeVer.DeployedImageName != "" {
				preStaged := false
				if err := h.caproverClient.PrestageAppConfigAndEnv(recoveryCtx, slug, activeVer.ContainerPort, env, oldMounts); err == nil {
					preStaged = true
				} else {
					errLower := strings.ToLower(err.Error())
					if !strings.Contains(errLower, "1110") && !strings.Contains(errLower, "imagename for deployed version is not available") {
						restoreErr = err
					}
				}
				if restoreErr == nil {
					if err := h.caproverClient.DeployExistingImage(recoveryCtx, slug, activeVer.DeployedImageName); err != nil {
						restoreErr = err
					} else {
						var configureFn func() error
						if !preStaged {
							configureFn = func() error {
								return h.caproverClient.UpdateAppConfigAndEnv(recoveryCtx, slug, activeVer.ContainerPort, env, oldMounts)
							}
						}
						if _, err := h.caproverClient.WaitBuildConfigureAndAppReady(recoveryCtx, slug, appURL, configureFn, nil); err != nil {
							restoreErr = err
						} else if err := h.verifyAllocatedVolumes(recoveryCtx, slug, oldMounts); err != nil {
							restoreErr = err
						} else {
							recovered = true
						}
					}
				}
			}
			if !recovered && activeVer.AppTarObjectKey != "" {
				store := h.resolveArtifactStore(recoveryCtx)
				oldTar, _, tarErr := store.GetObject(recoveryCtx, activeVer.AppTarObjectKey)
				if tarErr == nil && len(oldTar) > 0 {
					restoreErr = nil
					protectedTar := buildDeploymentArchive(activeVer, oldTar, oldMounts)
					preStaged := false
					if err := h.caproverClient.PrestageAppConfigAndEnv(recoveryCtx, slug, activeVer.ContainerPort, env, oldMounts); err == nil {
						preStaged = true
					} else {
						errLower := strings.ToLower(err.Error())
						if !strings.Contains(errLower, "1110") && !strings.Contains(errLower, "imagename for deployed version is not available") {
							restoreErr = err
						}
					}
					if restoreErr == nil {
						if err := h.caproverClient.UploadAppTar(recoveryCtx, slug, protectedTar); err != nil {
							restoreErr = err
						} else {
							var configureFn func() error
							if !preStaged {
								configureFn = func() error {
									return h.caproverClient.UpdateAppConfigAndEnv(recoveryCtx, slug, activeVer.ContainerPort, env, oldMounts)
								}
							}
							if _, err := h.caproverClient.WaitBuildConfigureAndAppReady(recoveryCtx, slug, appURL, configureFn, nil); err != nil {
								restoreErr = err
							} else if err := h.verifyAllocatedVolumes(recoveryCtx, slug, oldMounts); err != nil {
								restoreErr = err
							} else {
								recovered = true
							}
						}
					}
				} else if restoreErr == nil && tarErr != nil {
					restoreErr = tarErr
				}
			}
			if recovered && restoreErr == nil {
				receipt := fmt.Sprintf("[Artifact] app.tar:%s\n[Artifact] skill.zip:%s\n", activeVer.AppTarSHA256, activeVer.SkillZipSHA256)
				restoreErr = h.storage.ActivateAppVersion(recoveryCtx, activeVer, receipt+"Previous version restored and health checked", activeVer.CatalogSkillID, false)
				if restoreErr == nil {
					return
				}
			}
			errMsg += "; previous version recovery failed: " + restoreErr.Error()
		}
		_ = h.storage.UpdateAppStatus(recoveryCtx, slug, model.AppStatusFailed, finalLog, errMsg, "", false)
	}

	log.Printf("[DeployJob][%s][%s] Starting background deployment (storage_mounts=%d)...", slug, attempt.ID, len(storageMounts))

	if err := h.ensureManualApplicationPostgres(ctx, slug, appConfigs, resourceIDs); err != nil {
		_ = h.storage.FailAppDeployment(ctx, attempt.ID, artifactReceipt+err.Error(), err.Error())
		if app, lookupErr := h.storage.GetAppBySlug(ctx, slug); lookupErr == nil && app.CurrentVersion == 0 {
			_ = h.storage.UpdateAppStatus(ctx, slug, model.AppStatusFailed, artifactReceipt+err.Error(), err.Error(), "", false)
		}
		return
	}
	effectiveResources := h.loadEffectiveOnlineResources(ctx)
	mergedEnvList, err := h.applicationEnvironment(ctx, slug, effectiveResources, resourceIDs, appConfigs, attempt.DeliveryPlanSHA256 != "")
	if err != nil {
		handleDeployFailure(err.Error(), err.Error())
		return
	}
	if attempt.DeliveryPlanSHA256 == "" {
		mergedEnvList = appendStorageMountEnvVars(slug, mergedEnvList, storageMounts, effectiveResources)
	}

	if h.caproverClient == nil {
		log.Printf("[DeployJob][%s] CapRover client not initialized. Marked as failed.", slug)
		handleDeployFailure("CapRover client not configured", "CapRover client not configured")
		return
	}

	// 2. 注册应用
	if err := h.caproverClient.EnsureAppRegistered(ctx, slug); err != nil {
		errMsg := fmt.Sprintf("EnsureAppRegistered failed: %v", err)
		log.Printf("[DeployJob][%s] %s", slug, errMsg)
		handleDeployFailure(errMsg, errMsg)
		return
	}

	// 3. 首次部署时直接注入配置与挂载点；若已有活跃旧版本运行中，则使用 Prestage 仅落库预置配置与挂载（不提前重启旧容器），构建完成后由 Deploy-OPC 一次原子切换
	activeVerPreBuild, _ := h.storage.GetActiveAppVersion(ctx, slug)
	hasRunningVersion := activeVerPreBuild != nil && activeVerPreBuild.ID != attempt.ID
	preStaged := false
	if hasRunningVersion {
		if err := h.caproverClient.CreateVolumePaths(ctx, storageMounts, nil); err != nil {
			errMsg := fmt.Sprintf("CreateVolumePaths failed: %v", err)
			log.Printf("[DeployJob][%s] %s", slug, errMsg)
			handleDeployFailure(errMsg, errMsg)
			return
		}
		if err := h.caproverClient.PrestageAppConfigAndEnv(ctx, slug, port, mergedEnvList, storageMounts); err != nil {
			errLower := strings.ToLower(err.Error())
			if strings.Contains(errLower, "1110") || strings.Contains(errLower, "imagename for deployed version is not available") {
				log.Printf("[DeployJob][%s] PrestageAppConfigAndEnv returned 1110, will apply after build: %v", slug, err)
			} else {
				errMsg := fmt.Sprintf("PrestageAppConfigAndEnv failed: %v", err)
				log.Printf("[DeployJob][%s] %s", slug, errMsg)
				handleDeployFailure(errMsg, errMsg)
				return
			}
		} else {
			preStaged = true
		}
	} else if err := h.caproverClient.UpdateAppConfigAndEnv(ctx, slug, port, mergedEnvList, storageMounts); err != nil {
		errLower := strings.ToLower(err.Error())
		if strings.Contains(errLower, "1110") || strings.Contains(errLower, "imagename for deployed version is not available") {
			log.Printf("[DeployJob][%s] Pre-build UpdateAppConfigAndEnv returned 1110 (initial image not ready yet), will apply after build: %v", slug, err)
		} else {
			errMsg := fmt.Sprintf("UpdateAppConfigAndEnv failed: %v", err)
			log.Printf("[DeployJob][%s] %s", slug, errMsg)
			handleDeployFailure(errMsg, errMsg)
			return
		}
	} else {
		preStaged = true
	}

	// 4. 上传 app.tar（对包含持久化卷的应用确保具备 .opc-seed 种子无损保护）
	if err := h.caproverClient.UploadAppTar(ctx, slug, buildTarBytes); err != nil {
		errMsg := fmt.Sprintf("UploadAppTar failed: %v", err)
		log.Printf("[DeployJob][%s] %s", slug, errMsg)
		handleDeployFailure(errMsg, errMsg)
		return
	}

	// 5. 等待构建完成、目标容器启动及应用入口就绪 (实时回调更新数据库日志)
	var postBuildConfigure func() error
	if !preStaged {
		postBuildConfigure = func() error {
			return h.caproverClient.UpdateAppConfigAndEnv(ctx, slug, port, mergedEnvList, storageMounts)
		}
	}
	buildLog, err := h.caproverClient.WaitBuildConfigureAndAppReady(ctx, slug, appURL, postBuildConfigure, func(liveLog string) {
		_ = h.storage.UpdateAppLog(ctx, slug, artifactReceipt+redactAppRuntimeLogs(liveLog, mergedEnvList))
		_ = h.storage.UpdateAppVersionLog(ctx, attempt.ID, artifactReceipt+redactAppRuntimeLogs(liveLog, mergedEnvList))
	})
	if err != nil {
		errMsg := fmt.Sprintf("WaitBuildAndAppReady failed: %v", err)
		log.Printf("[DeployJob][%s] %s", slug, errMsg)
		logCtx, logCancel := context.WithTimeout(ctx, 10*time.Second)
		runtimeLog, logErr := h.caproverClient.RuntimeLogs(logCtx, slug)
		logCancel()
		if logErr == nil && strings.TrimSpace(runtimeLog) != "" {
			buildLog += "\n[Runtime logs]\n" + redactAppRuntimeLogs(runtimeLog, mergedEnvList)
		}
		finalLog := artifactReceipt + redactAppRuntimeLogs(buildLog+"\n"+errMsg, mergedEnvList)
		handleDeployFailure(finalLog, errMsg)
		return
	}

	if err := h.verifyAllocatedVolumes(ctx, slug, storageMounts); err != nil {
		handleDeployFailure(artifactReceipt+redactAppRuntimeLogs(buildLog, mergedEnvList), err.Error())
		return
	}

	// 5b. 获取 CapRover 构建产出的镜像名称与内部版本号（供未来秒级回退使用）
	capVer, deployedImageName, _ := h.caproverClient.GetAppImageInfo(ctx, slug)

	// 6. 同步技能至 knowledge-opc 技能池
	catalogSkillID := ""
	skillSynced := false
	saved, ownerErr := h.storage.GetAppBySlug(ctx, slug)
	if ownerErr == nil && saved != nil {
		catalogSkillID = saved.CatalogSkillID
		skillSynced = saved.SkillSynced
	}
	managed := ownerErr != nil || saved == nil || strings.HasPrefix(saved.CreatedBy, managedAppPrefix)
	// Enterprise app skills are enabled locally only after business verification.
	// The legacy synchronizer targets a shared catalog, not the caller's tenant.
	if !managed && h.cfg.AppDeploy.AutoSyncSkill && h.knowledgeSyncer != nil {
		catID, err := h.knowledgeSyncer.PushAndEnableSkill(ctx, zipBytes)
		if err != nil {
			log.Printf("[DeployJob][%s] PushAndEnableSkill warning: %v", slug, err)
			buildLog += fmt.Sprintf("\n[Warning] Push to knowledge-opc failed: %v", err)
		} else {
			catalogSkillID = catID
			skillSynced = true
			buildLog += fmt.Sprintf("\n[Success] Pushed to knowledge-opc Catalog ID: %s", catalogSkillID)
		}
	}

	// 7. 更新状态为 running 并激活当前版本记录
	finalRunningLog := artifactReceipt + redactAppRuntimeLogs(buildLog, mergedEnvList)
	store := h.resolveArtifactStore(ctx)
	version, err := h.storage.PromoteAppDeployment(ctx, attempt.ID, slug, capVer, deployedImageName, catalogSkillID, finalRunningLog, skillSynced, func(release *model.AppDeploymentVersion) error {
		if release.VersionNote == "" {
			release.VersionNote = fmt.Sprintf("发布版本 (v%d)", release.Version)
		}
		prefix := fmt.Sprintf("apps/%s/v%d", slug, release.Version)
		return h.archivePublishArtifacts(ctx, store, release, prefix, nil, tarBytes, zipBytes, deliveryPlan...)
	})
	if err != nil {
		message := fmt.Sprintf("deployment release could not be recorded: %v", err)
		handleDeployFailure(finalRunningLog+"\n"+message, message)
		return
	}

	// 8. 若该应用的语言+版本尚未沉淀 Dockerfile 模板，自动提取并存入 deploy-opc 数据库
	if savedApp, err := h.storage.GetAppBySlug(ctx, slug); !managed && err == nil && savedApp != nil {
		if tplErr := h.storage.AutoSaveDockerfileTemplateFromApp(ctx, savedApp); tplErr != nil {
			log.Printf("[DeployJob][%s] AutoSaveDockerfileTemplateFromApp warning: %v", slug, tplErr)
		}
	}

	log.Printf("[DeployJob][%s][v%d] App deployed successfully! Running at %s (image=%s)", slug, version, appURL, deployedImageName)
}

func (h *Handler) toAppDetailResponse(ctx context.Context, app model.DeployedApp, onlineResources []config.OnlineResourceConfig) AppDetailResponse {
	var configs []model.AppConfigItem
	_ = json.Unmarshal([]byte(app.AppConfigJSON), &configs)

	var resIDs []string
	_ = json.Unmarshal([]byte(app.ResourceIDsJSON), &resIDs)

	var storageMounts []model.AppStorageMount
	_ = json.Unmarshal([]byte(app.StorageMountsJSON), &storageMounts)
	if storageMounts == nil {
		storageMounts = []model.AppStorageMount{}
	}

	currentVer := app.CurrentVersion
	var skillZipSHA string
	// 若当前标记的 current_version 是失败版本且已有成功运行的活跃版本，在详情中展示实际运行的当前版本
	if app.Status == model.AppStatusRunning && currentVer > 1 {
		if activeVer, err := h.storage.GetActiveAppVersion(ctx, app.Slug); err == nil && activeVer != nil && activeVer.Version > 0 {
			currentVer = activeVer.Version
			skillZipSHA = activeVer.SkillZipSHA256
		}
	}
	if currentVer > 0 && skillZipSHA == "" && h.storage != nil {
		if verRec, err := h.storage.GetAppVersion(ctx, app.Slug, currentVer); err == nil && verRec != nil {
			skillZipSHA = verRec.SkillZipSHA256
		}
	}

	return AppDetailResponse{
		ID:                app.ID,
		Name:              app.Name,
		Slug:              app.Slug,
		Description:       app.Description,
		AppURL:            app.AppURL,
		ContainerPort:     app.ContainerPort,
		Language:          app.Language,
		RuntimeVersion:    app.RuntimeVersion,
		DockerfileContent: app.DockerfileContent,
		CurrentVersion:    currentVer,
		Status:            app.Status,
		AppConfig:         appConfigViews(describeAppConfig(onlineResources, resIDs, configs)),
		ResourceIDs:       resIDs,
		StorageMounts:     storageMounts,
		SkillName:         app.SkillName,
		SkillZipSHA256:    skillZipSHA,
		CatalogSkillID:    app.CatalogSkillID,
		SkillSynced:       app.SkillSynced,
		BuildLog:          app.BuildLog,
		ErrorMessage:      app.ErrorMessage,
		CreatedBy:         app.CreatedBy,
		CreatedAt:         app.CreatedAt,
		UpdatedAt:         app.UpdatedAt,
	}
}

func (h *Handler) appView(c *gin.Context, app model.DeployedApp, resources []config.OnlineResourceConfig) AppDetailResponse {
	view := h.toAppDetailResponse(c.Request.Context(), app, resources)
	var configs []model.AppConfigItem
	var resourceIDs []string
	_ = json.Unmarshal([]byte(app.AppConfigJSON), &configs)
	_ = json.Unmarshal([]byte(app.ResourceIDsJSON), &resourceIDs)
	effective, _ := h.runtimeAppEnvironment(resources, resourceIDs, configs)
	view.ConfigFingerprint = configFingerprint(app, effective)
	owner := c.GetString(appOwnerKey)
	isHistorical := app.CreatedBy == ""
	view.CanManage = h.canManageApp(c.Request.Context(), &app, owner)
	view.CanDelete = h.isAppCreator(&app, owner)
	if isHistorical && owner != "" {
		view.CreatedBy = owner
	}
	if !view.CanManage {
		view.CreatedBy = ""
	}
	return view
}

// ListApps 查询所有部署应用列表
func (h *Handler) ListApps(c *gin.Context) {
	ctx := c.Request.Context()
	apps, err := h.storage.ListApps(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("list apps: %v", err)})
		return
	}

	onlineResources := h.loadEffectiveOnlineResources(ctx)
	result := make([]AppDetailResponse, 0, len(apps))
	for _, app := range apps {
		if !h.appVisibleTo(ctx, app, c.GetString(appOwnerKey)) {
			continue
		}
		result = append(result, h.appView(c, app, onlineResources))
	}
	if c.GetString(appOwnerKey) == "" {
		h.populateAppsAdmins(ctx, apps, result)
	}

	c.JSON(http.StatusOK, gin.H{"apps": result})
}

// GetApp 查询单个应用详情及部署状态
func (h *Handler) GetApp(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil || !h.appVisibleTo(ctx, *app, c.GetString(appOwnerKey)) {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}

	onlineResources := h.loadEffectiveOnlineResources(ctx)
	view := h.appView(c, *app, onlineResources)
	if h.canManageApp(ctx, app, c.GetString(appOwnerKey)) {
		view.ResourceRecovery = true
		deployResources, _ := h.storage.ListDeployResources(ctx, true)
		for _, resource := range deployResources {
			if resource.ApplicationID == app.ID.String() && resource.SourceResourceID != "" && resource.DatabaseName != "" {
				view.RecoverableDatabases = append(view.RecoverableDatabases, resource.DatabaseName)
			}
		}
		if len(view.RecoverableDatabases) == 0 {
			if source, err := h.previousManualPostgres(ctx, *app); err == nil && source != nil {
				view.RecoverableDatabases = []string{applicationPostgresName(slug)}
			}
		}
		var configs []model.AppConfigItem
		var ids []string
		_ = json.Unmarshal([]byte(app.AppConfigJSON), &configs)
		_ = json.Unmarshal([]byte(app.ResourceIDsJSON), &ids)
		var err error
		view.AppConfig, err = h.appConfigValues(onlineResources, ids, configs)
		if err == nil {
			var runtimeResources []config.OnlineResourceConfig
			runtimeResources, err = h.applicationRuntimeResources(ctx, app, onlineResources, ids)
			for i := range view.AppConfig {
				item := &view.AppConfig[i]
				if item.ValueSource != "resource" || item.EffectiveValue != "" {
					continue
				}
				for _, resource := range runtimeResources {
					if resource.ID == item.ResourceID && resource.Type == objectStorageResourceType ||
						item.ResourceID == "" && slices.Contains(ids, resource.ID) && resource.ID != "shared-oss-minio" && resource.ID != "minio-knowledge" {
						item.EffectiveValue = resource.EnvVars[resourceEnvKey(*item)]
						if item.EffectiveValue != "" {
							break
						}
					}
				}
			}
		}
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		c.Header("Cache-Control", "no-store")
	}
	c.JSON(http.StatusOK, view)
}

func (h *Handler) appVisibleTo(ctx context.Context, app model.DeployedApp, owner string) bool {
	if owner == "" || app.CurrentVersion > 0 || app.CreatedBy == owner {
		return true
	}
	admin, err := h.storage.IsAppAdmin(ctx, app.Slug, owner)
	if err == nil && admin {
		return true
	}
	return false
}

// GetAppLogs GET /api/v1/apps/:slug/logs 获取应用在服务端的容器实时运行日志与构建日志
func (h *Handler) GetAppLogs(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}

	view := gin.H{
		"slug": app.Slug, "name": app.Name, "status": app.Status, "app_url": app.AppURL,
		"updated_at": app.UpdatedAt, "runtime_logs": "", "runtime_error": "",
	}
	c.Header("Cache-Control", "no-store")
	var attempt model.AppDeploymentVersion
	err = h.storage.DeployDB().WithContext(ctx).Where("app_slug = ?", slug).
		Order("created_at DESC, id DESC").First(&attempt).Error
	owner := c.GetString(appOwnerKey)
	useAttempt := err == nil && attempt.Version == 0 && attempt.DeliveryRevision != uuid.Nil && (owner == "" || owner == attempt.CreatedBy || h.canManageApp(ctx, app, owner))
	if useAttempt {
		h.addDeliveryLogs(ctx, attempt, view)
		view["delivery_status"] = attempt.Status
		view["request_id"] = attempt.RequestID
		view["updated_at"] = attempt.UpdatedAt
		if attempt.Status == model.AppStatusRuntimeReady && attempt.DeliveryStep == deliveryPreviewRunning {
			view["runtime_source"] = "candidate"
			c.JSON(http.StatusOK, view)
			return
		}
		if app.CurrentVersion == 0 {
			view["runtime_source"] = "pending"
			if attempt.Status == model.AppStatusFailed {
				view["runtime_source"] = "failed_attempt"
			}
			c.JSON(http.StatusOK, view)
			return
		}
	}

	var configs []model.AppConfigItem
	_ = json.Unmarshal([]byte(app.AppConfigJSON), &configs)
	var resIDs []string
	_ = json.Unmarshal([]byte(app.ResourceIDsJSON), &resIDs)
	onlineResources := h.loadEffectiveOnlineResources(ctx)
	mergedEnv, _ := h.runtimeAppEnvironment(onlineResources, resIDs, configs)
	if useAttempt {
		var candidateConfig []model.AppConfigItem
		var candidateIDs []string
		if json.Unmarshal([]byte(attempt.AppConfigJSON), &candidateConfig) == nil && json.Unmarshal([]byte(attempt.ResourceIDsJSON), &candidateIDs) == nil {
			candidateEnv, _ := h.runtimeAppEnvironment(onlineResources, candidateIDs, candidateConfig)
			mergedEnv = append(mergedEnv, candidateEnv...)
		}
	} else {
		view["build_log"] = redactAppRuntimeLogs(app.BuildLog, mergedEnv)
	}

	if h.caproverClient != nil {
		logCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		rawLogs, rErr := h.caproverClient.RuntimeLogs(logCtx, slug)
		cancel()
		if rErr != nil {
			view["runtime_error"] = rErr.Error()
		} else {
			view["runtime_logs"] = redactAppRuntimeLogs(rawLogs, mergedEnv)
		}
	}
	c.JSON(http.StatusOK, view)
}

// UpdateAppConfig 修改应用配置与绑定的线上资源，并触发容器秒级重启
func (h *Handler) UpdateAppConfig(c *gin.Context) {
	h.storageResourcesMu.RLock()
	defer h.storageResourcesMu.RUnlock()
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	if !h.tryLockDeploySlug(slug) {
		writeErrorEnvelope(c, 409, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(slug)
	if c.GetString(appOwnerKey) != "" && !h.checkAppOwner(c, slug, false) {
		return
	}
	if !h.allowAppChange(c, slug) || !h.allowChangeAfterMigration(c, slug) {
		return
	}
	var req UpdateAppConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}

	port := req.ContainerPort
	if port <= 0 {
		port = app.ContainerPort
	}
	if port <= 0 {
		port = 8080
	}

	if c.GetString(appOwnerKey) != "" {
		for _, id := range req.ResourceIDs {
			if !h.isEnterpriseResourceAllowed(slug, id) || (id == "shared-oss-minio" && !h.appUsesResource(ctx, slug, id)) {
				writeErrorEnvelope(c, 403, "DEPLOY_RESOURCE_FORBIDDEN", "所选资源未对企业应用开放")
				return
			}
			if resource, err := h.storage.GetDeployResourceByID(ctx, id); err == nil &&
				(!h.canUseApplicationPostgres(ctx, slug, c.GetString(appOwnerKey), *resource) ||
					(applicationPostgresTemplate(*resource) && !h.keepsExistingSharedPostgres(ctx, slug, id))) {
				writeErrorEnvelope(c, 400, "APP_POSTGRES_REQUIRED", "请通过应用发布流程分配专属 PostgreSQL 数据库")
				return
			}
		}
		for _, mount := range req.StorageMounts {
			if mount.HostPath != "" {
				writeErrorEnvelope(c, 400, "HOST_MOUNT_FORBIDDEN", "enterprise applications cannot choose host paths")
				return
			}
		}
	}
	req.AppConfig = preservePreviousSecrets(app.AppConfigJSON, req.AppConfig)
	resourceBytes, _ := json.Marshal(req.ResourceIDs)

	var existingMounts []model.AppStorageMount
	if len(req.StorageMounts) > 0 {
		existingMounts = deploy.NormalizeStorageMounts(slug, req.StorageMounts)
	} else {
		_ = json.Unmarshal([]byte(app.StorageMountsJSON), &existingMounts)
		existingMounts = deploy.NormalizeStorageMounts(slug, existingMounts)
	}

	var previousMounts []model.AppStorageMount
	if app.StorageMountsJSON != "" {
		if err := json.Unmarshal([]byte(app.StorageMountsJSON), &previousMounts); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "existing storage bindings cannot be read"})
			return
		}
	}
	effectiveResources := h.loadEffectiveOnlineResources(ctx)
	if err := h.resolveVolumeResources(ctx, slug, app.ID, c.GetString(appOwnerKey) != "", existingMounts, previousMounts, effectiveResources); err != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, "STORAGE_RESOURCE_UNAVAILABLE", err.Error())
		return
	}
	var mountErr error
	existingMounts, mountErr = deploy.ReconcileStorageMounts(slug, previousMounts, existingMounts)
	if mountErr != nil {
		c.JSON(400, gin.H{"error": mountErr.Error()})
		return
	}
	if err := h.checkRecoveryVolumeReservations(ctx, app.ID, existingMounts); err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_STORAGE_RESERVED", err.Error())
		return
	}
	if err := h.checkObjectStorageChange(ctx, slug, req.ResourceIDs); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	active, activeErr := h.storage.GetActiveAppVersion(ctx, slug)
	if activeErr != nil && !errors.Is(activeErr, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "active application version cannot be read"})
		return
	}
	onlyDeclared := active != nil && active.DeliveryPlanSHA256 != ""
	if active != nil && active.DeliveryRevision != uuid.Nil {
		writeErrorEnvelope(c, http.StatusConflict, "DELIVERY_REVIEW_REQUIRED", "运行配置变更需要通过应用更新，由所选 AI 重新验收")
		return
	}
	var nextSnapshot *model.AppDeploymentVersion
	mountsBytes, _ := json.Marshal(existingMounts)
	storedConfig := req.AppConfig
	if active != nil && active.ConfigRevision != "" {
		var oldItems []model.AppConfigItem
		if err := json.Unmarshal([]byte(active.AppConfigJSON), &oldItems); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "current configuration cannot be read"})
			return
		}
		if err := checkDataResourceDigests(active, oldItems, effectiveResources); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		for i := range req.AppConfig {
			oldIndex := slices.IndexFunc(oldItems, func(item model.AppConfigItem) bool { return item.Key == req.AppConfig[i].Key })
			if oldIndex < 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "new configuration keys require a new delivery"})
				return
			}
			old := oldItems[oldIndex]
			req.AppConfig[i].Required = old.Required
			req.AppConfig[i].Secret = req.AppConfig[i].Secret || old.Secret
			req.AppConfig[i].PreserveOnUpgrade = old.PreserveOnUpgrade
		}
		for _, old := range oldItems {
			if old.Required && !slices.ContainsFunc(req.AppConfig, func(item model.AppConfigItem) bool { return item.Key == old.Key }) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "required configuration cannot be removed: " + old.Key})
				return
			}
		}
		if err := h.protectExistingDataConfig(active.AppConfigJSON, req.AppConfig, effectiveResources, false); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		var err error
		storedConfig, err = h.protectAppConfig(req.AppConfig, true)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		snapshot := *active
		snapshot.ConfigRevision = uuid.NewString()
		snapshot.ContainerPort = port
		snapshot.DataBindingDigestsJSON = dataResourceDigests(storedConfig, effectiveResources)
		configBytes, _ := json.Marshal(storedConfig)
		snapshot.AppConfigJSON, snapshot.ResourceIDsJSON, snapshot.StorageMountsJSON = string(configBytes), string(resourceBytes), string(mountsBytes)
		snapshot.CreatedBy = c.GetString(appOwnerKey)
		nextSnapshot = &snapshot
	}
	configBytes, _ := json.Marshal(storedConfig)
	mergedEnvList, mergeErr := h.applicationEnvironment(ctx, slug, effectiveResources, req.ResourceIDs, req.AppConfig, onlyDeclared)
	if mergeErr != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": mergeErr.Error()})
		return
	}
	if !onlyDeclared {
		mergedEnvList = appendStorageMountEnvVars(slug, mergedEnvList, existingMounts, effectiveResources)
	}
	if h.caproverClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment service unavailable"})
		return
	}
	if nextSnapshot != nil {
		prefix := fmt.Sprintf("apps/%s/v%d", slug, nextSnapshot.Version)
		if err := h.archiveConfirmedConfig(ctx, h.resolveArtifactStore(ctx), nextSnapshot, prefix, effectiveResources); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "confirmed configuration could not be archived"})
			return
		}
	}
	if err := h.caproverClient.CreateVolumePaths(ctx, existingMounts, previousMounts); err != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, "STORAGE_RESOURCE_UNAVAILABLE", err.Error())
		return
	}

	// 先调用 CapRover 更新环境变量与持久化挂载配置触发重启，成功后再落库，避免容器更新失败但数据库出现脏状态 (V09)
	if h.caproverClient != nil {
		if err := h.caproverClient.UpdateAppConfigAndEnv(ctx, slug, port, mergedEnvList, existingMounts); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "update caprover app env: " + redactAppRuntimeLogs(err.Error(), mergedEnvList)})
			return
		}
	}

	if nextSnapshot != nil {
		err := h.storage.DeployDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			updates := map[string]any{"container_port": port, "app_config_json": string(configBytes),
				"resource_ids_json": string(resourceBytes), "storage_mounts_json": string(mountsBytes)}
			if err := tx.Model(&model.DeployedApp{}).Where("slug = ?", slug).Updates(updates).Error; err != nil {
				return err
			}
			updates["config_revision"] = nextSnapshot.ConfigRevision
			updates["data_binding_digests_json"] = nextSnapshot.DataBindingDigestsJSON
			updates["deployment_snapshot_sha"] = nextSnapshot.DeploymentSnapshotSHA
			updated := tx.Model(&model.AppDeploymentVersion{}).Where("id = ? AND is_active = ? AND config_revision = ?", active.ID, true, active.ConfigRevision).Updates(updates)
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return fmt.Errorf("active configuration changed")
			}
			return nil
		})
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "runtime configuration changed but its version receipt could not be saved"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"slug": slug, "config_revision": nextSnapshot.ConfigRevision})
		return
	}
	if err := h.storage.UpdateAppConfig(ctx, slug, port, string(configBytes), string(resourceBytes)); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("update app config in db: %v", err)})
		return
	}
	verUpdates := map[string]interface{}{
		"container_port":    port,
		"app_config_json":   string(configBytes),
		"resource_ids_json": string(resourceBytes),
		"updated_at":        time.Now(),
	}
	if len(req.StorageMounts) > 0 {
		mountsBytes, _ := json.Marshal(existingMounts)
		_ = h.storage.UpdateAppMetadata(ctx, slug, map[string]interface{}{
			"storage_mounts_json": string(mountsBytes),
		})
		verUpdates["storage_mounts_json"] = string(mountsBytes)
	}
	if db := h.storage.DeployDB(); db != nil {
		_ = db.WithContext(ctx).Model(&model.AppDeploymentVersion{}).
			Where("app_slug = ? AND is_active = ?", slug, true).
			Updates(verUpdates).Error
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "App configuration updated and restarted successfully",
		"slug":    slug,
	})
}

// ==================== Deploy-OPC 管理面 CRUD 接口 ====================

// AdminUpdateDeployAppRequest 管理后台修改应用记录请求体
type AdminUpdateDeployAppRequest struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	AppURL            string `json:"app_url"`
	ContainerPort     int    `json:"container_port"`
	Language          string `json:"language"`
	RuntimeVersion    string `json:"runtime_version"`
	DockerfileContent string `json:"dockerfile_content"`
	Status            string `json:"status"`
}

// AdminUpdateDeployApp PUT /api/v1/apps/:slug 或 /admin/api/deploy/apps/:slug
func (h *Handler) AdminUpdateDeployApp(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	var req AdminUpdateDeployAppRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": fmt.Sprintf("invalid body: %v", err)})
		return
	}
	updates := map[string]interface{}{}
	if strings.TrimSpace(req.Name) != "" {
		updates["name"] = strings.TrimSpace(req.Name)
	}
	if req.Description != "" {
		updates["description"] = req.Description
	}
	if strings.TrimSpace(req.AppURL) != "" {
		updates["app_url"] = strings.TrimSpace(req.AppURL)
	}
	if req.ContainerPort > 0 {
		updates["container_port"] = req.ContainerPort
	}
	if req.Language != "" {
		updates["language"] = storage.NormalizeLanguage(req.Language)
	}
	if req.RuntimeVersion != "" {
		updates["runtime_version"] = strings.TrimSpace(req.RuntimeVersion)
	}
	if req.DockerfileContent != "" {
		updates["dockerfile_content"] = req.DockerfileContent
	}
	if req.Status != "" {
		updates["status"] = strings.TrimSpace(req.Status)
	}
	if err := h.storage.UpdateAppMetadata(ctx, slug, updates); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
		return
	}
	app, _ := h.storage.GetAppBySlug(ctx, slug)
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": app, "message": "应用信息已更新"})
}

// AdminDeleteDeployApp DELETE /api/v1/apps/:slug 或 /admin/api/deploy/apps/:slug
// 级联删除：停止并销毁 CapRover 容器服务、清理 MinIO 历史物理制品归档、删除所有版本快照及主表记录
func (h *Handler) AdminDeleteDeployApp(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	if !h.tryLockDeploySlug(slug) {
		writeErrorEnvelope(c, 409, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(slug)
	if c.GetString(appOwnerKey) != "" && !h.checkAppCreator(c, slug) {
		return
	}
	if !h.allowAppChange(c, slug) {
		return
	}
	draftID := c.Query("draft_id")
	appID := c.Query("app_id")
	databaseAction := c.DefaultQuery("database_action", "retain")
	volumeAction := c.DefaultQuery("volume_action", "retain")
	if c.Query("volume_action") == "" && c.Query("purge_volumes") == "true" {
		volumeAction = "purge"
	}
	if volumeAction == "recycle" {
		writeErrorEnvelope(c, http.StatusConflict, "APP_STORAGE_ACTION_CHANGED", "存储删除操作已更新，请使用新版客户端重新选择删除方式")
		return
	}
	if (databaseAction != "retain" && databaseAction != "recycle") || (volumeAction != "retain" && volumeAction != "purge") {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_RECOVERY_INVALID", "无效的资源保留选项")
		return
	}
	app, appErr := h.storage.GetAppBySlug(ctx, slug)
	if appErr != nil && !errors.Is(appErr, gorm.ErrRecordNotFound) {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RECOVERY_UNAVAILABLE", "无法读取应用")
		return
	}
	if appID != "" && (app == nil || app.ID.String() != appID) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_CHANGED", "应用已变化，请刷新后重试")
		return
	}
	isDraft := app != nil && app.Status == model.AppStatusDraft
	if draftID != "" && (!isDraft || draftID != app.ID.String()) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_RESERVATION_CHANGED", "应用草稿已变化，请刷新后重试")
		return
	}

	if app == nil {
		c.JSON(http.StatusOK, gin.H{"code": 0, "slug": slug})
		return
	}

	exportMode := strings.TrimSpace(c.Query("export_mode"))
	backupID := strings.TrimSpace(c.Query("backup_id"))
	if err := h.validateDeleteBackupGate(ctx, slug, strings.TrimSpace(c.GetString(appOwnerKey)), exportMode, backupID); err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "BACKUP_NOT_DOWNLOADED", "请先完成挂载卷导出并将备份下载到本地后再执行删除")
		return
	}

	cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	records, err := h.recordAppResourceRecovery(cleanCtx, *app, c.GetString(appOwnerKey), databaseAction)
	if err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_STORAGE_UNVERIFIED", err.Error())
		return
	}

	if databaseAction == "recycle" && !slices.ContainsFunc(records, func(record model.AppResourceRecovery) bool { return record.Kind == "postgres" }) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_DATABASE_UNVERIFIED", "未找到可核对归属的平台专属 PostgreSQL 数据库")
		return
	}
	if volumeAction == "purge" && h.usesRemoteStorage() &&
		slices.ContainsFunc(records, func(record model.AppResourceRecovery) bool {
			return record.Kind == "volume" && record.State != recoveryPurged
		}) {
		writeErrorEnvelope(c, http.StatusNotImplemented, "APP_STORAGE_DELETE_UNSUPPORTED", "远程 Swarm 命名卷需要在卷所在节点清理，应用尚未下线")
		return
	}
	if isDraft {
		if err := h.storage.DeleteAppDraft(ctx, app); err != nil {
			writeErrorEnvelope(c, http.StatusConflict, "APP_RESERVATION_CHANGED", "应用草稿已变化，请刷新后重试")
			return
		}
		warnings := h.quarantinePendingAppResources(cleanCtx, records, databaseAction)
		c.JSON(http.StatusOK, gin.H{"code": 0, "discarded_reservation_id": app.ReservationID, "recovery_warnings": warnings})
		return
	}

	if h.caproverClient != nil {
		if err := h.caproverClient.DeleteApp(cleanCtx, slug); err != nil {
			writeErrorEnvelope(c, http.StatusBadGateway, "APP_SERVICE_DELETE_FAILED", err.Error())
			return
		}
	} else if appID != "" || ((databaseAction == "recycle" || volumeAction == "purge") && len(records) > 0) {
		writeErrorEnvelope(c, http.StatusBadGateway, "APP_SERVICE_DELETE_FAILED", "未连接 Deploy，无法确认应用已下线")
		return
	}

	if volumeAction == "purge" {
		if err := h.purgeAppStorage(cleanCtx, records); err != nil {
			writeErrorEnvelope(c, http.StatusBadGateway, "APP_STORAGE_DELETE_FAILED", "应用已下线，存储清理未完成，请重试删除。"+err.Error())
			return
		}
	}
	if store := h.resolveArtifactStore(cleanCtx); store != nil {
		if err := store.DeleteAppPrefix(cleanCtx, slug); err != nil {
			log.Printf("[AdminDeleteDeployApp][%s] ArtifactStore DeleteAppPrefix warning: %v", slug, err)
		}
	}
	if err := h.storage.DeleteAppBySlug(cleanCtx, slug, app.ID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			writeErrorEnvelope(c, http.StatusConflict, "APP_CHANGED", "应用已变化，请刷新")
		} else {
			writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_DELETE_UNAVAILABLE", "应用元数据删除未完成，请重试")
		}
		return
	}
	warnings := h.quarantinePendingAppResources(cleanCtx, records, databaseAction)

	c.JSON(http.StatusOK, gin.H{
		"code":              0,
		"message":           fmt.Sprintf("应用 %s 已删除", slug),
		"slug":              slug,
		"recovery_warnings": warnings,
	})
}

// RecheckAppHealth POST /api/v1/apps/:slug/recheck or /:slug/verify
// 服务端执行双重健康检查（Docker 容器运行态 + HTTP 端点就绪态）并同步刷新数据库状态
func (h *Handler) RecheckAppHealth(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	if !h.tryLockDeploySlug(slug) {
		writeErrorEnvelope(c, 409, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(slug)
	if c.GetString(appOwnerKey) != "" && !h.checkAppOwner(c, slug, false) {
		return
	}

	var verifyReq struct {
		Path           string `json:"path"`
		ExpectedStatus int    `json:"expected_status"`
	}
	_ = c.ShouldBindJSON(&verifyReq)
	customPath := strings.TrimSpace(verifyReq.Path)
	expectedStatus := verifyReq.ExpectedStatus
	if expectedStatus <= 0 {
		expectedStatus = http.StatusOK
	}

	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}

	active, activeErr := h.storage.GetActiveAppVersion(ctx, slug)
	if activeErr != nil && !errors.Is(activeErr, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "active application version cannot be read"})
		return
	}

	var containerID, runtimeDetail string
	var containerRunning bool
	if h.usesRemoteStorage() {
		var image string
		if active != nil {
			image = active.DeployedImageName
		}
		running, detail, observed := h.caproverClient.ObserveAppRuntime(ctx, slug, image)
		if !observed {
			writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_RUNTIME_UNAVAILABLE", "暂时无法读取 Swarm 运行状态，请稍后重试")
			return
		}
		containerRunning, runtimeDetail = running, detail
	} else {
		containerID, _ = h.getStorageInspector().FindAppContainerID(ctx, slug)
		containerRunning = containerID != ""
	}

	var latest model.AppDeploymentVersion
	attemptErr := h.storage.DeployDB().WithContext(ctx).Where("app_slug = ?", slug).
		Order("created_at DESC, id DESC").First(&latest).Error
	if attemptErr != nil && !errors.Is(attemptErr, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "latest deployment attempt cannot be read"})
		return
	}
	if (active != nil && active.DeliveryRevision != uuid.Nil) || (active == nil && latest.DeliveryRevision != uuid.Nil) {
		message := "已检查容器运行状态。业务验收以交付会话为准。"
		if !containerRunning {
			message = "应用容器当前未运行"
			if latest.Status == model.AppStatusFailed && latest.ErrorMessage != "" {
				message = deliveryFailureSummary(latest.ErrorMessage, latest.BuildLog)
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"ok": containerRunning, "status": app.Status, "app_url": app.AppURL,
			"container_id": containerID, "container_running": containerRunning,
			"message": message, "runtime_detail": runtimeDetail,
		})
		return
	}

	httpPassed := false
	httpStatus := 0
	checkedURL := strings.TrimRight(app.AppURL, "/") + "/"
	if customPath != "" {
		if !strings.HasPrefix(customPath, "/") {
			customPath = "/" + customPath
		}
		checkedURL = strings.TrimRight(app.AppURL, "/") + customPath
	}
	httpMsg := "CapRover client not configured"
	if app.AppURL != "" {
		if customPath != "" {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			probeClient := &http.Client{Timeout: 5 * time.Second}
			req, reqErr := http.NewRequestWithContext(probeCtx, "GET", checkedURL, nil)
			if reqErr == nil {
				if resp, doErr := probeClient.Do(req); doErr == nil {
					httpStatus = resp.StatusCode
					_, _ = io.ReadAll(io.LimitReader(resp.Body, 8192))
					_ = resp.Body.Close()
					httpPassed = resp.StatusCode == expectedStatus
					httpMsg = fmt.Sprintf("HTTP %d (%s)", resp.StatusCode, checkedURL)
				} else {
					httpMsg = doErr.Error()
				}
			} else {
				httpMsg = reqErr.Error()
			}
		} else if h.caproverClient != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			passed, msg, pErr := h.caproverClient.ProbeAppEndpoint(probeCtx, app.AppURL)
			httpPassed = passed
			if passed {
				httpStatus = http.StatusOK
			}
			if pErr != nil {
				httpMsg = pErr.Error()
			} else {
				httpMsg = msg
			}
		}
	}

	newStatus := model.AppStatusRunning
	if !containerRunning {
		newStatus = model.AppStatusFailed
	} else if !httpPassed {
		newStatus = "unhealthy"
	}

	if !containerRunning && app.ErrorMessage != "" {
		httpMsg = app.ErrorMessage
	} else if !containerRunning && runtimeDetail != "" {
		httpMsg = runtimeDetail
	}
	_ = h.storage.UpdateAppStatus(ctx, slug, newStatus, app.BuildLog, httpMsg, app.CatalogSkillID, app.SkillSynced)

	healthy := newStatus == model.AppStatusRunning
	c.JSON(http.StatusOK, gin.H{
		"ok":                healthy,
		"healthy":           healthy,
		"status":            newStatus,
		"http_status":       httpStatus,
		"checked_url":       checkedURL,
		"container_id":      containerID,
		"container_running": containerRunning,
		"http_passed":       httpPassed,
		"message":           httpMsg,
		"app_url":           app.AppURL,
	})
}

// AdminListDeployResources GET /api/v1/apps/admin/resources
func (h *Handler) AdminListDeployResources(c *gin.Context) {
	ctx := c.Request.Context()
	if h.cfg != nil {
		_ = h.storage.BootstrapDeployDB(ctx, h.cfg.AppDeploy.OnlineResources, h.cfg.DeployDB)
	}
	h.ensureLocalDirectoryVolumesFromDeploy(ctx)
	list, err := h.storage.ListDeployResources(ctx, false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
		return
	}
	for i := range list {
		if list[i].Type == objectStorageResourceType {
			list[i].Password = ""
			list[i].EnvVars = nil
		}
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": list, "resources": list})
}

// AdminUpsertDeployResource POST/PUT /api/v1/apps/admin/resources
func (h *Handler) AdminUpsertDeployResource(c *gin.Context) {
	h.storageResourcesMu.Lock()
	defer h.storageResourcesMu.Unlock()
	ctx := c.Request.Context()
	var req model.DeployResource
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": fmt.Sprintf("参数错误: %v", err)})
		return
	}
	if idParam := strings.TrimSpace(c.Param("id")); idParam != "" {
		req.ID = idParam
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Name = strings.TrimSpace(req.Name)
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	if req.ID == "" || req.Name == "" || req.Type == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "id、name、type 均不能为空"})
		return
	}
	if isManagedStorage(req.Type) {
		if !storageResourceID.MatchString(req.ID) || strings.HasPrefix(strings.ToLower(req.ID), "db-") {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "存储资源 ID 需为 1–64 位字母、数字、点、连字符或下划线，并避开 db- 前缀"})
			return
		}
		if claims, ok := adminauth.GetClaims(c); ok && claims.Role != adminauth.RoleSystemAdmin {
			c.JSON(http.StatusForbidden, gin.H{"code": -1, "message": "只有系统管理员可以配置应用存储"})
			return
		}
	}
	old, _ := h.storage.GetDeployResourceByID(ctx, req.ID)
	if old != nil && (isManagedStorage(old.Type) || isManagedStorage(req.Type)) && req.Type != old.Type {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "存储资源类型固定，请使用新资源 ID"})
		return
	}
	if deploy.IsDirectoryVolume(req.Type) {
		if err := h.configureDirectoryVolume(ctx, &req, old); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": err.Error()})
			return
		}
	}
	if req.Type == objectStorageResourceType {
		if old == nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "MinIO 自动分桶仅保留已有资源，请配置本地磁盘卷或阿里云 OSS 卷"})
			return
		}
		if req.Password == "" {
			req.Password = old.Password
		}
		if old.Host != req.Host || old.Username != req.Username || old.Password != req.Password || old.DatabaseName != req.DatabaseName || (old.Enabled && !req.Enabled) {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "存储连接和分配规则固定。请使用新资源 ID，并为已有应用执行数据迁移"})
			return
		}
		if _, err := managedObjectResourceConfig(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": err.Error()})
			return
		}
		req.EnvVars = objectResourcePlaceholders()
	}
	if req.Type == volumeResourceType {
		node := strings.TrimSpace(req.Host)
		if !swarmStorageNodeID.MatchString(node) {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "请填写 Swarm 存储节点 ID"})
			return
		}
		if req.Enabled {
			if h.caproverClient == nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"code": -1, "message": "Deploy 未配置"})
				return
			}
			snapshot, err := h.caproverClient.ApplicationStorage(ctx)
			if err != nil || snapshot.Disk.Nodes[0].NodeID != node {
				c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "无法确认此 ID 是 Deploy 所在的 Swarm 节点"})
				return
			}
		}
		req.EnvVars = map[string]string{"OPC_STORAGE_NODE_ID": node}
		req.Host, req.Username, req.Password, req.DatabaseName, req.Port = node, "", "", "", 0
	}
	if err := h.storage.UpsertDeployResource(ctx, &req); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
		return
	}
	if req.Type == objectStorageResourceType {
		req.Password = ""
		req.EnvVars = nil
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": req, "message": "基础服务资源已保存"})
}

// AdminDeleteDeployResource DELETE /api/v1/apps/admin/resources/:id
func (h *Handler) AdminDeleteDeployResource(c *gin.Context) {
	h.storageResourcesMu.Lock()
	defer h.storageResourcesMu.Unlock()
	ctx := c.Request.Context()
	id := strings.TrimSpace(c.Param("id"))
	if res, err := h.storage.GetDeployResourceByID(ctx, id); err == nil && isManagedStorage(res.Type) {
		if claims, ok := adminauth.GetClaims(c); ok && claims.Role != adminauth.RoleSystemAdmin {
			c.JSON(http.StatusForbidden, gin.H{"code": -1, "message": "只有系统管理员可以配置应用存储"})
			return
		}
		inUse, err := h.storageResourceInUse(ctx, id, res.Type)
		if err != nil || inUse {
			c.JSON(http.StatusConflict, gin.H{"code": -1, "message": "该存储仍关联应用或历史版本，无法删除"})
			return
		}
	}
	if err := h.storage.DeleteDeployResource(ctx, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"code": -1, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "message": "基础服务资源已删除", "id": id})
}

// AdminListDockerfileTemplates GET /api/v1/apps/admin/dockerfile-templates
func (h *Handler) AdminListDockerfileTemplates(c *gin.Context) {
	ctx := c.Request.Context()
	if h.cfg != nil {
		_ = h.storage.BootstrapDeployDB(ctx, h.cfg.AppDeploy.OnlineResources, h.cfg.DeployDB)
	}
	lang := strings.TrimSpace(c.Query("language"))
	ver := strings.TrimSpace(c.Query("version"))
	list, err := h.storage.ListDockerfileTemplates(ctx, lang, ver)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": list, "templates": list})
}

// AdminUpsertDockerfileTemplate POST/PUT /api/v1/apps/admin/dockerfile-templates
func (h *Handler) AdminUpsertDockerfileTemplate(c *gin.Context) {
	ctx := c.Request.Context()
	var req model.DockerfileTemplate
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": fmt.Sprintf("参数错误: %v", err)})
		return
	}
	if idParam := strings.TrimSpace(c.Param("id")); idParam != "" {
		req.ID = idParam
	}
	req.Language = storage.NormalizeLanguage(req.Language)
	req.RuntimeVersion = strings.TrimSpace(req.RuntimeVersion)
	if req.Language == "" || strings.TrimSpace(req.TemplateContent) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "language 和 template_content 不能为空"})
		return
	}
	if req.RuntimeVersion == "" {
		req.RuntimeVersion = "latest"
	}
	if err := h.storage.UpsertDockerfileTemplate(ctx, &req); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": req, "message": "Dockerfile 模板已保存"})
}

// AdminDeleteDockerfileTemplate DELETE /api/v1/apps/admin/dockerfile-templates/:id
func (h *Handler) AdminDeleteDockerfileTemplate(c *gin.Context) {
	ctx := c.Request.Context()
	id := strings.TrimSpace(c.Param("id"))
	if err := h.storage.DeleteDockerfileTemplate(ctx, id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"code": -1, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "message": "Dockerfile 模板已删除", "id": id})
}

// SyncAppSkill POST /api/v1/apps/:slug/sync-skill 手动将应用当前版本的 skill.zip 同步至 OPC 线上平台 (knowledge-opc)
func (h *Handler) SyncAppSkill(c *gin.Context) {
	ctx := c.Request.Context()
	slug := strings.TrimSpace(strings.ToLower(c.Param("slug")))
	if c.GetString(appOwnerKey) != "" && !h.checkAppOwner(c, slug, false) {
		return
	}
	if h.knowledgeSyncer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "未配置 knowledge-opc 技能同步服务"})
		return
	}
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}

	var ver *model.AppDeploymentVersion
	if activeVer, err := h.storage.GetActiveAppVersion(ctx, slug); err == nil && activeVer != nil && activeVer.Version > 0 {
		ver = activeVer
	} else if app.CurrentVersion > 0 {
		if currentVer, err := h.storage.GetAppVersion(ctx, slug, app.CurrentVersion); err == nil && currentVer != nil {
			ver = currentVer
		}
	}
	if ver == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "当前应用尚无已发布的有效版本，无法同步技能"})
		return
	}

	store := h.resolveArtifactStore(ctx)
	if store == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "制品存储服务不可用，无法读取技能包"})
		return
	}
	zipKey := strings.TrimSpace(ver.SkillZipObjectKey)
	if zipKey == "" {
		zipKey = deploy.BuildVersionObjectKey(slug, ver.Version, "skill.zip")
	}
	zipBytes, _, err := store.GetObject(ctx, zipKey)
	if err != nil || len(zipBytes) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": fmt.Sprintf("未找到 v%d 版本的技能包文件", ver.Version)})
		return
	}

	catID, err := h.knowledgeSyncer.PushAndEnableSkill(ctx, zipBytes)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("同步技能到 knowledge-opc 失败: %v", err)})
		return
	}

	now := time.Now()
	if err := h.storage.UpdateAppMetadata(ctx, slug, map[string]interface{}{
		"catalog_skill_id": catID,
		"skill_synced":     true,
		"updated_at":       now,
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("更新技能同步状态失败: %v", err)})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":               true,
		"slug":             slug,
		"version":          ver.Version,
		"catalog_skill_id": catID,
		"skill_synced":     true,
	})
}
