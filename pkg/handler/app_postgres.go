package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"weknora-tokendance/pkg/model"
)

var errApplicationPostgresNameTaken = errors.New("应用数据库名称已被占用")

func applicationPostgresTemplate(resource model.DeployResource) bool {
	return resource.IsDefault && resource.SourceResourceID == "" &&
		(resource.Type == "postgres" || resource.Type == "postgresql") && !strings.HasPrefix(resource.ID, "db-") && !strings.HasPrefix(resource.ID, "appdb-")
}

func (h *Handler) keepsExistingSharedPostgres(ctx context.Context, slug, resourceID string) bool {
	app, err := h.storage.GetAppBySlug(ctx, slug)
	return err == nil && app.CurrentVersion > 0 && h.appUsesResource(ctx, slug, resourceID)
}

func postgresResourceURL(resource model.DeployResource) (*url.URL, error) {
	first := func(fallback string, keys ...string) string {
		for _, key := range keys {
			if value := resource.EnvVars[key]; value != "" {
				return value
			}
		}
		return fallback
	}
	if raw := first("", "DATABASE_URL", "POSTGRES_URL", "DB_URL"); raw != "" {
		dsn, err := url.Parse(raw)
		if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") || dsn.Hostname() == "" || dsn.User == nil {
			return nil, errors.New("平台 PostgreSQL 连接串无效")
		}
		return dsn, nil
	}
	host := first(resource.Host, "PGHOST", "DB_HOST", "POSTGRES_HOST")
	user := first(resource.Username, "PGUSER", "DB_USER", "POSTGRES_USER")
	if host == "" || user == "" {
		return nil, errors.New("平台 PostgreSQL 缺少主机或账号")
	}
	port := resource.Port
	if port == 0 {
		port = 5432
	}
	return &url.URL{Scheme: "postgresql", Host: net.JoinHostPort(host, first(strconv.Itoa(port), "PGPORT", "DB_PORT")),
		User:     url.UserPassword(user, first(resource.Password, "PGPASSWORD", "DB_PASSWORD", "POSTGRES_PASSWORD")),
		Path:     "/" + first(resource.DatabaseName, "PGDATABASE", "DB_NAME", "DB_DATABASE", "POSTGRES_DB"),
		RawQuery: url.Values{"sslmode": {first("prefer", "PGSSLMODE", "DB_SSLMODE")}}.Encode()}, nil
}

func applicationPostgresName(slug string) string {
	return "app_" + strings.ReplaceAll(slug, "-", "_")
}

func newApplicationPostgres(slug, owner, allocationKey string, appID uuid.UUID, source model.DeployResource) (model.DeployResource, error) {
	dsn, err := postgresResourceURL(source)
	if err != nil {
		return model.DeployResource{}, err
	}
	id := strings.ReplaceAll(appID.String(), "-", "")
	name := applicationPostgresName(slug)
	dsn.Path, dsn.RawPath = "/"+name, ""
	query := dsn.Query()
	query.Del("dbname")
	query.Del("database")
	dsn.RawQuery = query.Encode()
	password, _ := dsn.User.Password()
	port := dsn.Port()
	if port == "" {
		port = "5432"
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return model.DeployResource{}, errors.New("平台 PostgreSQL 端口无效")
	}
	connection := dsn.String()
	jdbc := "jdbc:postgresql://" + net.JoinHostPort(dsn.Hostname(), port) + "/" + name
	if sslMode := dsn.Query().Get("sslmode"); sslMode != "" {
		jdbc += "?sslmode=" + url.QueryEscape(sslMode)
	}
	env := map[string]string{
		"PGHOST": dsn.Hostname(), "DB_HOST": dsn.Hostname(), "POSTGRES_HOST": dsn.Hostname(),
		"PGPORT": port, "DB_PORT": port, "POSTGRES_PORT": port,
		"PGUSER": dsn.User.Username(), "DB_USER": dsn.User.Username(), "POSTGRES_USER": dsn.User.Username(),
		"PGPASSWORD": password, "DB_PASSWORD": password, "POSTGRES_PASSWORD": password,
		"PGDATABASE": name, "DB_NAME": name, "DB_DATABASE": name, "POSTGRES_DB": name,
		"DATABASE_URL": connection, "POSTGRES_URL": connection, "DB_URL": connection, "DB_DSN": connection,
		"JDBC_DATABASE_URL": jdbc,
	}
	for _, key := range []string{"PGSSLMODE", "DB_SSLMODE"} {
		if value := dsn.Query().Get("sslmode"); value != "" {
			env[key] = value
		}
	}
	return model.DeployResource{ID: "appdb-" + slug + "--" + id, Name: slug + " 专属 PostgreSQL", Type: "postgres",
		Host: dsn.Hostname(), Port: portNumber, Username: dsn.User.Username(), Password: password, DatabaseName: name,
		EnvVars: env, Enabled: true, AllocationKey: allocationKey, ApplicationID: appID.String(),
		ApplicationOwner: owner, SourceResourceID: source.ID}, nil
}

func (h *Handler) PrepareApplicationPostgres(c *gin.Context) {
	ctx := c.Request.Context()
	slug, owner := c.Param("slug"), c.GetString(appOwnerKey)
	var req struct {
		ResourceID string `json:"resource_id"`
	}
	if owner == "" || !slugRegex.MatchString(slug) || c.ShouldBindJSON(&req) != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_POSTGRES_INVALID", "应用或 PostgreSQL 资源无效")
		return
	}
	if !h.tryLockDeploySlug(slug) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(slug)
	if !h.checkAppOwner(c, slug, true) {
		return
	}
	resources := h.loadEffectiveDeployResources(ctx)
	index := slices.IndexFunc(resources, func(item model.DeployResource) bool { return item.ID == req.ResourceID })
	if index < 0 || !applicationPostgresTemplate(resources[index]) || !h.isEnterpriseResourceAllowed(slug, req.ResourceID) {
		writeErrorEnvelope(c, http.StatusForbidden, "APP_POSTGRES_FORBIDDEN", "请选择当前应用可使用的默认 PostgreSQL 资源")
		return
	}
	source := resources[index]
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		writeErrorEnvelope(c, http.StatusServiceUnavailable, "APP_POSTGRES_UNAVAILABLE", "无法读取应用状态")
		return
	}
	appID := uuid.New()
	if app == nil {
		allocationKey := fmt.Sprintf("%x", sha256.Sum256([]byte(slug+"\x00"+owner)))
		for _, existing := range resources {
			if existing.AllocationKey == allocationKey && existing.ApplicationOwner == owner {
				if id, err := uuid.Parse(existing.ApplicationID); err == nil {
					appID = id
				}
			}
		}
	}
	if app != nil {
		if app.CurrentVersion > 0 && h.appUsesResource(ctx, slug, source.ID) {
			c.JSON(http.StatusOK, postgresResourceSummary(source))
			return
		}
		appID, owner = app.ID, app.CreatedBy
	}
	allocationApp := model.DeployedApp{ID: appID, Slug: slug, CreatedBy: owner}
	if app != nil {
		allocationApp = *app
	}
	resource, err := h.registerApplicationPostgres(ctx, allocationApp, source)
	if err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_CHANGED", err.Error())
		return
	}
	c.JSON(http.StatusOK, postgresResourceSummary(resource))
}

func (h *Handler) registerApplicationPostgres(ctx context.Context, app model.DeployedApp, source model.DeployResource) (model.DeployResource, error) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(app.Slug+"\x00"+app.CreatedBy)))
	if app.ReservationID != "" {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(key+"\x00"+app.ID.String())))
	}
	resources, err := h.storage.ListDeployResources(ctx, false)
	if err != nil {
		return model.DeployResource{}, errors.New("无法读取应用专属 PostgreSQL 资源")
	}
	for _, resource := range resources {
		if resource.AllocationKey == key || (resource.SourceResourceID != "" && resource.ApplicationID == app.ID.String()) {
			if resource.SourceResourceID != source.ID || resource.ApplicationID != app.ID.String() || !resource.Enabled {
				return model.DeployResource{}, errors.New("应用已有其他 PostgreSQL 分配，请核对当前数据库")
			}
			return resource, nil
		}
	}
	resource, err := newApplicationPostgres(app.Slug, app.CreatedBy, key, app.ID, source)
	if err != nil {
		return model.DeployResource{}, err
	}
	if err := h.storage.UpsertDeployResource(ctx, &resource); err != nil {
		return model.DeployResource{}, errors.New("无法登记应用专属 PostgreSQL 资源")
	}
	return resource, nil
}

func postgresResourceSummary(resource model.DeployResource) model.ResourceSummary {
	keys := make([]string, 0, len(resource.EnvVars))
	for key := range resource.EnvVars {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return model.ResourceSummary{ID: resource.ID, Name: resource.Name, Type: resource.Type, Host: resource.Host,
		Port: resource.Port, DatabaseName: resource.DatabaseName, EnvKeys: keys, EnvPreview: resourcePreview(resource.EnvVars)}
}

func (h *Handler) canUseApplicationPostgres(ctx context.Context, slug, owner string, resource model.DeployResource) bool {
	if resource.SourceResourceID == "" {
		return true
	}
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return owner != "" && owner == resource.ApplicationOwner
	}
	return err == nil && app.ID.String() == resource.ApplicationID && owner != "" && h.canManageApp(ctx, app, owner)
}

func (h *Handler) manualApplicationPostgresSource(ctx context.Context, slug string, configs []model.AppConfigItem, resourceIDs []string) (*model.DeployResource, error) {
	keys := []string{"DB_NAME", "DB_DATABASE", "PGDATABASE", "POSTGRES_DB", "DATABASE_URL", "POSTGRES_URL", "DB_URL", "DB_DSN"}
	if !slices.ContainsFunc(configs, func(item model.AppConfigItem) bool {
		return item.ResourceID == "" && item.Value != "" && slices.Contains(keys, item.Key)
	}) {
		return nil, nil
	}
	env, err := h.runtimeAppEnvironment(h.loadEffectiveOnlineResources(ctx), resourceIDs, configs)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(env))
	for _, item := range env {
		values[item.Key] = item.Value
	}
	if values["DATABASE_URL"] == "" && values["POSTGRES_URL"] == "" && values["DB_URL"] == "" {
		values["DATABASE_URL"] = values["DB_DSN"]
	}
	connection, err := postgresResourceURL(model.DeployResource{EnvVars: values})
	if err != nil {
		return nil, nil
	}
	target, err := pgx.ParseConfig(connection.String())
	if err != nil || target.Database != applicationPostgresName(slug) {
		return nil, nil
	}
	for _, source := range h.loadEffectiveDeployResources(ctx) {
		if !source.Enabled || !applicationPostgresTemplate(source) || !h.isEnterpriseResourceAllowed(slug, source.ID) {
			continue
		}
		dsn, err := postgresResourceURL(source)
		if err != nil {
			continue
		}
		admin, err := pgx.ParseConfig(dsn.String())
		if err != nil || !strings.EqualFold(target.Host, admin.Host) || target.Port != admin.Port ||
			target.User != admin.User || target.Password != admin.Password {
			continue
		}
		return &source, nil
	}
	return nil, nil
}

func (h *Handler) ensureManualApplicationPostgres(ctx context.Context, slug string, configs []model.AppConfigItem, resourceIDs []string) error {
	source, err := h.manualApplicationPostgresSource(ctx, slug, configs, resourceIDs)
	if err != nil || source == nil {
		return err
	}
	app, err := h.storage.GetAppBySlug(ctx, slug)
	if err != nil || app.ID == uuid.Nil {
		return errors.New("无法核对应用身份，无法创建专属数据库")
	}
	resource, err := h.registerApplicationPostgres(ctx, *app, *source)
	if err != nil {
		return err
	}
	keepLegacy := false
	if app.CurrentVersion > 0 {
		if active, err := h.storage.GetActiveAppVersion(ctx, slug); err == nil {
			var previous []model.AppConfigItem
			var previousResources []string
			if json.Unmarshal([]byte(active.AppConfigJSON), &previous) == nil &&
				(active.ResourceIDsJSON == "" || json.Unmarshal([]byte(active.ResourceIDsJSON), &previousResources) == nil) {
				priorSource, err := h.manualApplicationPostgresSource(ctx, slug, previous, previousResources)
				keepLegacy = err == nil && priorSource != nil && priorSource.ID == source.ID
			}
		}
	}
	return h.ensureApplicationPostgresWithLegacyReuse(ctx, resource, keepLegacy)
}

func (h *Handler) ensureApplicationPostgres(ctx context.Context, resource model.DeployResource) error {
	return h.ensureApplicationPostgresWithLegacyReuse(ctx, resource, false)
}

func (h *Handler) ensureApplicationPostgresWithLegacyReuse(ctx context.Context, resource model.DeployResource, keepUnmarked bool) error {
	source, err := h.storage.GetDeployResourceByID(ctx, resource.SourceResourceID)
	if err != nil || !source.Enabled {
		return errors.New("PostgreSQL 实例资源不可用")
	}
	dsn, err := postgresResourceURL(*source)
	if err != nil {
		return err
	}
	admin, err := pgx.ParseConfig(dsn.String())
	target, targetErr := pgx.ParseConfig(resource.EnvVars["DATABASE_URL"])
	if err != nil || targetErr != nil || target.Database != resource.DatabaseName ||
		admin.Host != target.Host || admin.Port != target.Port || admin.User != target.User || admin.Password != target.Password {
		return errors.New("PostgreSQL 实例连接配置已变化，请重新确认应用数据库资源")
	}
	conn, err := pgx.ConnectConfig(ctx, admin)
	if err != nil {
		return errors.New("无法连接平台 PostgreSQL 实例")
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", resource.DatabaseName); err != nil {
		return errors.New("无法锁定应用 PostgreSQL 分配")
	}
	var marker, stagingName string
	slugAndID := strings.TrimPrefix(resource.ID, "appdb-")
	split := strings.LastIndex(slugAndID, "--")
	if split >= 0 && slugAndID != resource.ID && resource.DatabaseName == applicationPostgresName(slugAndID[:split]) {
		appID, err := uuid.Parse(resource.ApplicationID)
		if err != nil || appID == uuid.Nil || slugAndID[split+2:] != strings.ReplaceAll(appID.String(), "-", "") {
			return errors.New("无法核对应用专属数据库的所属应用")
		}
		marker = "opc:application:" + appID.String()
		stagingName = "opc_provision_" + strings.ReplaceAll(appID.String(), "-", "")
	}

	storedMarker, err := applicationPostgresMarker(ctx, conn, resource.DatabaseName)
	if err == nil {
		if marker != "" && storedMarker != marker && !(keepUnmarked && storedMarker == "") {
			return fmt.Errorf("%w：%s 已存在且不属于当前应用", errApplicationPostgresNameTaken, resource.DatabaseName)
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return errors.New("无法检查应用专属数据库")
	}
	if marker == "" {
		return createApplicationPostgres(ctx, conn, resource.DatabaseName)
	}

	preparedMarker, err := applicationPostgresMarker(ctx, conn, stagingName)
	if err == nil && preparedMarker != marker {
		stagingName = "opc_provision_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return errors.New("无法检查应用数据库的建库进度")
	}
	stagingIdentifier := pgx.Identifier{stagingName}.Sanitize()
	if preparedMarker != marker {
		if err := createApplicationPostgres(ctx, conn, stagingName); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "COMMENT ON DATABASE "+stagingIdentifier+" IS '"+marker+"'"); err != nil {
			return errors.New("暂未完成应用数据库的归属登记，请重试部署")
		}
	}

	identifier := pgx.Identifier{resource.DatabaseName}.Sanitize()
	if _, err := conn.Exec(ctx, "ALTER DATABASE "+stagingIdentifier+" RENAME TO "+identifier); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P04" {
			return fmt.Errorf("%w：%s 已存在，请核对数据库归属", errApplicationPostgresNameTaken, resource.DatabaseName)
		}
		return errors.New("暂未完成应用数据库的建库操作，请重试部署")
	}
	return nil
}

func applicationPostgresMarker(ctx context.Context, conn *pgx.Conn, name string) (string, error) {
	var marker string
	err := conn.QueryRow(ctx, "SELECT COALESCE(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = $1", name).Scan(&marker)
	return marker, err
}

func createApplicationPostgres(ctx context.Context, conn *pgx.Conn, name string) error {
	identifier := pgx.Identifier{name}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+identifier); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P04" {
			return fmt.Errorf("%w：%s 已存在，请核对数据库归属", errApplicationPostgresNameTaken, name)
		}
		return errors.New("无法创建应用专属数据库，请核对平台数据库账号的建库权限")
	}
	return nil
}
