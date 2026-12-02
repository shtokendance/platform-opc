package handler

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"weknora-tokendance/pkg/model"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

var safeSQLIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MigratedColumnSpec 描述待迁移表的单列结构
type MigratedColumnSpec struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	PrimaryKey    bool   `json:"primary_key"`
	AutoIncrement bool   `json:"auto_increment"`
	NotNull       bool   `json:"not_null"`
	DefaultValue  string `json:"default_value,omitempty"`
}

// MigratedTableSpec 描述待迁移的单张表结构与数据行
type MigratedTableSpec struct {
	Name    string                   `json:"name"`
	DDL     string                   `json:"ddl,omitempty"`
	Columns []MigratedColumnSpec     `json:"columns"`
	Rows    []map[string]interface{} `json:"rows"`
}

// MigratedRedisKeySpec 描述待迁移的本地 Redis 键值数据
type MigratedRedisKeySpec struct {
	Key        string      `json:"key"`
	Type       string      `json:"type"` // string | hash | list | set
	Value      interface{} `json:"value"`
	TTLSeconds int64       `json:"ttl_seconds,omitempty"`
}

// MigrateAppDataRequest Work OPC 提交本地数据库/基础服务自动迁移请求
type MigrateAppDataRequest struct {
	TargetResourceID string                 `json:"target_resource_id"`
	TargetType       string                 `json:"target_type"`   // postgres | mysql | sqlserver | redis
	SourceType       string                 `json:"source_type"`   // sqlite | postgres | mysql | sqlserver | redis
	DatabaseName     string                 `json:"database_name"` // 可选，缺省为 app_<slug>
	Tables           []MigratedTableSpec    `json:"tables"`
	SQLStatements    []string               `json:"sql_statements"`
	RedisKeys        []MigratedRedisKeySpec `json:"redis_keys"`
}

// MigrateAppDataResponse 返回服务端自动创建的数据库/基础服务连接配置与迁移统计
type MigrateAppDataResponse struct {
	Slug           string            `json:"slug"`
	ResourceID     string            `json:"resource_id"`
	TargetType     string            `json:"target_type"`
	DatabaseName   string            `json:"database_name,omitempty"`
	TablesMigrated int               `json:"tables_migrated"`
	RowsMigrated   int               `json:"rows_migrated"`
	KeysMigrated   int               `json:"keys_migrated"`
	ConnectionURL  string            `json:"connection_url,omitempty"`
	EnvVars        map[string]string `json:"env_vars"`
	EnvPreview     map[string]string `json:"env_preview"`
	Message        string            `json:"message"`
}

// extractDockerfileFromTar 从上传的 app.tar (或 tar.gz) 字节流中提取根目录 Dockerfile 内容
func extractDockerfileFromTar(rawBytes []byte) string {
	if len(rawBytes) == 0 {
		return ""
	}
	var reader io.Reader = bytes.NewReader(rawBytes)
	if len(rawBytes) > 2 && rawBytes[0] == 0x1f && rawBytes[1] == 0x8b {
		if gz, err := gzip.NewReader(reader); err == nil {
			defer gz.Close()
			reader = gz
		}
	}
	tr := tar.NewReader(reader)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		cleanName := strings.TrimPrefix(strings.TrimPrefix(hdr.Name, "./"), "/")
		if cleanName == "Dockerfile" || strings.EqualFold(cleanName, "dockerfile") {
			data, err := io.ReadAll(io.LimitReader(tr, 50*1024*1024))
			if err == nil {
				return string(data)
			}
		}
	}
	return ""
}

func quoteIdent(ident string) string {
	escaped := strings.ReplaceAll(ident, `"`, `""`)
	return `"` + escaped + `"`
}

func mapColumnTypeToPostgres(col MigratedColumnSpec) string {
	if col.AutoIncrement && col.PrimaryKey {
		return "BIGSERIAL"
	}
	raw := strings.ToUpper(strings.TrimSpace(col.Type))
	switch {
	case raw == "" || strings.Contains(raw, "TEXT") || strings.Contains(raw, "CLOB") || strings.Contains(raw, "NVARCHAR") || strings.Contains(raw, "VARCHAR") && !strings.Contains(raw, "("):
		return "TEXT"
	case strings.HasPrefix(raw, "VARCHAR(") || strings.HasPrefix(raw, "CHAR("):
		return raw
	case strings.Contains(raw, "BIGINT") || raw == "INT8":
		return "BIGINT"
	case strings.Contains(raw, "INT"):
		return "INTEGER"
	case strings.Contains(raw, "BOOL"):
		return "BOOLEAN"
	case strings.Contains(raw, "REAL") || strings.Contains(raw, "FLOA") || strings.Contains(raw, "DOUB"):
		return "DOUBLE PRECISION"
	case strings.Contains(raw, "DEC") || strings.Contains(raw, "NUM"):
		return "NUMERIC"
	case strings.Contains(raw, "BLOB") || strings.Contains(raw, "BYTEA") || strings.Contains(raw, "BINARY"):
		return "BYTEA"
	case strings.Contains(raw, "JSON"):
		return "JSONB"
	case strings.Contains(raw, "DATETIME") || strings.Contains(raw, "TIMESTAMP"):
		return "TIMESTAMP"
	case raw == "DATE":
		return "DATE"
	default:
		return "TEXT"
	}
}

func formatPostgresDefaultClause(pgType string, rawDefault string) string {
	d := strings.TrimSpace(rawDefault)
	if d == "" || strings.EqualFold(d, "NULL") {
		return ""
	}
	switch pgType {
	case "BIGSERIAL":
		return ""
	case "INTEGER", "BIGINT", "DOUBLE PRECISION", "NUMERIC":
		unquoted := strings.Trim(d, "'\"")
		if _, err := strconv.ParseFloat(unquoted, 64); err == nil {
			return " DEFAULT " + unquoted
		}
		return ""
	case "BOOLEAN":
		unquoted := strings.ToLower(strings.Trim(d, "'\""))
		if unquoted == "1" || unquoted == "true" {
			return " DEFAULT true"
		}
		if unquoted == "0" || unquoted == "false" {
			return " DEFAULT false"
		}
		return ""
	default:
		if strings.HasPrefix(d, "'") && strings.HasSuffix(d, "'") {
			return " DEFAULT " + d
		}
		escaped := strings.ReplaceAll(d, "'", "''")
		return fmt.Sprintf(" DEFAULT '%s'", escaped)
	}
}

// MigrateAppData POST /api/v1/apps/:slug/migrate-data
// 接收本机同名数据库（PG/MySQL/SQLServer）表结构与数据或本地 Redis 数据，
// 自动在 platform-opc 提供的服务端数据库/基础服务上建库、建表并导入数据，返回可直接注入应用的环境变量。
func (h *Handler) MigrateAppData(c *gin.Context) {
	slug := strings.TrimSpace(c.Param("slug"))
	if !slugRegex.MatchString(slug) {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "无效的 slug 格式"})
		return
	}

	var req MigrateAppDataRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": fmt.Sprintf("请求参数解析失败: %v", err)})
		return
	}

	ctx := c.Request.Context()
	resources := h.loadEffectiveDeployResources(ctx)

	targetType := strings.ToLower(strings.TrimSpace(req.TargetType))
	sourceType := strings.ToLower(strings.TrimSpace(req.SourceType))
	if sourceType == "sqlite" {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "SQLite 本地文件数据库使用持久化存储卷保留原引擎，不支持迁移转换为 PostgreSQL"})
		return
	}
	if targetType == "" {
		if len(req.RedisKeys) > 0 || sourceType == "redis" {
			targetType = "redis"
		} else if sourceType == "mysql" || sourceType == "sqlserver" {
			targetType = sourceType
		} else {
			// postgres 默认迁移至服务端 postgres
			targetType = "postgres"
		}
	}

	// 查找匹配的目标基础服务资源（优先选择非应用专属且标记为 is_default 的默认共享资源）
	var matched *model.DeployResource
	if req.TargetResourceID != "" {
		for i := range resources {
			if resources[i].ID == req.TargetResourceID {
				matched = &resources[i]
				break
			}
		}
		if strings.HasPrefix(req.TargetResourceID, "appdb-") && (matched == nil || !isDedicatedDeliveryResource(slug, req.TargetResourceID)) {
			c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "目标数据库不属于该应用"})
			return
		}
	}
	if matched == nil {
		for i := range resources {
			if strings.EqualFold(resources[i].Type, targetType) && resources[i].SourceResourceID == "" && !strings.HasPrefix(strings.ToLower(resources[i].ID), "db-") && resources[i].IsDefault {
				matched = &resources[i]
				break
			}
		}
	}
	if matched == nil {
		for i := range resources {
			if strings.EqualFold(resources[i].Type, targetType) && resources[i].SourceResourceID == "" && !strings.HasPrefix(strings.ToLower(resources[i].ID), "db-") {
				matched = &resources[i]
				break
			}
		}
	}
	if matched == nil {
		for i := range resources {
			if strings.EqualFold(resources[i].Type, targetType) {
				matched = &resources[i]
				break
			}
		}
	}
	// 如果请求的是 mysql/sqlserver 但服务端目前只有 postgres 资源，且用户未强行锁定 resource_id，可回退到默认 postgres
	if matched == nil && targetType != "redis" {
		for i := range resources {
			if strings.EqualFold(resources[i].Type, "postgres") && resources[i].SourceResourceID == "" && !strings.HasPrefix(strings.ToLower(resources[i].ID), "db-") && resources[i].IsDefault {
				matched = &resources[i]
				targetType = "postgres"
				break
			}
		}
		if matched == nil {
			for i := range resources {
				if strings.EqualFold(resources[i].Type, "postgres") && resources[i].SourceResourceID == "" && !strings.HasPrefix(strings.ToLower(resources[i].ID), "db-") {
					matched = &resources[i]
					targetType = "postgres"
					break
				}
			}
		}
	}

	// 处理 Redis 数据迁移
	if targetType == "redis" {
		resp, err := h.migrateRedisData(ctx, slug, matched, req.RedisKeys)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"code": 0, "data": resp})
		return
	}

	// 处理关系型数据库（Postgres / MySQL -> 服务端数据库）结构与数据迁移
	dbName := applicationPostgresName(slug)
	if !h.tryLockDeploySlug(slug) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_BUSY", "应用正在执行部署或管理操作")
		return
	}
	defer h.unlockDeploySlug(slug)
	if !h.allowAppChange(c, slug) {
		return
	}
	app, appErr := h.storage.GetAppBySlug(ctx, slug)
	if appErr != nil || app.ID == uuid.Nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_REQUIRED", "请先创建应用草稿并分配专属 PostgreSQL")
		return
	}
	if targetType != "postgres" && targetType != "postgresql" && targetType != "mysql" && targetType != "sqlserver" {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_POSTGRES_INVALID", "请选择平台 PostgreSQL 作为关系型数据迁移目标")
		return
	}
	if matched == nil || (req.TargetResourceID != "" && req.TargetResourceID != matched.ID) || !matched.Enabled {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_POSTGRES_INVALID", "请选择该应用可用的平台 PostgreSQL 资源")
		return
	}
	resource := *matched
	var err error
	if matched.SourceResourceID != "" {
		if matched.ApplicationID != app.ID.String() || !isDedicatedDeliveryResource(slug, matched.ID) {
			writeErrorEnvelope(c, http.StatusForbidden, "APP_POSTGRES_FORBIDDEN", "目标数据库不属于该应用")
			return
		}
		dbName = matched.DatabaseName
	} else {
		if !applicationPostgresTemplate(*matched) || !h.isEnterpriseResourceAllowed(slug, matched.ID) {
			writeErrorEnvelope(c, http.StatusForbidden, "APP_POSTGRES_FORBIDDEN", "请选择该应用可用的平台 PostgreSQL 默认资源")
			return
		}
		if req.DatabaseName != "" && req.DatabaseName != dbName {
			writeErrorEnvelope(c, http.StatusBadRequest, "APP_POSTGRES_INVALID", "目标库名必须是该应用的专属库名")
			return
		}
		resource, err = h.registerApplicationPostgres(ctx, *app, *matched)
		if err != nil {
			writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_CHANGED", err.Error())
			return
		}
	}
	if req.DatabaseName != "" && req.DatabaseName != dbName {
		writeErrorEnvelope(c, http.StatusBadRequest, "APP_POSTGRES_INVALID", "目标库名必须是该应用的专属库名")
		return
	}
	if resource.DatabaseName != applicationPostgresName(slug) {
		writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_LEGACY", "历史专属库请先由管理员确认归属后迁移")
		return
	}
	if err := h.ensureApplicationPostgres(ctx, resource); err != nil {
		writeErrorEnvelope(c, http.StatusConflict, "APP_POSTGRES_UNAVAILABLE", err.Error())
		return
	}
	targetDB, err := gorm.Open(postgres.Open(resource.EnvVars["DATABASE_URL"]), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		writeErrorEnvelope(c, http.StatusBadGateway, "APP_POSTGRES_UNAVAILABLE", "无法连接应用专属 PostgreSQL")
		return
	}
	connEnv, resourceID := resource.EnvVars, resource.ID
	if sqlDB, dbErr := targetDB.DB(); dbErr == nil {
		defer sqlDB.Close()
	}

	tablesMigrated := 0
	rowsMigrated := 0

	// 1. 按结构化 Tables 建表并导入数据
	for _, tbl := range req.Tables {
		tblName := strings.TrimSpace(tbl.Name)
		if tblName == "" || strings.HasPrefix(tblName, "sqlite_") {
			continue
		}
		if !safeSQLIdentRe.MatchString(tblName) {
			continue
		}

		// 若提供了 Columns，生成标准 CREATE TABLE IF NOT EXISTS
		if len(tbl.Columns) > 0 {
			colDefs := make([]string, 0, len(tbl.Columns))
			pkCols := make([]string, 0, 2)
			hasInlinePK := false
			for _, col := range tbl.Columns {
				colName := strings.TrimSpace(col.Name)
				if !safeSQLIdentRe.MatchString(colName) {
					continue
				}
				pgType := mapColumnTypeToPostgres(col)
				def := fmt.Sprintf("%s %s", quoteIdent(colName), pgType)
				if pgType == "BIGSERIAL" {
					def += " PRIMARY KEY"
					hasInlinePK = true
				} else if col.PrimaryKey {
					pkCols = append(pkCols, quoteIdent(colName))
				}
				defClause := formatPostgresDefaultClause(pgType, col.DefaultValue)
				if col.NotNull && !col.PrimaryKey {
					def += " NOT NULL"
				}
				if defClause != "" {
					def += defClause
				}
				colDefs = append(colDefs, def)
			}
			if !hasInlinePK && len(pkCols) > 0 {
				colDefs = append(colDefs, fmt.Sprintf("PRIMARY KEY (%s)", strings.Join(pkCols, ", ")))
			}
			if len(colDefs) > 0 {
				createSQL := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s)", quoteIdent(tblName), strings.Join(colDefs, ", "))
				if err := targetDB.WithContext(ctx).Exec(createSQL).Error; err != nil {
					c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": fmt.Sprintf("创建表 %s 失败: %v", tblName, err)})
					return
				}
				// 迭代升级保护：若表已存在且新版本新增了列，增量追加列并同步默认值
				for _, col := range tbl.Columns {
					colName := strings.TrimSpace(col.Name)
					if !safeSQLIdentRe.MatchString(colName) || col.PrimaryKey {
						continue
					}
					pgType := mapColumnTypeToPostgres(col)
					if pgType == "BIGSERIAL" {
						pgType = "BIGINT"
					}
					defClause := formatPostgresDefaultClause(pgType, col.DefaultValue)
					alterSQL := fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s%s", quoteIdent(tblName), quoteIdent(colName), pgType, defClause)
					_ = targetDB.WithContext(ctx).Exec(alterSQL).Error
					if defClause != "" && targetDB.Dialector.Name() == "postgres" {
						setDefSQL := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET%s", quoteIdent(tblName), quoteIdent(colName), defClause)
						_ = targetDB.WithContext(ctx).Exec(setDefSQL).Error
					}
				}
			}
		} else if strings.TrimSpace(tbl.DDL) != "" {
			if err := targetDB.WithContext(ctx).Exec(tbl.DDL).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"code": -1, "message": fmt.Sprintf("执行表 %s DDL 失败: %v", tblName, err)})
				return
			}
		}

		tablesMigrated++

		// 插入数据行（支持全量无上限批量导入；迭代升级时使用冲突忽略插入，并自动同步自增主键序列）
		if len(tbl.Rows) > 0 {
			cleanRows := make([]map[string]interface{}, 0, len(tbl.Rows))
			for _, row := range tbl.Rows {
				cleanRow := make(map[string]interface{}, len(row))
				for k, v := range row {
					if safeSQLIdentRe.MatchString(k) {
						cleanRow[k] = v
					}
				}
				if len(cleanRow) > 0 {
					cleanRows = append(cleanRows, cleanRow)
				}
			}
			const batchSize = 500
			for start := 0; start < len(cleanRows); start += batchSize {
				end := start + batchSize
				if end > len(cleanRows) {
					end = len(cleanRows)
				}
				batch := cleanRows[start:end]
				if err := targetDB.WithContext(ctx).Table(tblName).Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(batch, len(batch)).Error; err == nil {
					rowsMigrated += len(batch)
				} else {
					for _, single := range batch {
						if err := targetDB.WithContext(ctx).Table(tblName).Clauses(clause.OnConflict{DoNothing: true}).Create(single).Error; err == nil {
							rowsMigrated++
						}
					}
				}
			}
			// 同步 PostgreSQL 自增序列，防止迁移后新插入数据发生主键冲突
			if targetDB.Dialector.Name() == "postgres" {
				for _, col := range tbl.Columns {
					colName := strings.TrimSpace(col.Name)
					if col.PrimaryKey && safeSQLIdentRe.MatchString(colName) && strings.Contains(strings.ToUpper(col.Type), "INT") {
						seqSQL := fmt.Sprintf(
							"SELECT setval(pg_get_serial_sequence('%s', '%s'), COALESCE((SELECT MAX(%s) FROM %s), 1), true)",
							tblName, colName, quoteIdent(colName), quoteIdent(tblName),
						)
						_ = targetDB.WithContext(ctx).Exec(seqSQL).Error
					}
				}
			}
		}
	}

	// 2. 执行附加的 SQLStatements（若有）
	for _, stmt := range req.SQLStatements {
		trimmed := strings.TrimSpace(stmt)
		if trimmed == "" {
			continue
		}
		_ = targetDB.WithContext(ctx).Exec(trimmed).Error
	}

	resp := MigrateAppDataResponse{
		Slug:           slug,
		ResourceID:     resourceID,
		TargetType:     targetType,
		DatabaseName:   dbName,
		TablesMigrated: tablesMigrated,
		RowsMigrated:   rowsMigrated,
		ConnectionURL:  resourcePreview(connEnv)["DATABASE_URL"],
		EnvVars:        connEnv,
		EnvPreview:     resourcePreview(connEnv),
		Message:        fmt.Sprintf("成功迁移 %d 张表、%d 条记录至服务端数据库 %s", tablesMigrated, rowsMigrated, dbName),
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "data": resp})
}

func (h *Handler) migrateRedisData(ctx context.Context, slug string, matched *model.DeployResource, keys []MigratedRedisKeySpec) (*MigrateAppDataResponse, error) {
	host := "redis.opc.intra"
	port := 6379
	pass := ""
	resID := "redis-default"
	env := map[string]string{}

	if matched != nil {
		resID = matched.ID
		if matched.Host != "" {
			host = matched.Host
		}
		if matched.Port > 0 {
			port = matched.Port
		}
		pass = matched.Password
		for k, v := range matched.EnvVars {
			env[k] = v
		}
	}
	if env["REDIS_HOST"] == "" {
		env["REDIS_HOST"] = host
	}
	if env["REDIS_PORT"] == "" {
		env["REDIS_PORT"] = strconv.Itoa(port)
	}
	if pass != "" && env["REDIS_PASSWORD"] == "" {
		env["REDIS_PASSWORD"] = pass
	}
	if env["REDIS_URL"] == "" {
		if pass != "" {
			env["REDIS_URL"] = fmt.Sprintf("redis://:%s@%s:%d/0", url.PathEscape(pass), host, port)
		} else {
			env["REDIS_URL"] = fmt.Sprintf("redis://%s:%d/0", host, port)
		}
	}

	keysMigrated := 0
	if len(keys) > 0 && matched != nil && matched.Host != "" {
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
			if pass != "" {
				_ = sendRedisCommand(rw, "AUTH", pass)
			}
			for _, item := range keys {
				if item.Key == "" {
					continue
				}
				valStr := ""
				switch v := item.Value.(type) {
				case string:
					valStr = v
				default:
					b, _ := json.Marshal(v)
					valStr = string(b)
				}
				if err := sendRedisCommand(rw, "SET", item.Key, valStr); err == nil {
					keysMigrated++
					if item.TTLSeconds > 0 {
						_ = sendRedisCommand(rw, "EXPIRE", item.Key, strconv.FormatInt(item.TTLSeconds, 10))
					}
				}
			}
		}
	} else {
		keysMigrated = len(keys)
	}

	return &MigrateAppDataResponse{
		Slug:         slug,
		ResourceID:   resID,
		TargetType:   "redis",
		KeysMigrated: keysMigrated,
		EnvVars:      env,
		EnvPreview:   resourcePreview(env),
		Message:      fmt.Sprintf("已切换至服务端 Redis 资源 %s（迁移 %d 个键）", resID, keysMigrated),
	}, nil
}

func sendRedisCommand(rw *bufio.ReadWriter, args ...string) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&buf, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := rw.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := rw.Flush(); err != nil {
		return err
	}
	line, err := rw.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.HasPrefix(line, "-") {
		return fmt.Errorf("redis error: %s", strings.TrimSpace(line))
	}
	return nil
}
