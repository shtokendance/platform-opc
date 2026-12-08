package main

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/accountcenter"
	"weknora-tokendance/pkg/adminauth"
	"weknora-tokendance/pkg/auth"
	"weknora-tokendance/pkg/authz"
	"weknora-tokendance/pkg/handler"
	"weknora-tokendance/pkg/kbridge"
	"weknora-tokendance/pkg/storage"
	"weknora-tokendance/pkg/syncer"
	"weknora-tokendance/pkg/syncservice"
	"weknora-tokendance/pkg/web"
	"weknora-tokendance/pkg/wecom"
	"weknora-tokendance/pkg/workopc"

	"github.com/gin-gonic/gin"
)

func main() {
	configPath := "config.yaml"
	if len(os.Args) > 1 {
		configPath = os.Args[1]
	}

	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		log.Fatalf("Failed to load config from %s: %v", configPath, err)
	}

	log.Println("[Main] Initializing Storage...")
	storageInstance, err := storage.NewStorage(cfg.Database)
	if err != nil {
		log.Fatalf("Failed to connect database: %v", err)
	}

	// 平台自有状态库（与 WeKnora 库分离、独立账号）：审计、身份、授权与同步账本均落此库
	log.Println("[Main] Connecting platform state database...")
	stateDB, err := storage.NewStateDB(cfg.StateDB)
	if err != nil {
		log.Fatalf("Failed to connect state database: %v", err)
	}
	storageInstance.WithStateDB(stateDB)

	// 启动时在状态库上按序执行显式版本化迁移（幂等，事务内执行）
	if err := storageInstance.RunMigrations(context.Background()); err != nil {
		log.Fatalf("Failed to run state database migrations: %v", err)
	}

	// 应用部署专属数据库 deploy-opc：自动建库并迁移历史应用、基础资源及 Dockerfile 模板
	log.Printf("[Main] Connecting deploy-opc database (%s)...", cfg.DeployDB.DBName)
	deployDB, err := storage.NewDeployDB(cfg.DeployDB, cfg.Database)
	if err != nil {
		log.Printf("[Main] WARNING: Failed to connect dedicated deploy-opc database (%v), falling back to main database", err)
	} else {
		storageInstance.WithDeployDB(deployDB)
	}
	if err := storageInstance.BootstrapDeployDB(context.Background(), cfg.AppDeploy.OnlineResources, cfg.DeployDB); err != nil {
		log.Printf("[Main] WARNING: BootstrapDeployDB returned error: %v", err)
	}

	if cfg.Admin.Key == "" {
		log.Fatal("Admin.Key is required (config admin.key or env PLATFORM_ADMIN_KEY): refusing to start with open admin API")
	}
	if cfg.Auth.Key == "" {
		log.Fatal("Auth.Key is required (config auth.key or env PLATFORM_AUTH_KEY): refusing to start with open integration auth API")
	}
	if cfg.Bridge.Key == "" {
		log.Fatal("Bridge.Key is required (config bridge.key or env PLATFORM_BRIDGE_KEY): refusing to start without knowledge compat bridge signing key")
	}
	if strings.TrimSpace(cfg.Server.ExternalBaseURL) == "" {
		log.Fatal("Server.ExternalBaseURL is required (config server.external_base_url or env EXTERNAL_BASE_URL): refusing to derive callback URLs from forgeable request Host headers")
	}

	log.Println("[Main] Initializing WeCom Client...")
	wecomClient := wecom.NewClient(cfg.WeCom)

	var acClient *accountcenter.Client
	if !cfg.GraphQL.UsesNativeWeCom() {
		log.Println("[Main] Initializing Unified Account Center Client...")
		acClient = accountcenter.NewClient(cfg.GraphQL.Endpoint)
	}

	log.Println("[Main] Initializing Syncer & AuthService...")
	syncerInstance := syncer.NewSyncer(cfg, wecomClient, acClient, storageInstance)
	authInstance := auth.NewAuthService(cfg, storageInstance)

	// knowledge 兼容桥（TASK-P09 / ADR-004）：为有效映射用户签发 ≤120s 上游个人
	// token（签名密钥 Bridge.Key 独立注入），并作为撤权上游 token 撤销器
	// （authz.TokenRevoker）与失效通知通道接入撤权引擎。
	bridge := kbridge.New(
		kbridge.Config{
			SignKey:         cfg.Bridge.Key,
			WorkspaceTokens: cfg.Bridge.WorkspaceTokens,
			Audit:           storageInstance.InsertAuditEvent,
		},
		storageInstance,
		authz.NewEntitlementChecker(storageInstance, nil),
		kbridge.NewWeKnoraStore(storageInstance),
	)

	// 手动同步服务（TASK-P08 / INT-130）：同步运行状态机的唯一入口。
	// BND-130：删除启动即跑的全量同步与 cron 定时注册（旧触发点归一），
	// 全量/单部门同步统一走 /integration/v1/admin/sync/runs。
	syncService := syncservice.NewService(cfg, acClient, storageInstance, syncerInstance,
		syncservice.WithRevoker(bridge))

	// 初始化 HTTP 服务
	r := gin.Default()
	h := handler.NewHandler(cfg, wecomClient, acClient, syncerInstance, authInstance, storageInstance)
	h.SetSyncService(syncService)

	// 注册路由
	wecomGroup := r.Group("/wecom")
	{
		wecomGroup.GET("/login", h.LoginRedirect)           // 企微扫码/网页免登入口
		wecomGroup.GET("/callback", h.OAuthCallback)        // 企微回调 (含 URL 验证与 OAuth 登录)
		wecomGroup.POST("/callback", h.HandleEventCallback) // 企微事件与消息通知回调
		wecomGroup.POST("/sync", h.TriggerSync)             // 旧手动同步端点：410 Gone（BND-130，归一到 admin/sync/runs）
	}

	oidcGroup := r.Group("/oidc")
	{
		oidcGroup.GET("/authorize", h.OIDCAuthorize)
		oidcGroup.POST("/token", h.OIDCToken)
		oidcGroup.GET("/userinfo", h.OIDCUserInfo)
	}

	adminAuthCfg := adminauth.MiddlewareConfig{
		Secret:         []byte(cfg.Admin.Key),
		AllowedOrigins: cfg.Admin.AllowedOrigins,
		Audit:          storageInstance.InsertAuditEvent,
	}
	adminauth.RegisterConsoleSession(r, adminAuthCfg)
	r.GET("/admin/login", func(c *gin.Context) {
		content, err := web.AdminFS.ReadFile("admin_login.html")
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	})

	// 空间与用户配置同步管理后台
	navContent, err := web.AdminFS.ReadFile("nav.html")
	if err != nil {
		log.Fatalf("Admin nav template not found: %v", err)
	}
	navTmpl, err := template.New("nav").Parse(string(navContent))
	if err != nil {
		log.Fatalf("Admin nav template parse failed: %v", err)
	}

	r.GET("/admin", adminauth.ConsolePage(adminAuthCfg), func(c *gin.Context) {
		content, err := web.AdminFS.ReadFile("admin.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "Admin UI template not found")
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	})

	r.GET("/admin/nav", func(c *gin.Context) {
		content, err := renderNavPage(navTmpl, cfg)
		if err != nil {
			c.String(http.StatusInternalServerError, "Admin nav render failed")
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	})

	r.GET("/admin/deploy", adminauth.ConsolePage(adminAuthCfg), func(c *gin.Context) {
		content, err := web.AdminFS.ReadFile("deploy_admin.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "Deploy admin template not found")
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	})

	r.GET("/admin/workopc", adminauth.ConsolePage(adminAuthCfg), func(c *gin.Context) {
		content, err := web.AdminFS.ReadFile("workopc_admin.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "WorkOPC admin template not found")
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", content)
	})

	r.GET("/admin/static/:filename", func(c *gin.Context) {
		filename := c.Param("filename")
		content, err := web.AdminFS.ReadFile(filename)
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		c.Data(http.StatusOK, "application/javascript; charset=utf-8", content)
	})

	// 管理 API 全组挂载服务内认证 + CSRF 防护（BND-170/171）；
	// 后续 INT-130/INT-141 新增的管理路由复用同一中间件，按路由组追加即可

	adminAPI := r.Group("/admin/api", adminauth.RequireAdmin(adminAuthCfg))
	{
		adminAPI.GET("/overview", h.AdminGetOverview)
		adminAPI.GET("/spaces", h.AdminListSpaces)
		adminAPI.POST("/sync/all", h.AdminTriggerSyncAll)
		adminAPI.POST("/spaces/:id/sync", h.AdminTriggerSyncSpace)
		adminAPI.GET("/users", h.AdminListUsers)
		adminAPI.POST("/spaces/:id/admins", h.AdminUpdateSpaceAdmin)
		adminAPI.GET("/root-config", h.AdminGetRootConfig)
		adminAPI.PUT("/root-config/models", h.AdminUpdateRootModels)
		adminAPI.POST("/root-config/models/test-connection", h.AdminTestRootModelConnection)
		adminAPI.PUT("/root-config/storage", h.AdminUpdateRootStorage)
		adminAPI.GET("/root-config/sandbox", h.AdminGetRootSandbox)
		adminAPI.PUT("/root-config/sandbox", h.AdminUpdateRootSandbox)
		adminAPI.POST("/root-config/broadcast", h.AdminBroadcastRootConfig)

		// deploy-opc 管理面 API
		adminAPI.GET("/deploy/apps", h.ListApps)
		adminAPI.GET("/deploy/resource-recovery", h.AdminListAppResourceRecovery)
		adminAPI.POST("/deploy/resource-recovery/:id", h.AdminUpdateAppResourceRecovery)
		adminAPI.GET("/deploy/apps/backups", h.ListAppVolumeBackups)
		adminAPI.GET("/deploy/apps/backups/:id/download", h.DownloadAppVolumeBackupFile)
		adminAPI.DELETE("/deploy/apps/backups/:id", h.DeleteAppVolumeBackup)
		adminAPI.GET("/deploy/apps/:slug/logs", h.GetAppLogs)
		adminAPI.GET("/deploy/apps/:slug/storage/backup", h.DownloadAppStorageBackup)
		adminAPI.POST("/deploy/apps/:slug/storage/backups", h.CreateAppVolumeBackup)
		adminAPI.GET("/deploy/apps/:slug/versions", h.ListAppVersions)
		adminAPI.GET("/deploy/apps/:slug/versions/:version/artifacts/:filename", h.DownloadAppVersionArtifact)
		adminAPI.POST("/deploy/apps/:slug/rollback", h.RollbackAppVersion)
		adminAPI.PUT("/deploy/apps/:slug/config", h.UpdateAppConfig)
		adminAPI.POST("/deploy/apps/:slug/recheck", h.RecheckAppHealth)
		adminAPI.POST("/deploy/apps/:slug/verify", h.RecheckAppHealth)
		adminAPI.POST("/deploy/apps/:slug/migrate-data", h.MigrateAppData)
		adminAPI.PUT("/deploy/apps/:slug", h.AdminUpdateDeployApp)
		adminAPI.POST("/deploy/apps/:slug/admins", h.AdminUpdateAppAdmin)
		adminAPI.DELETE("/deploy/apps/:slug", h.AdminDeleteDeployApp)
		adminAPI.GET("/deploy/storage", h.AdminGetGlobalStorage)
		adminAPI.POST("/deploy/storage/orphan-volumes/purge", h.AdminPurgeOrphanVolumes)
		adminAPI.DELETE("/deploy/storage/volumes/:name", h.AdminDeleteVolume)
		adminAPI.GET("/deploy/resources", h.AdminListDeployResources)
		adminAPI.POST("/deploy/resources", h.AdminUpsertDeployResource)
		adminAPI.PUT("/deploy/resources/:id", h.AdminUpsertDeployResource)
		adminAPI.DELETE("/deploy/resources/:id", h.AdminDeleteDeployResource)
		adminAPI.GET("/deploy/dockerfile-templates", h.AdminListDockerfileTemplates)
		adminAPI.POST("/deploy/dockerfile-templates", h.AdminUpsertDockerfileTemplate)
		adminAPI.PUT("/deploy/dockerfile-templates/:id", h.AdminUpsertDockerfileTemplate)
		adminAPI.DELETE("/deploy/dockerfile-templates/:id", h.AdminDeleteDockerfileTemplate)
	}

	workopcStore, err := workopc.NewStore(workopc.StoreConfig{
		Endpoint:        cfg.MinIO.Endpoint,
		AccessKeyID:     cfg.MinIO.AccessKeyID,
		SecretAccessKey: cfg.MinIO.SecretAccessKey,
		UseSSL:          cfg.MinIO.UseSSL,
		Bucket:          cfg.WorkOPCReleases.Bucket,
		LocalDir:        cfg.WorkOPCReleases.LocalDir,
	})
	if err != nil {
		log.Fatalf("Failed to initialize WorkOPC release store: %v", err)
	}
	workopcHandler := handler.NewWorkOPCHandler(cfg, storageInstance, workopcStore)
	workopcAdmin := adminAPI.Group("/workopc")
	{
		workopcAdmin.GET("/overview", workopcHandler.AdminOverview)
		workopcAdmin.GET("/releases", workopcHandler.AdminListReleases)
		workopcAdmin.POST("/releases", workopcHandler.AdminCreateRelease)
		workopcAdmin.GET("/releases/:id", workopcHandler.AdminGetRelease)
		workopcAdmin.PUT("/releases/:id", workopcHandler.AdminUpdateRelease)
		workopcAdmin.DELETE("/releases/:id", workopcHandler.AdminDeleteRelease)
		workopcAdmin.POST("/releases/:id/artifacts", workopcHandler.AdminUploadArtifact)
		workopcAdmin.DELETE("/releases/:id/artifacts/:artifactId", workopcHandler.AdminDeleteArtifact)
		workopcAdmin.POST("/releases/:id/publish", workopcHandler.AdminPublishRelease)
		workopcAdmin.POST("/releases/:id/rollback", workopcHandler.AdminRollbackRelease)
		workopcAdmin.POST("/releases/:id/yank", workopcHandler.AdminYankRelease)
		workopcAdmin.GET("/audit", workopcHandler.AdminListAuditLogs)
	}
	workopcPublic := r.Group("/workopc")
	{
		workopcPublic.GET("/download/latest.json", workopcHandler.PublicLatestJSON)
		workopcPublic.GET("/download/links", workopcHandler.PublicDownloadLinks)
		workopcPublic.GET("/update/changelog", workopcHandler.PublicChangelog)
		workopcPublic.GET("/download/:target", workopcHandler.PublicDownloadTarget)
		workopcPublic.HEAD("/download/:target", workopcHandler.PublicDownloadTarget)
		workopcPublic.GET("/installers/:id/:target/:filename", workopcHandler.PublicDownloadReleaseInstaller)
		workopcPublic.HEAD("/installers/:id/:target/:filename", workopcHandler.PublicDownloadReleaseInstaller)
		workopcPublic.GET("/update/feeds/:target/:filename", workopcHandler.PublicUpdateFeed)
		workopcPublic.HEAD("/update/feeds/:target/:filename", workopcHandler.PublicUpdateFeed)
		workopcPublic.GET("/update/bin/:target/*filepath", workopcHandler.PublicUpdateBinary)
		workopcPublic.HEAD("/update/bin/:target/*filepath", workopcHandler.PublicUpdateBinary)
		workopcPublic.GET("/update/policy", workopcHandler.PublicUpdatePolicy)
		workopcPublic.POST("/update/policy", workopcHandler.PublicUpdatePolicy)
		workopcPublic.GET("/update/api/v0/check_client_update", workopcHandler.PublicUpdatePolicy)
	}

	// Legacy desktop URLs share enterprise access rules with /integration/v1/apps.
	appsAPI := r.Group("/api/v1/apps", handler.AppsDesktopCORS())
	appsAPI.OPTIONS("/*path", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	// Older Work analysis reads server Dockerfile templates before publishing.
	appsAPI.GET("/dockerfile-templates", h.GetDockerfileTemplates)
	h.RegisterEnterpriseAppRoutes(appsAPI.Group(""))
	// Keep management console URLs while requiring its existing admin session.
	appAdmin := appsAPI.Group("/admin", adminauth.RequireAdmin(adminAuthCfg))
	appAdmin.GET("/resources", h.AdminListDeployResources)
	appAdmin.POST("/resources", h.AdminUpsertDeployResource)
	appAdmin.PUT("/resources/:id", h.AdminUpsertDeployResource)
	appAdmin.DELETE("/resources/:id", h.AdminDeleteDeployResource)
	appAdmin.GET("/dockerfile-templates", h.AdminListDockerfileTemplates)
	appAdmin.POST("/dockerfile-templates", h.AdminUpsertDockerfileTemplate)
	appAdmin.PUT("/dockerfile-templates/:id", h.AdminUpsertDockerfileTemplate)
	appAdmin.DELETE("/dockerfile-templates/:id", h.AdminDeleteDockerfileTemplate)
	appAdmin.GET("/storage", h.AdminGetGlobalStorage)
	appAdmin.POST("/storage/orphan-volumes/purge", h.AdminPurgeOrphanVolumes)
	appAdmin.DELETE("/storage/volumes/:name", h.AdminDeleteVolume)

	r.GET("/health", h.HealthCheck)

	// 客户端认证接口组（TASK-P04 / INT-101）：桌面客户端登录事务、令牌轮换与兑换。
	// 审计落在平台状态库；错误信封 {error:{code,message,request_id}}。
	integrationHandler := handler.NewIntegrationHandler(cfg, wecomClient, acClient, storageInstance, syncerInstance)
	v1 := r.Group("/integration/v1")
	h.RegisterEnterpriseApps(v1)
	{
		v1.POST("/auth/authorize", integrationHandler.Authorize)
		v1.GET("/auth/callback", integrationHandler.Callback)
		v1.POST("/auth/token", integrationHandler.Token)
		v1.POST("/auth/refresh", integrationHandler.Refresh)
		v1.POST("/auth/logout", integrationHandler.Logout)
		v1.GET("/session", integrationHandler.Session)
		v1.POST("/auth/code-exchange", integrationHandler.CodeExchange)
	}

	// 手动同步服务管理接口组（TASK-P08 / INT-130）：同步运行与身份冲突治理。
	// 复用 P01 认证 + CSRF（RequireAdminAuth：dept_admin 的租户范围由各端点按 claims 判定）。
	adminSyncHandler := handler.NewAdminSyncHandler(cfg, storageInstance, syncService)
	adminSync := v1.Group("/admin", adminauth.RequireAdminAuth(adminAuthCfg))
	{
		adminSync.POST("/sync/runs", adminSyncHandler.CreateSyncRun)
		adminSync.GET("/sync/runs", adminSyncHandler.ListSyncRuns)
		adminSync.GET("/sync/runs/:id", adminSyncHandler.GetSyncRun)
		adminSync.POST("/sync/runs/:id/retry", adminSyncHandler.RetrySyncRun)
		adminSync.GET("/identity-conflicts", adminSyncHandler.ListIdentityConflicts)
		adminSync.POST("/identity-conflicts/:id/resolve", adminSyncHandler.ResolveIdentityConflict)
	}

	// 服务间接口组（TASK-P05/P06 / INT-102）：任务租约签发/续期、授权视图与撤权。
	// 全部端点要求 system_admin 服务 token；撤权先事务持久化、提交后异步通知。
	// P09：上游 token 撤销器注入兼容桥，桥同时注册为失效通知通道。
	internalHandler := handler.NewInternalHandler(cfg, storageInstance, handler.WithTokenRevoker(bridge))
	internal := v1.Group("/internal", internalHandler.RequireServiceToken)
	{
		internal.POST("/grants", internalHandler.IssueGrant)
		internal.POST("/grants/:id/renew", internalHandler.RenewGrant)
		internal.GET("/authz", internalHandler.AuthzView)
		internal.POST("/authz", internalHandler.AuthzBatch)
		internal.POST("/revoke", internalHandler.Revoke)
	}
	internalHandler.Notifier().Register(bridge)
	if cfg.Code.BaseURL != "" {
		internalHandler.Notifier().Register(&authz.CodeInvalidateChannel{BaseURL: cfg.Code.BaseURL, ServiceToken: cfg.Code.ServiceToken})
		log.Printf("[Init] code invalidate push channel registered (base_url=%s)", cfg.Code.BaseURL)
	}
	internalHandler.Notifier().Start(context.Background())

	// 知识适配接口组（TASK-P07 / INT-120）：检索、内容读取与原文件下载。
	// Bearer 平台 access token；服务端重授权（tenant ∈ active entitlements，
	// 桥内强制）；桥不可用/上游超时 15s → 502 UPSTREAM_UNAVAILABLE，绝不降级共享凭据。
	knowledgeHandler := handler.NewKnowledgeHandler(cfg, storageInstance, bridge)
	{
		v1.POST("/knowledge/search", knowledgeHandler.Search)
		v1.POST("/knowledge/search-task", internalHandler.RequireServiceToken, knowledgeHandler.SearchTask)
		v1.GET("/knowledge/:id", knowledgeHandler.GetKnowledge)
		v1.GET("/knowledge/:id/file", knowledgeHandler.DownloadFile)
	}

	// MCP 精确调用转发接口组（INT-150 platform 段，REQ-009/ADR-009/EXT-002）：
	// 客户端不直连 knowledge integration 路由；平台校验会话与 entitlement 后，
	// 桥签 120s 上游 token + HS256 调用上下文（bridge.key 签名），knowledge
	// 按 actor_kind=user 裁定策略，状态码与 code 原样透传，超时 502。
	// invoke-task 与 task 查询/取消为 task-actor 段（P12）：服务 token 入口，
	// actor_kind=task 且 task_id/device 绑定；查询/取消与会话入口同路径按
	// Authorization 类型分发。
	mcpHandler := handler.NewMCPHandler(cfg, storageInstance, bridge)
	{
		v1.POST("/mcp/invoke", mcpHandler.Invoke)
		v1.POST("/mcp/invoke-task", internalHandler.RequireServiceToken, mcpHandler.InvokeTask)
		v1.GET("/mcp/invocations/:id", mcpHandler.GetInvocation)
		v1.POST("/mcp/invocations/:id/cancel", mcpHandler.CancelInvocation)
		v1.POST("/mcp/invocations/:id/decision", mcpHandler.DecideInvocation)
		v1.GET("/mcp/services", mcpHandler.ListServices)
	}

	// 企业资源接口组（WORK-RESOURCES-001 / INT-101/103）：知识库与技能目录的
	// 只读列表、单项目录授权与原始归档下载代理。按当前 entitlement 逐空间用
	// 个人桥 token 查 knowledge，不查 release/发布状态（旧发布协调已随
	// BND-010 删除，旧路径返回 404）。
	resourcesHandler := handler.NewResourcesHandler(cfg, storageInstance, bridge)
	{
		v1.GET("/resources/knowledge-bases", resourcesHandler.ListKnowledgeBases)
		v1.GET("/resources/skills", resourcesHandler.ListSkillCatalogs)
		v1.GET("/resources/skills/:catalog_id", resourcesHandler.GetSkillCatalog)
		v1.GET("/resources/skills/:catalog_id/archive", resourcesHandler.DownloadSkillCatalogArchive)
	}

	llmHandler := handler.NewLLMHandler(cfg, storageInstance)
	{
		v1.GET("/llm/models", llmHandler.ListModels)
	}

	port := cfg.Server.Port
	if port == 0 {
		port = 3002
	}

	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			h.CleanupExpiredAppVolumeBackups(context.Background())
			<-ticker.C
		}
	}()

	srv := &http.Server{
		Addr:    fmt.Sprintf(":%d", port),
		Handler: r,
	}
	deliveryCtx, stopDelivery := context.WithCancel(context.Background())
	defer stopDelivery()
	go h.RecoverAppDeliveries(deliveryCtx)

	go func() {
		log.Printf("[Main] TokenDance Gateway 服务正在监听端口 :%d ...", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	// 优雅停机
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	stopDelivery()
	log.Println("[Main] 正在关闭服务...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatal("Server forced to shutdown:", err)
	}

	log.Println("[Main] 服务已安全退出。")
}

type navCardView struct {
	Title       string
	Description string
	URL         string
	Icon        string
	Badge       string
	BadgeClass  string
	CardBorder  string
	IconBg      string
	TitleHover  string
	ArrowHover  string
	NewTab      bool
}

type navGroupView struct {
	Name       string
	BadgeClass string
	Items      []navCardView
}

type navPageView struct {
	Nav    config.NavConfig
	Groups []navGroupView
}

func isNavDisabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "none", "disabled", "-":
		return true
	default:
		return false
	}
}

func resolveNavField(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if isNavDisabled(trimmed) {
		return ""
	}
	if trimmed == "" {
		return fallback
	}
	return trimmed
}

func effectiveNavConfig(cfg *config.Config) config.NavConfig {
	var nav config.NavConfig
	var base string
	if cfg != nil {
		nav = cfg.Admin.Nav
		base = strings.TrimRight(strings.TrimSpace(cfg.Server.ExternalBaseURL), "/")
	}
	if base == "" {
		base = "https://shtokendance.benlai.com"
	}
	if strings.TrimSpace(nav.EnvLabel) == "" {
		nav.EnvLabel = "生产"
	} else {
		nav.EnvLabel = strings.TrimSpace(nav.EnvLabel)
	}
	nav.LLMGatewayURL = resolveNavField(nav.LLMGatewayURL, "https://opc-litellm.benlai.com")
	nav.MCPAdminURL = resolveNavField(nav.MCPAdminURL, "https://opc-mcp-admin.benlai.com")
	nav.MCPGatewayURL = resolveNavField(nav.MCPGatewayURL, "https://opc-mcp-admin.benlai.com")
	nav.DeployPath = resolveNavField(nav.DeployPath, "/admin/deploy")
	nav.KnowledgeURL = resolveNavField(nav.KnowledgeURL, base+"/")
	nav.CodeOPCURL = resolveNavField(nav.CodeOPCURL, "")
	nav.LangfuseURL = resolveNavField(nav.LangfuseURL, "")
	return nav
}

func navColorClasses(color string) (cardBorder, iconBg, titleHover, arrowHover string) {
	switch strings.ToLower(strings.TrimSpace(color)) {
	case "emerald":
		return "hover:border-emerald-300", "bg-emerald-50", "group-hover:text-emerald-700", "group-hover:text-emerald-500"
	case "sky":
		return "hover:border-sky-300", "bg-sky-50", "group-hover:text-sky-700", "group-hover:text-sky-500"
	case "amber":
		return "hover:border-amber-300", "bg-amber-50", "group-hover:text-amber-700", "group-hover:text-amber-500"
	case "rose":
		return "hover:border-rose-300", "bg-rose-50", "group-hover:text-rose-700", "group-hover:text-rose-500"
	case "violet":
		return "hover:border-violet-300", "bg-violet-50", "group-hover:text-violet-700", "group-hover:text-violet-500"
	default:
		return "hover:border-indigo-300", "bg-indigo-50", "group-hover:text-indigo-700", "group-hover:text-indigo-500"
	}
}

func toNavCardView(item config.NavItemConfig, defaultEnvLabel string) navCardView {
	cardBorder, iconBg, titleHover, arrowHover := navColorClasses(item.Color)
	badge := strings.TrimSpace(item.Badge)
	if badge == "" {
		badge = defaultEnvLabel
	}
	badgeClass := "text-slate-500 bg-slate-100 border-slate-200"
	if badge == "deploy-opc" {
		badgeClass = "text-emerald-700 bg-emerald-50 border-emerald-200"
	}
	icon := strings.TrimSpace(item.Icon)
	if icon == "" {
		icon = "🔗"
	}
	newTab := strings.HasPrefix(item.URL, "http://") || strings.HasPrefix(item.URL, "https://")
	if item.NewTab != nil {
		newTab = *item.NewTab
	}
	return navCardView{
		Title:       item.Title,
		Description: item.Description,
		URL:         item.URL,
		Icon:        icon,
		Badge:       badge,
		BadgeClass:  badgeClass,
		CardBorder:  cardBorder,
		IconBg:      iconBg,
		TitleHover:  titleHover,
		ArrowHover:  arrowHover,
		NewTab:      newTab,
	}
}

func buildNavGroups(nav config.NavConfig) []navGroupView {
	items := nav.Items
	if len(items) == 0 {
		items = []config.NavItemConfig{
			{Group: "平台组件", Title: "LLM Gateway Admin", Description: "llm-gateway 管理台：模型接入、路由与密钥配置", URL: nav.LLMGatewayURL, Icon: "🧠", Color: "indigo"},
			{Group: "平台组件", Title: "MCP Admin", Description: "mcp-admin 管理台：MCP 服务与工具注册发布管理", URL: nav.MCPAdminURL, Icon: "🛠️", Color: "emerald"},
			{Group: "平台组件", Title: "MCP Gateway", Description: "mcp-gateway 服务网关：MCP 协议对外访问入口", URL: nav.MCPGatewayURL, Icon: "🔌", Color: "sky"},
			{Group: "平台组件", Title: "Deploy-OPC 资源与部署治理", Description: "应用信息与 Dockerfile 管理、基础服务资源配置、Dockerfile 语言模板库", URL: nav.DeployPath, Icon: "🚀", Badge: "deploy-opc", Color: "emerald"},
			{Group: "平台组件", Title: "Knowledge OPC", Description: "knowledage-opc 知识库平台主站：空间与文档管理", URL: nav.KnowledgeURL, Icon: "📚", Color: "amber"},
			{Group: "平台组件", Title: "CodeOPC", Description: "code-opc 云端编码与任务协同工作台", URL: nav.CodeOPCURL, Icon: "💻", Color: "violet"},
			{Group: "可观测性", Title: "Langfuse", Description: "LLM 可观测平台：调用追踪、评测与成本分析", URL: nav.LangfuseURL, Icon: "📈", Color: "rose"},
		}
	}

	groupOrder := make([]string, 0, 4)
	groupMap := make(map[string]*navGroupView)
	for _, item := range items {
		urlStr := strings.TrimSpace(item.URL)
		if urlStr == "" || isNavDisabled(urlStr) {
			continue
		}
		item.URL = urlStr
		groupName := strings.TrimSpace(item.Group)
		if groupName == "" {
			groupName = "平台组件"
		}
		grp, exists := groupMap[groupName]
		if !exists {
			badgeClass := "bg-indigo-100 text-indigo-700 border-indigo-200"
			if groupName == "可观测性" {
				badgeClass = "bg-rose-100 text-rose-700 border-rose-200"
			}
			grp = &navGroupView{Name: groupName, BadgeClass: badgeClass}
			groupMap[groupName] = grp
			groupOrder = append(groupOrder, groupName)
		}
		grp.Items = append(grp.Items, toNavCardView(item, nav.EnvLabel))
	}

	groups := make([]navGroupView, 0, len(groupOrder))
	for _, name := range groupOrder {
		groups = append(groups, *groupMap[name])
	}
	return groups
}

func renderNavPage(tmpl *template.Template, cfg *config.Config) ([]byte, error) {
	nav := effectiveNavConfig(cfg)
	view := navPageView{
		Nav:    nav,
		Groups: buildNavGroups(nav),
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, view); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
