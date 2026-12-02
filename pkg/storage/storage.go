package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/crypto"
	"weknora-tokendance/pkg/model"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type Storage struct {
	db       *gorm.DB // WeKnora 库连接（既有兼容桥与映射表）
	stateDB  *gorm.DB // platform 自有状态库连接（迁移、审计、身份/授权/同步账本）
	deployDB *gorm.DB // deploy-opc 专属数据库连接（应用部署、基础资源、Dockerfile 模板）
}

func postgresDSN(cfg config.DatabaseConfig) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.DBName, cfg.SSLMode)
}

func NewStorage(cfg config.DatabaseConfig) (*Storage, error) {
	db, err := gorm.Open(postgres.Open(postgresDSN(cfg)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}

	// 自动创建 mapping 表与 deployed_apps 表
	if err := db.AutoMigrate(&model.WeComDeptTenantMapping{}, &model.DeployedApp{}); err != nil {
		return nil, fmt.Errorf("auto migrate tables: %w", err)
	}

	return &Storage{db: db}, nil
}

// NewDeployDB 打开并初始化 deploy-opc 专属数据库连接。
// 若目标库尚不存在，会先通过 adminCfg（主库或 postgres 库）自动执行 CREATE DATABASE。
func NewDeployDB(cfg config.DatabaseConfig, adminCfg config.DatabaseConfig) (*gorm.DB, error) {
	if cfg.DBName == "" {
		cfg.DBName = "deploy-opc"
	}
	if adminCfg.Host != "" && cfg.Host == adminCfg.Host {
		adminOpenCfg := adminCfg
		if adminOpenCfg.DBName == "" {
			adminOpenCfg.DBName = "postgres"
		}
		if adminDB, err := gorm.Open(postgres.Open(postgresDSN(adminOpenCfg)), &gorm.Config{
			Logger: logger.Default.LogMode(logger.Silent),
		}); err == nil {
			var exists int
			_ = adminDB.Raw("SELECT 1 FROM pg_database WHERE datname = ?", cfg.DBName).Scan(&exists).Error
			if exists == 0 {
				safeDBName := fmt.Sprintf(`"%s"`, cfg.DBName)
				_ = adminDB.Exec("CREATE DATABASE " + safeDBName).Error
			}
			if sqlDB, err := adminDB.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	}

	db, err := gorm.Open(postgres.Open(postgresDSN(cfg)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, fmt.Errorf("connect deploy postgres (%s): %w", cfg.DBName, err)
	}

	return db, nil
}

// NewStateDB 打开 platform 自有状态库连接（与 WeKnora 库分离、独立账号）。
// 不执行 AutoMigrate：表结构全部由 migrations/ 内嵌 SQL 经 RunMigrations 显式版本化建立。
func NewStateDB(cfg config.DatabaseConfig) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(postgresDSN(cfg)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Warn),
	})
	if err != nil {
		return nil, fmt.Errorf("connect state postgres: %w", err)
	}
	return db, nil
}

// WithStateDB 注入平台状态库连接并返回 s（主连接不变），便于启动时组装。
func (s *Storage) WithStateDB(stateDB *gorm.DB) *Storage {
	s.stateDB = stateDB
	return s
}

// WithDeployDB 注入 deploy-opc 专属数据库连接并返回 s。
func (s *Storage) WithDeployDB(deployDB *gorm.DB) *Storage {
	s.deployDB = deployDB
	return s
}

// NewStorageWithDB 使用现有的 gorm.DB 初始化 Storage 实例 (用于单元测试或自定义连接)
func NewStorageWithDB(db *gorm.DB) *Storage {
	return &Storage{db: db}
}

// NewStorageWithDBs 使用现有的主库/状态库 gorm.DB 初始化 Storage 实例 (用于单元测试)
func NewStorageWithDBs(db, stateDB *gorm.DB) *Storage {
	return &Storage{db: db, stateDB: stateDB}
}

// DB 返回底层 gorm.DB 实例
func (s *Storage) DB() *gorm.DB {
	return s.db
}

// StateDB 返回平台自有状态库连接（未配置时返回 nil）
func (s *Storage) StateDB() *gorm.DB {
	return s.stateDB
}

// DeployDB 返回 deploy-opc 专属数据库连接（未单独配置时回退至 s.db 以兼容内存单元测试）
func (s *Storage) DeployDB() *gorm.DB {
	if s.deployDB != nil {
		return s.deployDB
	}
	return s.db
}

// GetUserByEmailOrUsername 查找用户
func (s *Storage) GetUserByEmailOrUsername(ctx context.Context, email, username string) (*model.WeKnoraUser, error) {
	var user model.WeKnoraUser
	err := s.db.WithContext(ctx).
		Where("email = ? OR username = ?", email, username).
		First(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// GetFirstActiveAdminUser 查找首个可用管理员用户（用于系统向 knowledge-opc 签发技能同步 Token）
func (s *Storage) GetFirstActiveAdminUser(ctx context.Context) (*model.WeKnoraUser, error) {
	if s.db == nil {
		return nil, fmt.Errorf("main db not configured")
	}
	var user model.WeKnoraUser
	err := s.db.WithContext(ctx).
		Where("is_active = ?", true).
		Order("is_system_admin DESC, created_at ASC").
		First(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// UpsertUser 创建或更新用户
func (s *Storage) UpsertUser(ctx context.Context, user *model.WeKnoraUser) error {
	var existing model.WeKnoraUser
	err := s.db.WithContext(ctx).
		Where("email = ? OR username = ?", user.Email, user.Username).
		First(&existing).Error
	if err == nil {
		user.ID = existing.ID
		return s.db.WithContext(ctx).Model(&existing).Updates(map[string]interface{}{
			"username":   user.Username,
			"avatar":     user.Avatar,
			"is_active":  true,
			"updated_at": time.Now(),
		}).Error
	}
	return s.db.WithContext(ctx).Create(user).Error
}

// FindTenantByWeComDeptID 根据企微部门 ID 查租户映射
func (s *Storage) FindTenantByWeComDeptID(ctx context.Context, deptID int64) (*model.WeComDeptTenantMapping, error) {
	var mapping model.WeComDeptTenantMapping
	err := s.db.WithContext(ctx).Where("we_com_dept_id = ?", deptID).First(&mapping).Error
	if err != nil {
		return nil, err
	}
	return &mapping, nil
}

// FindTenantByDeptCode 根据统一账户中心部门编码查租户映射
func (s *Storage) FindTenantByDeptCode(ctx context.Context, deptCode string) (*model.WeComDeptTenantMapping, error) {
	var mapping model.WeComDeptTenantMapping
	err := s.db.WithContext(ctx).Where("department_code = ?", deptCode).First(&mapping).Error
	if err != nil {
		return nil, err
	}
	return &mapping, nil
}

// SaveDeptTenantMapping 保存部门与租户空间的映射 (Upsert 保证幂等)
func (s *Storage) SaveDeptTenantMapping(ctx context.Context, mapping *model.WeComDeptTenantMapping) error {
	var existing model.WeComDeptTenantMapping
	query := s.db.WithContext(ctx)
	if mapping.DepartmentCode != "" && mapping.WeComDeptID > 0 {
		query = query.Where("department_code = ? OR we_com_dept_id = ?", mapping.DepartmentCode, mapping.WeComDeptID)
	} else if mapping.DepartmentCode != "" {
		query = query.Where("department_code = ?", mapping.DepartmentCode)
	} else {
		query = query.Where("we_com_dept_id = ?", mapping.WeComDeptID)
	}

	err := query.First(&existing).Error
	if err == nil {
		mapping.ID = existing.ID
		return s.db.WithContext(ctx).Save(mapping).Error
	}
	return s.db.WithContext(ctx).Create(mapping).Error
}

// ListWeKnoraTenantNames 批量读取 WeKnora 空间显示名（WORK-RESOURCES-001
// DATA-101：列表 tenant_name 字段；best-effort，缺失/失败由调用方回退 ID）。
func (s *Storage) ListWeKnoraTenantNames(ctx context.Context, ids []uint64) (map[uint64]string, error) {
	out := make(map[uint64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []model.WeKnoraTenant
	if err := s.db.WithContext(ctx).
		Select("id", "name").
		Where("id IN ?", ids).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ID] = row.Name
	}
	return out, nil
}

// CreateTenantIfNotExists 创建空间
func (s *Storage) CreateTenantIfNotExists(ctx context.Context, tenant *model.WeKnoraTenant) error {
	var existing model.WeKnoraTenant
	err := s.db.WithContext(ctx).Where("id = ?", tenant.ID).First(&existing).Error
	if err == nil {
		return s.db.WithContext(ctx).Model(&existing).Updates(map[string]interface{}{
			"name":        tenant.Name,
			"description": tenant.Description,
			"updated_at":  time.Now(),
		}).Error
	}
	return s.db.WithContext(ctx).Create(tenant).Error
}

// EnsureTenantMembership 确保用户在指定空间中拥有成员身份
func (s *Storage) EnsureTenantMembership(ctx context.Context, userID string, tenantID uint64, role string) error {
	var member model.WeKnoraTenantMember
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND tenant_id = ?", userID, tenantID).
		First(&member).Error
	if err == nil {
		// 已存在成员，保持既有角色，不进行意外覆盖
		return nil
	}

	newMember := model.WeKnoraTenantMember{
		UserID:    userID,
		TenantID:  tenantID,
		Role:      role,
		Status:    "active",
		JoinedAt:  time.Now(),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	return s.db.WithContext(ctx).Create(&newMember).Error
}

// CreateAuthToken 记录颁发的 Token 到数据库（与 WeKnora 校验规则对齐）
func (s *Storage) CreateAuthToken(ctx context.Context, token *model.WeKnoraAuthToken) error {
	return s.db.WithContext(ctx).Create(token).Error
}

// GetTenantMembershipRole 返回用户在指定空间的成员角色（code-exchange 空间视图用）；
// 无成员关系或非 active 时返回空串。
func (s *Storage) GetTenantMembershipRole(ctx context.Context, userID string, tenantID uint64) (string, error) {
	if s.db == nil {
		return "", fmt.Errorf("main db not configured")
	}
	var member model.WeKnoraTenantMember
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND tenant_id = ? AND status = 'active'", userID, tenantID).
		First(&member).Error
	if err != nil {
		return "", nil // 无成员关系不视为错误：角色置空
	}
	return member.Role, nil
}

// GetModelsByTenantID 获取指定租户的所有有效模型
func (s *Storage) GetModelsByTenantID(ctx context.Context, tenantID uint64) ([]model.WeKnoraModel, error) {
	var list []model.WeKnoraModel
	err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND deleted_at IS NULL", tenantID).
		Find(&list).Error
	return list, err
}

type RootKnowledgeQAModel struct {
	ID                string
	Name              string
	DisplayName       string
	BaseURL           string
	APIKey            string
	ContextWindow     int
	MaxTokens         int
	SupportsVision    bool
	SupportsReasoning bool
	IsDefault         bool
}

func (s *Storage) ListRootKnowledgeQAModels(ctx context.Context, rootTenantID uint64, aesKey []byte) ([]RootKnowledgeQAModel, error) {
	if rootTenantID == 0 {
		return nil, nil
	}
	var rows []model.WeKnoraModel
	err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND type = ? AND status = ? AND deleted_at IS NULL", rootTenantID, "KnowledgeQA", "active").
		Order("is_default DESC, created_at ASC, id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("query root KnowledgeQA models: %w", err)
	}
	result := make([]RootKnowledgeQAModel, 0, len(rows))
	for _, m := range rows {
		var params map[string]interface{}
		if m.Parameters != "" {
			_ = json.Unmarshal([]byte(m.Parameters), &params)
		}
		baseURL, _ := params["base_url"].(string)
		apiKeyRaw, _ := params["api_key"].(string)
		if apiKeyRaw == "" {
			apiKeyRaw, _ = params["app_secret"].(string)
		}
		apiKey := apiKeyRaw
		if apiKeyRaw != "" && len(aesKey) > 0 {
			if decrypted, decErr := crypto.DecryptAESGCM(apiKeyRaw, aesKey); decErr == nil {
				apiKey = decrypted
			}
		}
		var ctxWin, maxTok int
		if v, ok := params["context_window"].(float64); ok {
			ctxWin = int(v)
		}
		if v, ok := params["max_tokens"].(float64); ok {
			maxTok = int(v)
		}
		supportsVision, _ := params["supports_vision"].(bool)
		supportsReasoning, _ := params["supports_reasoning"].(bool)
		result = append(result, RootKnowledgeQAModel{
			ID:                strings.TrimSpace(m.ID),
			Name:              strings.TrimSpace(m.Name),
			DisplayName:       strings.TrimSpace(m.DisplayName),
			BaseURL:           strings.TrimSpace(baseURL),
			APIKey:            strings.TrimSpace(apiKey),
			ContextWindow:     ctxWin,
			MaxTokens:         maxTok,
			SupportsVision:    supportsVision,
			SupportsReasoning: supportsReasoning,
			IsDefault:         m.IsDefault,
		})
	}
	return result, nil
}

// SyncTenantModelsFromParent 按类型和名称同步父空间模型，保留子空间已有模型的 ID 和绑定。
func (s *Storage) SyncTenantModelsFromParent(ctx context.Context, parentTenantID, targetTenantID uint64) error {
	if parentTenantID == 0 || targetTenantID == 0 || parentTenantID == targetTenantID {
		return nil
	}

	parentModels, err := s.GetModelsByTenantID(ctx, parentTenantID)
	if err != nil {
		return fmt.Errorf("fetch parent models: %w", err)
	}
	if len(parentModels) == 0 {
		return nil
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var targetModels []model.WeKnoraModel
		err := tx.Where("tenant_id = ?", targetTenantID).Find(&targetModels).Error
		if err != nil {
			return fmt.Errorf("fetch target models: %w", err)
		}

		// 按 Type + Name 建立索引
		targetModelMap := make(map[string]model.WeKnoraModel, len(targetModels))
		for _, m := range targetModels {
			key := fmt.Sprintf("%s:%s", m.Type, m.Name)
			targetModelMap[key] = m
		}

		now := time.Now()
		for _, pm := range parentModels {
			key := fmt.Sprintf("%s:%s", pm.Type, pm.Name)
			existing, exists := targetModelMap[key]
			if pm.IsDefault {
				// 旧模型仍可按 ID 使用，但同类型的默认选择应跟随父空间。
				if err := tx.Model(&model.WeKnoraModel{}).
					Where("tenant_id = ? AND type = ? AND is_default = ? AND id <> ?", targetTenantID, pm.Type, true, existing.ID).
					Update("is_default", false).Error; err != nil {
					return fmt.Errorf("clear previous target default for type %s: %w", pm.Type, err)
				}
			}
			if exists {
				// 更新既有模型配置，保持 Provider / parameters / key / 属性完全同步
				err := tx.Model(&model.WeKnoraModel{}).
					Where("id = ?", existing.ID).
					Updates(map[string]interface{}{
						"display_name": pm.DisplayName,
						"source":       pm.Source,
						"description":  pm.Description,
						"parameters":   pm.Parameters,
						"is_default":   pm.IsDefault,
						"is_builtin":   pm.IsBuiltin,
						"managed_by":   pm.ManagedBy,
						"status":       pm.Status,
						"updated_at":   now,
					}).Error
				if err != nil {
					return fmt.Errorf("update target model %s (%s): %w", pm.Name, pm.Type, err)
				}
			} else {
				// 新增模型
				newModel := model.WeKnoraModel{
					ID:          uuid.New().String(),
					TenantID:    targetTenantID,
					Name:        pm.Name,
					DisplayName: pm.DisplayName,
					Type:        pm.Type,
					Source:      pm.Source,
					Description: pm.Description,
					Parameters:  pm.Parameters,
					IsDefault:   pm.IsDefault,
					IsBuiltin:   pm.IsBuiltin,
					ManagedBy:   pm.ManagedBy,
					Status:      pm.Status,
					CreatedAt:   now,
					UpdatedAt:   now,
				}
				if err := tx.Create(&newModel).Error; err != nil {
					return fmt.Errorf("create target model %s (%s): %w", pm.Name, pm.Type, err)
				}
			}
		}

		return nil
	})
}

// ListKnowledgeBasesByTenants 根据租户列表批量获取有效知识库（单条 SQL 批量查询，避免循环 HTTP 往返）
func (s *Storage) ListKnowledgeBasesByTenants(ctx context.Context, tenantIDs []uint64, query string) ([]model.WeKnoraKnowledgeBase, error) {
	if s.db == nil || len(tenantIDs) == 0 {
		return []model.WeKnoraKnowledgeBase{}, nil
	}
	db := s.db.WithContext(ctx).
		Where("tenant_id IN ? AND is_temporary = false", tenantIDs)
	if query != "" {
		db = db.Where("name LIKE ? OR description LIKE ?", "%"+query+"%", "%"+query+"%")
	}
	var list []model.WeKnoraKnowledgeBase
	err := db.Order("tenant_id ASC, name ASC").Find(&list).Error
	return list, err
}

// ListMCPServicesByTenant 获取指定租户及全局内置的有效 MCP 工具列表
func (s *Storage) ListMCPServicesByTenant(ctx context.Context, tenantID uint64) ([]model.WeKnoraMCPService, error) {
	if s.db == nil {
		return []model.WeKnoraMCPService{}, nil
	}
	var list []model.WeKnoraMCPService
	err := s.db.WithContext(ctx).
		Where("(tenant_id = ? OR is_builtin = true) AND enabled = true", tenantID).
		Order("is_builtin DESC, name ASC").
		Find(&list).Error
	return list, err
}

// GetMCPServiceByID 获取指定租户或内置的 MCP 服务配置
func (s *Storage) GetMCPServiceByID(ctx context.Context, tenantID uint64, serviceID string) (*model.WeKnoraMCPService, error) {
	if s.db == nil {
		return nil, fmt.Errorf("main db not configured")
	}
	var svc model.WeKnoraMCPService
	err := s.db.WithContext(ctx).
		Where("(tenant_id = ? OR is_builtin = true) AND id = ?", tenantID, serviceID).
		First(&svc).Error
	if err != nil {
		return nil, err
	}
	return &svc, nil
}

// GetMCPMetadataByService 获取指定租户及服务的工具元数据
func (s *Storage) GetMCPMetadataByService(ctx context.Context, tenantID uint64, serviceID string) (*model.WeKnoraMCPMetadata, error) {
	if s.db == nil {
		return nil, fmt.Errorf("main db not configured")
	}
	var meta model.WeKnoraMCPMetadata
	err := s.db.WithContext(ctx).
		Where("(tenant_id = ? OR tenant_id = 0) AND service_id = ?", tenantID, serviceID).
		Order("tenant_id DESC").
		First(&meta).Error
	if err != nil {
		return nil, err
	}
	return &meta, nil
}

// GetModelByTypeAndTenant 获取租户下指定类型的有效模型配置（支持解密 APIKey）
func (s *Storage) GetModelByTypeAndTenant(ctx context.Context, tenantID uint64, modelType string, aesKey []byte) (*model.WeKnoraModel, map[string]interface{}, error) {
	if s.db == nil {
		return nil, nil, fmt.Errorf("main db not configured")
	}
	var m model.WeKnoraModel
	err := s.db.WithContext(ctx).
		Where("(tenant_id = ? OR tenant_id = 0) AND type = ? AND status = 'active'", tenantID, modelType).
		Order("is_default DESC, tenant_id DESC").
		First(&m).Error
	if err != nil {
		return nil, nil, err
	}
	var params map[string]interface{}
	if err := json.Unmarshal([]byte(m.Parameters), &params); err != nil {
		params = make(map[string]interface{})
	}
	// 解密 APIKey / Secret
	if apiKeyRaw, ok := params["api_key"].(string); ok && apiKeyRaw != "" && len(aesKey) == 32 {
		if dec, err := crypto.DecryptAESGCM(apiKeyRaw, aesKey); err == nil {
			params["api_key"] = dec
		}
	}
	return &m, params, nil
}

// ChunkWithKnowledge 包含切片及其父级知识库与文档元信息
type ChunkWithKnowledge struct {
	Chunk             model.WeKnoraChunk
	KnowledgeTitle    string
	KnowledgeBaseName string
}

// SearchChunks 根据空间、知识库、文档 ID 以及查询文本，从数据库检索匹配的文本切片
func (s *Storage) SearchChunks(ctx context.Context, tenantID uint64, kbID string, knowledgeIDs []string, query string, limit int) ([]ChunkWithKnowledge, error) {
	if s.db == nil {
		return nil, fmt.Errorf("main db not configured")
	}
	if limit <= 0 {
		limit = 10
	}
	type chunkQueryResult struct {
		ID                string
		TenantID          uint64
		KnowledgeID       string
		KnowledgeBaseID   string
		Content           string
		ChunkIndex        int
		IsEnabled         bool
		StartAt           int
		EndAt             int
		KnowledgeTitle    string
		KnowledgeBaseName string
	}
	var results []chunkQueryResult
	db := s.db.WithContext(ctx).Table("chunks").
		Select("chunks.id, chunks.tenant_id, chunks.knowledge_id, chunks.knowledge_base_id, chunks.content, chunks.chunk_index, chunks.is_enabled, chunks.start_at, chunks.end_at, knowledges.title as knowledge_title, knowledge_bases.name as knowledge_base_name").
		Joins("LEFT JOIN knowledges ON chunks.knowledge_id = knowledges.id AND knowledges.deleted_at IS NULL").
		Joins("LEFT JOIN knowledge_bases ON chunks.knowledge_base_id = knowledge_bases.id AND knowledge_bases.deleted_at IS NULL").
		Where("chunks.tenant_id = ? AND chunks.is_enabled = true AND chunks.deleted_at IS NULL", tenantID)

	if kbID != "" {
		db = db.Where("chunks.knowledge_base_id = ?", kbID)
	}
	if len(knowledgeIDs) > 0 {
		db = db.Where("chunks.knowledge_id IN ?", knowledgeIDs)
	}
	if query != "" {
		qPattern := "%" + query + "%"
		db = db.Where("(chunks.content LIKE ? OR knowledges.title LIKE ?)", qPattern, qPattern)
	}

	if err := db.Limit(limit).Find(&results).Error; err != nil {
		return nil, err
	}

	out := make([]ChunkWithKnowledge, 0, len(results))
	for _, r := range results {
		out = append(out, ChunkWithKnowledge{
			Chunk: model.WeKnoraChunk{
				ID:              r.ID,
				TenantID:        r.TenantID,
				KnowledgeID:     r.KnowledgeID,
				KnowledgeBaseID: r.KnowledgeBaseID,
				Content:         r.Content,
				ChunkIndex:      r.ChunkIndex,
				IsEnabled:       r.IsEnabled,
				StartAt:         r.StartAt,
				EndAt:           r.EndAt,
			},
			KnowledgeTitle:    r.KnowledgeTitle,
			KnowledgeBaseName: r.KnowledgeBaseName,
		})
	}
	return out, nil
}
