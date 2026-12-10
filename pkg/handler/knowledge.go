// TASK-P07（INT-120，REQ-004，ADR-006）：platform 知识适配接口组 /integration/v1/knowledge/*。
//
// 认证：Bearer 平台 access token（INT-101 会话体系），经 resolveAccessSession
// 校验会话未撤销/未过期且身份关联存在。服务端重授权：tenant 必须在该用户
// active entitlements 内（authz.RequireEntitlement，桥内强制执行）；KB/文档
// ID 仅作请求参数、不作授权依据。桥不可用/上游超时（15s）→ 502
// UPSTREAM_UNAVAILABLE，绝不降级共享 endpoint token。
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/ai"
	"weknora-tokendance/pkg/authz"
	"weknora-tokendance/pkg/kbridge"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/storage"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// 本接口组错误码（BND-180 枚举扩展）。
const (
	errCodeSpaceForbidden      = "SPACE_FORBIDDEN"
	errCodeSubjectNotProv      = "SUBJECT_NOT_PROVISIONED"
	errCodeUpstreamUnavailable = "UPSTREAM_UNAVAILABLE"
	errCodeSkillHashMismatch   = "SKILL_HASH_MISMATCH"
	errCodeSystemAdminAccount  = "SYSTEM_ADMIN_ACCOUNT_UNSUPPORTED"
	systemAdminAccountMessage  = "This system administrator account cannot access OPC workspace resources. Sign in with a workspace member account."
)

// bridgeTokenTTL 单次知识操作的上游 token 寿命（P09：≤120s）。
const bridgeTokenTTL = 60 * time.Second

// KnowledgeHandler /integration/v1/knowledge 处理器。
type KnowledgeHandler struct {
	cfg       *config.Config
	storage   *storage.Storage
	bridge    *kbridge.Bridge
	upstream  *knowledgeUpstream
	searchSvc *ai.SearchService
}

// NewKnowledgeHandler 组装知识适配处理器；bridge 为 P09 兼容桥。
func NewKnowledgeHandler(cfg *config.Config, s *storage.Storage, bridge *kbridge.Bridge) *KnowledgeHandler {
	var searchSvc *ai.SearchService
	if s != nil && cfg != nil {
		searchSvc = ai.NewSearchService(s, cfg.GetAESKey())
	}
	return &KnowledgeHandler{
		cfg:       cfg,
		storage:   s,
		bridge:    bridge,
		upstream:  newKnowledgeUpstream(cfg.WeKnora.BaseURL),
		searchSvc: searchSvc,
	}
}

// ---------- 会话与桥助手（KnowledgeHandler 与 ResourcesHandler 共用） ----------

// accessSession 已校验的平台会话身份。
type accessSession struct {
	claims  jwt.MapClaims
	session *model.Session
	link    *model.IdentityLink
}

// resolveAccessSession 解析并校验 Bearer 平台 access token：
// JWT 验签（type=access）→ 会话行（未撤销、未过期、主体绑定一致）→ 身份关联。
func resolveAccessSession(cfg *config.Config, s *storage.Storage, c *gin.Context) (*accessSession, bool) {
	ctx := c.Request.Context()
	deny := func(status int, code, message string) {
		writeErrorEnvelope(c, status, code, message)
	}
	raw := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
	if raw == "" {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "missing bearer token")
		return nil, false
	}
	claims, err := parseWorkAccessJWT(cfg, raw)
	if err != nil || claims["type"] != "access" {
		if sess, handled := resolveCodeUserSession(ctx, cfg, s, raw, deny); handled {
			return sess, sess != nil
		}
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "invalid bearer token")
		return nil, false
	}
	sid, _ := claims["sid"].(string)
	sub, _ := claims["sub"].(string)
	if sid == "" || sub == "" {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "access token missing sid/sub")
		return nil, false
	}
	session, err := s.GetSession(ctx, sid)
	if err != nil || session.IdentityLinkID != sub {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "session not found")
		return nil, false
	}
	if session.RevokedAt != nil || !time.Now().Before(session.ExpiresAt) {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "session revoked or expired")
		return nil, false
	}
	link, err := s.GetIdentityLink(ctx, sub)
	if err != nil {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "identity link missing")
		return nil, false
	}
	if link.Status != "active" {
		deny(http.StatusForbidden, errCodeSubjectNotProv, "subject identity is disabled")
		return nil, false
	}
	return &accessSession{claims: claims, session: session, link: link}, true
}

func resolveWorkJWTSecret(cfg *config.Config) string {
	if s := strings.TrimSpace(os.Getenv("WORK_JWT_SECRET")); s != "" {
		return s
	}
	return resolveCodeJWTSecret(cfg)
}

func parseJWTWithSecret(raw, secret string) (jwt.MapClaims, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("jwt secret is empty")
	}
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !token.Valid {
		return nil, errors.New("invalid jwt token")
	}
	return claims, nil
}

func parseWorkAccessJWT(cfg *config.Config, raw string) (jwt.MapClaims, error) {
	workSecret := resolveWorkJWTSecret(cfg)
	if claims, err := parseJWTWithSecret(raw, workSecret); err == nil {
		return claims, nil
	}
	if cfg != nil && cfg.Auth.Key != "" && cfg.Auth.Key != workSecret {
		return parseJWTWithSecret(raw, cfg.Auth.Key)
	}
	return nil, errors.New("invalid access token")
}

func resolveCodeJWTSecret(cfg *config.Config) string {
	for _, key := range []string{"CODE_JWT_SECRET", "JWT_SECRET", "WEKNORA_JWT_SECRET"} {
		if s := strings.TrimSpace(os.Getenv(key)); s != "" {
			return s
		}
	}
	if cfg != nil && strings.TrimSpace(cfg.WeKnora.JWTSecret) != "" {
		return strings.TrimSpace(cfg.WeKnora.JWTSecret)
	}
	return "dfb4baad1fe70dcf3b18a79739a50341ae6aa040ce1a8663ce7a7ac61c170f79"
}

// resolveCodeUserSession 兼容 CodeOPC 直签用户 JWT（Plan A）：
// 用 CODE_JWT_SECRET 验签后按 email/name 匹配 WeKnora 用户并查找 active IdentityLink。
func resolveCodeUserSession(ctx context.Context, cfg *config.Config, s *storage.Storage, raw string, deny func(int, string, string)) (*accessSession, bool) {
	codeClaims := jwt.MapClaims{}
	codeSecret := resolveCodeJWTSecret(cfg)
	tok, err := jwt.ParseWithClaims(raw, codeClaims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return []byte(codeSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !tok.Valid {
		return nil, false
	}
	if typ, _ := codeClaims["type"].(string); typ != "" {
		return nil, false
	}
	email, _ := codeClaims["email"].(string)
	name, _ := codeClaims["name"].(string)
	if strings.TrimSpace(email) == "" && strings.TrimSpace(name) == "" {
		return nil, false
	}
	user, err := s.GetUserByEmailOrUsername(ctx, strings.TrimSpace(email), strings.TrimSpace(name))
	if err != nil || user == nil {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "user not found for code token")
		return nil, true
	}
	links, err := s.ListIdentityLinksByKnowledgeUser(ctx, user.ID)
	if err != nil || len(links) == 0 {
		deny(http.StatusUnauthorized, errCodeSessionRevoked, "identity link missing")
		return nil, true
	}
	for i := range links {
		if links[i].Status == "active" {
			return &accessSession{claims: codeClaims, link: &links[i]}, true
		}
	}
	deny(http.StatusForbidden, errCodeSubjectNotProv, "subject identity is disabled")
	return nil, true
}

// entitledTenants 返回主体 active entitlements 的去重租户集（升序，确定性输出）。
func entitledTenants(ctx context.Context, s *storage.Storage, link *model.IdentityLink) ([]string, error) {
	ents, err := authz.EffectiveSpaceEntitlements(ctx, s, link)
	if errors.Is(err, authz.ErrIdentityDisabled) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(ents))
	for _, e := range ents {
		if e.TenantID != "" {
			set[e.TenantID] = struct{}{}
		}
	}
	tenants := make([]string, 0, len(set))
	for t := range set {
		tenants = append(tenants, t)
	}
	sort.Strings(tenants)
	return tenants, nil
}

// issueBridgeToken 经桥获取/签发指定租户的上游 token（ttl ∈ (0,120s]）；拒绝时已写错误信封，
// ok=false。内部优先复用有效 Token，并由上游 HTTP 客户端通过 X-Tenant-ID 切换空间。
func issueBridgeToken(c *gin.Context, bridge *kbridge.Bridge, link *model.IdentityLink, tenantID string, ttl time.Duration) (string, bool) {
	token, err := bridge.GetOrIssueUpstreamToken(c.Request.Context(), link.ID, tenantID, ttl)
	if err == nil {
		return token, true
	}
	switch {
	case errors.Is(err, kbridge.ErrIdentityDisabled):
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSubjectNotProv, "subject identity is disabled")
	case errors.Is(err, kbridge.ErrEntitlementMissing):
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
	case errors.Is(err, kbridge.ErrAdminTokenRefused):
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSystemAdminAccount, systemAdminAccountMessage)
	default:
		log.Printf("[Knowledge] bridge token issue failed (link=%s, tenant=%s): %v", link.ID, tenantID, err)
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "bridge token issue failed")
	}
	return "", false
}

// denyUpstream 把上游错误映射为平台错误信封：
// 传输层 → 502 UPSTREAM_UNAVAILABLE；已知业务 code 透传；403 → SPACE_FORBIDDEN；
// 其余 404 → 404（DATA-105：资源不可见与不存在对外统一 404 语义由调用方决定）。
func denyUpstream(c *gin.Context, err error) {
	var uerr *upstreamError
	var network *knowledgeNetworkFailure
	switch {
	case errors.As(err, &network):
		denyKnowledgeNetworkFailure(c, network)
	case errors.Is(err, errUpstreamUnavailable):
		writeErrorEnvelope(c, http.StatusBadGateway, errCodeUpstreamUnavailable, "knowledge upstream unavailable")
	case errors.As(err, &uerr):
		switch uerr.Code {
		case errCodeUpstreamAuth:
			writeKnowledgeUpstreamFailure(c, uerr.Status, uerr.Code, uerr.Message, nil)
		case errCodeScopeMismatch, errCodeSpaceForbidden, errCodeSkillHashMismatch,
			errCodeSkillVersionChanged, errCodeArchiveNotReady,
			errCodeResourceNotAccessible:
			writeErrorEnvelope(c, uerr.Status, uerr.Code, uerr.Message)
		default:
			if uerr.Status == http.StatusForbidden {
				writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, uerr.Message)
			} else if uerr.Status == http.StatusNotFound {
				writeErrorEnvelope(c, http.StatusNotFound, errCodeInvalidRequest, "upstream resource not found")
			} else {
				writeErrorEnvelope(c, http.StatusBadGateway, errCodeUpstreamUnavailable, "knowledge upstream error")
			}
		}
	default:
		log.Printf("[Knowledge] unexpected upstream error: %v", err)
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "unexpected upstream error")
	}
}

// writeErrorEnvelope 统一错误信封 {error:{code,message,request_id}}。
func writeErrorEnvelope(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{
		"code":       code,
		"message":    message,
		"request_id": integrationRequestID(c),
	}})
}

// auditEvent 写审计（best-effort，失败只记日志）。
func auditEvent(ctx context.Context, s *storage.Storage, actor, action, target, requestID string, detail map[string]interface{}) {
	if s == nil {
		return
	}
	after, _ := json.Marshal(detail)
	event := &model.AuditEvent{
		Actor:     actor,
		Action:    action,
		Target:    target,
		After:     string(after),
		RequestID: requestID,
	}
	if err := s.InsertAuditEvent(ctx, event); err != nil {
		log.Printf("[Knowledge] failed to write audit %s: %v", action, err)
	}
}

// ---------- INT-120a POST /integration/v1/knowledge/search ----------

type knowledgeSearchRequest struct {
	TenantID        string   `json:"tenant_id"`
	Space           string   `json:"space"`
	AllSpaces       bool     `json:"all_spaces,omitempty"`
	KnowledgeBaseID string   `json:"knowledge_base_id"`
	Query           string   `json:"query"`
	MatchCount      int      `json:"match_count,omitempty"`
	IncludeShared   bool     `json:"include_shared,omitempty"`
	KnowledgeIDs    []string `json:"knowledge_ids,omitempty"`
}

type searchHit struct {
	KnowledgeID       string      `json:"knowledge_id"`
	ChunkID           string      `json:"chunk_id"`
	Title             string      `json:"title"`
	Locator           *hitLocator `json:"locator,omitempty"`
	SourceTenant      string      `json:"source_tenant"`
	SourceTenantName  string      `json:"source_tenant_name,omitempty"`
	TenantID          string      `json:"tenant_id,omitempty"`
	TenantName        string      `json:"tenant_name,omitempty"`
	KnowledgeBaseID   string      `json:"knowledge_base_id,omitempty"`
	KnowledgeBaseName string      `json:"knowledge_base_name,omitempty"`
	Content           string      `json:"content,omitempty"`
	Score             float64     `json:"score,omitempty"`
}

type hitLocator struct {
	StartAt    int `json:"start_at"`
	EndAt      int `json:"end_at"`
	ChunkIndex int `json:"chunk_index"`
	Seq        int `json:"seq"`
}

// Search 指定空间内混合检索：会话主体 → 桥取上游 token（内含 entitlement 校验）
// → knowledge hybrid-search → 规范化响应。
func (h *KnowledgeHandler) Search(c *gin.Context) {
	sess, ok := resolveAccessSession(h.cfg, h.storage, c)
	if !ok {
		return
	}
	var req knowledgeSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "invalid JSON body: "+err.Error())
		return
	}
	h.searchWithLink(c, sess.link, req)
}

type taskKnowledgeSearchRequest struct {
	Subject string `json:"subject"`
	knowledgeSearchRequest
}

// SearchTask 供服务间（RequireServiceToken）代表任务执行主体检索指定知识库。
func (h *KnowledgeHandler) SearchTask(c *gin.Context) {
	var req taskKnowledgeSearchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.Subject = strings.TrimSpace(req.Subject)
	if req.Subject == "" {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "subject is required")
		return
	}
	links, err := h.storage.ListIdentityLinksByImmutableSubject(c.Request.Context(), req.Subject)
	if err != nil {
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "list identity links failed")
		return
	}
	var link *model.IdentityLink
	for i := range links {
		if links[i].Status == "active" && links[i].KnowledgeUserID != "" {
			link = &links[i]
			break
		}
	}
	if link == nil {
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSubjectNotProv, "subject identity link is not active")
		return
	}
	h.searchWithLink(c, link, req.knowledgeSearchRequest)
}

func (h *KnowledgeHandler) searchWithLink(c *gin.Context, link *model.IdentityLink, req knowledgeSearchRequest) {
	defaultLimit := 10
	if req.MatchCount > 0 {
		defaultLimit = req.MatchCount
	}

	if req.AllSpaces && strings.TrimSpace(req.Query) != "" && req.KnowledgeBaseID == "" {
		h.searchAllSpaces(c, link, req, defaultLimit)
		return
	}
	ctx, cancel := knowledgeRetryContext(c.Request.Context())
	defer cancel()

	tenant := req.TenantID
	if tenant == "" {
		tenant = req.Space
	}
	if tenant == "" || strings.TrimSpace(req.Query) == "" {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "tenant_id and query are required")
		return
	}

	// 针对直连引擎：前置租户权限校验，优先通过本地数据库 + 关键词 + 动态 Rerank 闭环检索
	tenants, err := entitledTenants(ctx, h.storage, link)
	if err == nil {
		allowed := false
		for _, t := range tenants {
			if t == tenant {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
			return
		}

		if h.searchSvc != nil && !req.IncludeShared {
			if tenantNumeric, err := strconv.ParseUint(tenant, 10, 64); err == nil {
				hits, err := h.searchSvc.Search(ctx, tenantNumeric, req.KnowledgeBaseID, req.KnowledgeIDs, req.Query, defaultLimit)
				if err == nil && len(hits) > 0 {
					results := make([]searchHit, 0, len(hits))
					for _, h := range hits {
						results = append(results, searchHit{
							KnowledgeID:       h.KnowledgeID,
							ChunkID:           h.ChunkID,
							Title:             h.Title,
							Locator:           &hitLocator{StartAt: h.StartAt, EndAt: h.EndAt, ChunkIndex: h.ChunkIndex, Seq: 0},
							SourceTenant:      tenant,
							KnowledgeBaseID:   h.KnowledgeBaseID,
							KnowledgeBaseName: h.KnowledgeBaseName,
							Content:           h.Content,
							Score:             h.Score,
						})
					}
					auditEvent(ctx, h.storage, link.ImmutableSubject, "integration.knowledge.search.direct", "POST "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
						"result":            "direct",
						"tenant_id":         tenant,
						"knowledge_base_id": req.KnowledgeBaseID,
						"hits":              len(results),
						"query":             req.Query,
					})
					c.JSON(http.StatusOK, gin.H{
						"results":           results,
						"source_tenant":     tenant,
						"knowledge_base_id": req.KnowledgeBaseID,
					})
					return
				}
			}
		}
	}

	token, ok := issueBridgeToken(c, h.bridge, link, tenant, bridgeTokenTTL)
	if !ok {
		return
	}
	upstreamBody := map[string]interface{}{"query_text": req.Query}
	if req.MatchCount > 0 {
		upstreamBody["match_count"] = req.MatchCount
	}
	if len(req.KnowledgeIDs) > 0 {
		upstreamBody["knowledge_ids"] = req.KnowledgeIDs
	}

	// knowledge_base_id 缺省时按"租户内全部可见知识库"检索：上游列表
	// （桥 token 已绑定租户，Viewer 级）→ 逐库 hybrid-search → 按 score
	// 合并。租户内单库时行为与显式指定一致；多库时一次回答覆盖全租户。
	type kbHit struct {
		kb  upstreamKB
		hit upstreamSearchHit
	}
	merged := make([]kbHit, 0, defaultLimit)
	searchKBs := []upstreamKB{{ID: req.KnowledgeBaseID}}
	if req.IncludeShared {
		kbs, err := h.upstream.listAccessibleKnowledgeBases(ctx, token, tenant)
		if err != nil {
			denyUpstream(c, err)
			return
		}
		searchKBs = kbs
		if req.KnowledgeBaseID != "" {
			searchKBs = nil
			for _, kb := range kbs {
				if kb.ID == req.KnowledgeBaseID {
					searchKBs = []upstreamKB{kb}
					break
				}
			}
			if len(searchKBs) == 0 {
				writeErrorEnvelope(c, http.StatusNotFound, errCodeResourceNotAccessible, "knowledge base is not accessible")
				return
			}
		}
	} else if req.KnowledgeBaseID == "" {
		kbs, lerr := h.upstream.listKnowledgeBases(ctx, token, tenant)
		if lerr != nil {
			denyUpstream(c, lerr)
			return
		}
		if len(kbs) == 0 {
			writeErrorEnvelope(c, http.StatusNotFound, errCodeInvalidRequest, "tenant has no knowledge base")
			return
		}
		searchKBs = kbs
	}
	for _, kb := range searchKBs {
		if kb.ID == "" {
			continue
		}
		hits, err := h.upstream.hybridSearch(ctx, token, tenant, kb.ID, upstreamBody)
		if err != nil {
			denyUpstream(c, err)
			return
		}
		for _, hit := range hits {
			merged = append(merged, kbHit{kb: kb, hit: hit})
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].hit.Score > merged[j].hit.Score
	})
	if len(merged) > defaultLimit {
		merged = merged[:defaultLimit]
	}

	results := make([]searchHit, 0, len(merged))
	kbNames := make([]string, 0, len(searchKBs))
	for _, kb := range searchKBs {
		if kb.ID != "" {
			kbNames = append(kbNames, kb.ID)
		}
	}
	for _, m := range merged {
		source := tenant
		var accessTenant string
		if req.IncludeShared {
			source = m.kb.SourceTenant
			accessTenant = tenant
		}
		results = append(results, searchHit{
			KnowledgeID:       m.hit.KnowledgeID,
			ChunkID:           m.hit.ID,
			Title:             m.hit.KnowledgeTitle,
			Locator:           &hitLocator{StartAt: m.hit.StartAt, EndAt: m.hit.EndAt, ChunkIndex: m.hit.ChunkIndex, Seq: m.hit.Seq},
			SourceTenant:      source,
			TenantID:          accessTenant,
			KnowledgeBaseID:   m.kb.ID,
			KnowledgeBaseName: m.kb.Name,
			Content:           m.hit.Content,
			Score:             m.hit.Score,
		})
	}

	auditEvent(ctx, h.storage, link.ImmutableSubject, "integration.knowledge.search", "POST "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
		"result":            "allowed",
		"tenant_id":         tenant,
		"knowledge_base_id": req.KnowledgeBaseID,
		"knowledge_bases":   len(searchKBs),
		"hits":              len(results),
	})

	response := gin.H{"results": results, "knowledge_base_id": req.KnowledgeBaseID}
	if req.IncludeShared {
		response["tenant_id"] = tenant
	} else {
		response["source_tenant"] = tenant
	}
	c.JSON(http.StatusOK, response)
}

func (h *KnowledgeHandler) tenantDisplayName(ctx context.Context, tenantID string) string {
	numeric, err := strconv.ParseUint(tenantID, 10, 64)
	if err != nil {
		return tenantID
	}
	names, err := h.storage.ListWeKnoraTenantNames(ctx, []uint64{numeric})
	if err != nil {
		return tenantID
	}
	if name := names[numeric]; name != "" {
		return name
	}
	return tenantID
}

var (
	allSpacesSearchConcurrency = 6
	allSpacesPerKBTimeout      = 4 * time.Second
)

func (h *KnowledgeHandler) searchAllSpaces(c *gin.Context, link *model.IdentityLink, req knowledgeSearchRequest, defaultLimit int) {
	ctx, cancel := knowledgeRetryContext(c.Request.Context())
	defer cancel()
	tenants, err := entitledTenants(ctx, h.storage, link)
	if err != nil {
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "list entitlements failed")
		return
	}
	if len(tenants) == 0 {
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "subject has no active entitlement")
		return
	}

	type kbTarget struct {
		accessTenant string
		sourceTenant string
		token        string
		kb           upstreamKB
		rank         int
	}
	deduped := make(map[string]kbTarget)
	order := make([]string, 0)
	failures := make([]tenantFailure, 0)

	for _, tenant := range tenants {
		token, terr := h.bridge.GetOrIssueUpstreamToken(ctx, link.ID, tenant, bridgeTokenTTL)
		if terr != nil {
			if errors.Is(terr, kbridge.ErrAdminTokenRefused) {
				writeErrorEnvelope(c, http.StatusForbidden, errCodeSystemAdminAccount, systemAdminAccountMessage)
				return
			}
			failures = append(failures, tenantFailure{TenantID: tenant, Code: bridgeFailureCode(terr)})
			continue
		}
		var kbs []upstreamKB
		var lerr error
		if req.IncludeShared {
			kbs, lerr = h.upstream.listAccessibleKnowledgeBases(ctx, token, tenant)
		} else {
			kbs, lerr = h.upstream.listKnowledgeBases(ctx, token, tenant)
		}
		if lerr != nil {
			if terminalKnowledgeUpstreamFailure(lerr) {
				denyUpstream(c, lerr)
				return
			}
			var uerr *upstreamError
			code := errCodeUpstreamUnavailable
			if errors.As(lerr, &uerr) {
				code = uerr.Code
			}
			failures = append(failures, tenantFailure{TenantID: tenant, Code: code})
			continue
		}
		for _, kb := range kbs {
			if kb.ID == "" {
				continue
			}
			source := kb.SourceTenant
			if source == "" {
				source = tenant
			}
			key := source + "\x00" + kb.ID
			rank := resourceAccessRank(tenant, source, kb.Permission)
			if existing, ok := deduped[key]; ok {
				if rank > existing.rank || (rank == existing.rank && tenant < existing.accessTenant) {
					deduped[key] = kbTarget{accessTenant: tenant, sourceTenant: source, token: token, kb: kb, rank: rank}
				}
				continue
			}
			order = append(order, key)
			deduped[key] = kbTarget{accessTenant: tenant, sourceTenant: source, token: token, kb: kb, rank: rank}
		}
	}

	if len(failures) == len(tenants) {
		writeErrorEnvelope(c, http.StatusBadGateway, errCodeUpstreamUnavailable, "all entitled spaces failed to search")
		return
	}

	upstreamBody := map[string]interface{}{"query_text": req.Query}
	if req.MatchCount > 0 {
		upstreamBody["match_count"] = req.MatchCount
	}
	if len(req.KnowledgeIDs) > 0 {
		upstreamBody["knowledge_ids"] = req.KnowledgeIDs
	}

	type allSpaceHit struct {
		target kbTarget
		hit    upstreamSearchHit
	}
	type kbSearchOutcome struct {
		target kbTarget
		hits   []upstreamSearchHit
		err    error
	}
	outcomes := make([]kbSearchOutcome, len(order))
	concurrency := allSpacesSearchConcurrency
	if concurrency < 1 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for idx, key := range order {
		target := deduped[key]
		wg.Add(1)
		go func(i int, tgt kbTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			kbCtx, kbCancel := context.WithTimeout(
				context.WithValue(ctx, knowledgeRetryKey{}, &knowledgeRetryBudget{}),
				allSpacesPerKBTimeout,
			)
			defer kbCancel()
			hits, serr := h.upstream.hybridSearch(kbCtx, tgt.token, tgt.accessTenant, tgt.kb.ID, upstreamBody)
			outcomes[i] = kbSearchOutcome{target: tgt, hits: hits, err: serr}
		}(idx, target)
	}
	wg.Wait()

	merged := make([]allSpaceHit, 0, defaultLimit)
	succeeded := 0
	var firstErr error
	for _, out := range outcomes {
		if out.err != nil {
			var uerr *upstreamError
			if errors.As(out.err, &uerr) && uerr.Code == errCodeUpstreamAuth {
				denyUpstream(c, out.err)
				return
			}
			if firstErr == nil {
				firstErr = out.err
			}
			code := errCodeUpstreamUnavailable
			var nerr *knowledgeNetworkFailure
			if errors.As(out.err, &nerr) && nerr.code != "" {
				code = nerr.code
			} else if errors.As(out.err, &uerr) && uerr.Code != "" {
				code = uerr.Code
			} else if errors.Is(out.err, context.DeadlineExceeded) {
				code = errCodeUpstreamTimeout
			}
			failures = append(failures, tenantFailure{TenantID: out.target.accessTenant, Code: code})
			continue
		}
		succeeded++
		for _, hit := range out.hits {
			merged = append(merged, allSpaceHit{target: out.target, hit: hit})
		}
	}
	if len(order) > 0 && succeeded == 0 && firstErr != nil {
		denyUpstream(c, firstErr)
		return
	}

	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].hit.Score > merged[j].hit.Score
	})
	if len(merged) > defaultLimit {
		merged = merged[:defaultLimit]
	}

	nameCache := make(map[string]string)
	resolveName := func(id string) string {
		if id == "" {
			return ""
		}
		if name, ok := nameCache[id]; ok {
			return name
		}
		name := h.tenantDisplayName(ctx, id)
		nameCache[id] = name
		return name
	}

	results := make([]searchHit, 0, len(merged))
	for _, m := range merged {
		results = append(results, searchHit{
			KnowledgeID:       m.hit.KnowledgeID,
			ChunkID:           m.hit.ID,
			Title:             m.hit.KnowledgeTitle,
			Locator:           &hitLocator{StartAt: m.hit.StartAt, EndAt: m.hit.EndAt, ChunkIndex: m.hit.ChunkIndex, Seq: m.hit.Seq},
			SourceTenant:      m.target.sourceTenant,
			SourceTenantName:  resolveName(m.target.sourceTenant),
			TenantID:          m.target.accessTenant,
			TenantName:        resolveName(m.target.accessTenant),
			KnowledgeBaseID:   m.target.kb.ID,
			KnowledgeBaseName: m.target.kb.Name,
			Content:           m.hit.Content,
			Score:             m.hit.Score,
		})
	}

	auditEvent(ctx, h.storage, link.ImmutableSubject, "integration.knowledge.search", "POST "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
		"result":          "allowed",
		"all_spaces":      true,
		"tenants":         len(tenants),
		"knowledge_bases": len(order),
		"hits":            len(results),
		"failures":        len(failures),
	})

	c.JSON(http.StatusOK, gin.H{
		"results":    results,
		"all_spaces": true,
		"complete":   len(failures) == 0,
		"failures":   failures,
	})
}

// ---------- INT-120b GET /integration/v1/knowledge/:id ----------

// GetKnowledge 片段/内容读取（Viewer 预览级）。
//
// 缺省模式（无 scope）：?tenant= 显式指定空间时必须已授权；未指定按 active
// entitlement 租户升序逐个尝试，首个可见租户命中返回（保持既有行为）。
//
// 显式 scope 模式（WORK-RESOURCES-001 / INT-104 / BND-005）：tenant 与
// knowledge_base_id 查询参数成对出现时启用——只用指定 tenant/KB，绝不遍历
// 其他授权空间补结果；取回的权威文档先校验实际归属（tenant + KB）一致才
// 输出正文，scope 错配返回 403 SCOPE_MISMATCH 且不泄露正文/片段；目标不可见
// 统一 404 RESOURCE_NOT_ACCESSIBLE；显式无权空间 403 SPACE_FORBIDDEN。
func (h *KnowledgeHandler) GetKnowledge(c *gin.Context) {
	ctx, cancel := knowledgeRetryContext(c.Request.Context())
	defer cancel()
	sess, ok := resolveAccessSession(h.cfg, h.storage, c)
	if !ok {
		return
	}
	knowledgeID := c.Param("id")
	read := h.upstream.getKnowledge
	if c.Query("include_content") == "true" {
		read = h.upstream.getKnowledgeContent
	}

	tenants, err := entitledTenants(ctx, h.storage, sess.link)
	if err != nil {
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "list entitlements failed")
		return
	}

	scopeTenant := strings.TrimSpace(c.Query("tenant"))
	scopeKB := strings.TrimSpace(c.Query("knowledge_base_id"))
	if scopeKB != "" && scopeTenant == "" {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "tenant is required when knowledge_base_id is provided")
		return
	}
	if scopeKB != "" && !validResourceID(scopeKB) {
		writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "knowledge_base_id is invalid")
		return
	}
	if c.Query("include_shared") == "true" {
		if scopeTenant == "" || !validResourceID(knowledgeID) {
			writeErrorEnvelope(c, http.StatusBadRequest, errCodeInvalidRequest, "tenant and a valid knowledge ID are required")
			return
		}
		if !slices.Contains(tenants, scopeTenant) {
			writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
			return
		}
		token, ok := issueBridgeToken(c, h.bridge, sess.link, scopeTenant, bridgeTokenTTL)
		if !ok {
			return
		}
		data, err := h.upstream.readKnowledgeInSpace(ctx, token, scopeTenant, knowledgeID, scopeKB, c.Query("include_content") == "true")
		if err != nil {
			var uerr *upstreamError
			if errors.As(err, &uerr) && uerr.Code != errCodeScopeMismatch && (uerr.Status == http.StatusForbidden || uerr.Status == http.StatusNotFound) {
				writeErrorEnvelope(c, http.StatusNotFound, errCodeResourceNotAccessible, "knowledge is not accessible in the requested space")
				return
			}
			denyUpstream(c, err)
			return
		}
		source, _, _ := knowledgeOwnership(data)
		auditEvent(ctx, h.storage, sess.link.ImmutableSubject, "integration.knowledge.viewed", "GET "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
			"result": "allowed", "knowledge_id": knowledgeID, "tenant_id": scopeTenant, "source_tenant": source,
		})
		c.JSON(http.StatusOK, gin.H{
			"knowledge_id": knowledgeID, "tenant_id": scopeTenant, "source_tenant": source, "data": data,
		})
		return
	}
	if scopeKB != "" {
		// 显式 scope 模式（tenant 与 knowledge_base_id 成对出现，tenant 已在
		// 上方校验）：只用指定 tenant/KB（BND-005：禁止遍历其他授权空间找同 ID）。
		scopeTenant := strings.TrimSpace(c.Query("tenant"))
		allowed := false
		for _, t := range tenants {
			if t == scopeTenant {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
			return
		}
		token, err := h.bridge.GetOrIssueUpstreamToken(ctx, sess.link.ID, scopeTenant, bridgeTokenTTL)
		if err != nil {
			writeErrorEnvelope(c, http.StatusForbidden, bridgeFailureCode(err), "upstream token issue failed")
			return
		}
		data, err := read(ctx, token, scopeTenant, knowledgeID)
		if err != nil {
			var uerr *upstreamError
			if errors.As(err, &uerr) && uerr.Code != errCodeScopeMismatch && (uerr.Status == http.StatusForbidden || uerr.Status == http.StatusNotFound) {
				// 目录/文档不可见统一 404，绝不落到其他空间补结果。
				writeErrorEnvelope(c, http.StatusNotFound, errCodeResourceNotAccessible, "knowledge is not accessible in the scoped tenant")
				return
			}
			denyUpstream(c, err)
			return
		}
		// 权威结果归属校验：实际 tenant/KB 必须与 scope 一致才输出正文
		//（VAL-207：元数据与正文在同一次授权读取结果中校验，移动文档后不越界）。
		if !knowledgeMatchesScope(data, scopeTenant, scopeKB) {
			auditEvent(ctx, h.storage, sess.link.ImmutableSubject, "integration.knowledge.scope_denied", "GET "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
				"result":       "denied",
				"knowledge_id": knowledgeID,
				"scope_tenant": scopeTenant,
				"scope_kb":     scopeKB,
				"error":        errCodeScopeMismatch,
			})
			writeErrorEnvelope(c, http.StatusForbidden, errCodeScopeMismatch, "knowledge does not belong to the scoped tenant or knowledge base")
			return
		}
		auditEvent(ctx, h.storage, sess.link.ImmutableSubject, "integration.knowledge.viewed", "GET "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
			"result":        "allowed",
			"knowledge_id":  knowledgeID,
			"source_tenant": scopeTenant,
			"scope_kb":      scopeKB,
		})
		c.JSON(http.StatusOK, gin.H{
			"knowledge_id":  knowledgeID,
			"source_tenant": scopeTenant,
			"data":          data,
		})
		return
	}

	if explicit := c.Query("tenant"); explicit != "" {
		allowed := false
		for _, t := range tenants {
			if t == explicit {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
			return
		}
		tenants = []string{explicit}
	}

	var data json.RawMessage
	hitTenant := ""
	for _, tenant := range tenants {
		token, ok := issueBridgeToken(c, h.bridge, sess.link, tenant, bridgeTokenTTL)
		if !ok {
			return
		}
		data, err = read(ctx, token, tenant, knowledgeID)
		if err == nil {
			hitTenant = tenant
			break
		}
		var uerr *upstreamError
		if errors.As(err, &uerr) && uerr.Code != errCodeScopeMismatch && (uerr.Status == http.StatusForbidden || uerr.Status == http.StatusNotFound) {
			continue // 该空间不可见，尝试下一个授权空间
		}
		denyUpstream(c, err)
		return
	}
	if hitTenant == "" {
		writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "knowledge not visible in any entitled tenant")
		return
	}

	auditEvent(ctx, h.storage, sess.link.ImmutableSubject, "integration.knowledge.viewed", "GET "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
		"result":        "allowed",
		"knowledge_id":  knowledgeID,
		"source_tenant": hitTenant,
	})

	c.JSON(http.StatusOK, gin.H{
		"knowledge_id":  knowledgeID,
		"source_tenant": hitTenant,
		"data":          data,
	})
}

// knowledgeMatchesScope 校验权威知识文档的实际归属与 scope 一致（BND-005 /
// INT-104）。文档的 tenant_id/knowledge_base_id 任一与 scope 不符即 false；
// 字段缺失/不可解析按错配处理（fail-closed，不凭请求参数补造归属）。
func knowledgeMatchesScope(data json.RawMessage, scopeTenant, scopeKB string) bool {
	var doc struct {
		TenantID        *uint64 `json:"tenant_id"`
		KnowledgeBaseID *string `json:"knowledge_base_id"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	if doc.KnowledgeBaseID == nil || *doc.KnowledgeBaseID != scopeKB {
		return false
	}
	if doc.TenantID == nil {
		return false
	}
	numeric, err := strconv.ParseUint(scopeTenant, 10, 64)
	if err != nil {
		return false
	}
	return *doc.TenantID == numeric
}

// ---------- INT-120c GET /integration/v1/knowledge/:id/file ----------

// DownloadFile 原文件下载（knowledge Contributor+KBAccessWrite；Viewer 命中
// knowledge 403 → 平台透传 403 SPACE_FORBIDDEN，预览权不升级为下载权，ADR-006）。
// 租户解析策略同 GetKnowledge。
func (h *KnowledgeHandler) DownloadFile(c *gin.Context) {
	ctx := c.Request.Context()
	sess, ok := resolveAccessSession(h.cfg, h.storage, c)
	if !ok {
		return
	}
	knowledgeID := c.Param("id")

	tenants, err := entitledTenants(ctx, h.storage, sess.link)
	if err != nil {
		writeErrorEnvelope(c, http.StatusInternalServerError, errCodeInternal, "list entitlements failed")
		return
	}
	if explicit := c.Query("tenant"); explicit != "" {
		allowed := false
		for _, t := range tenants {
			if t == explicit {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "tenant not in active entitlement set")
			return
		}
		tenants = []string{explicit}
	}

	for _, tenant := range tenants {
		token, ok := issueBridgeToken(c, h.bridge, sess.link, tenant, bridgeTokenTTL)
		if !ok {
			return
		}
		body, header, err := h.upstream.downloadKnowledgeFile(ctx, token, tenant, knowledgeID)
		if err != nil {
			var uerr *upstreamError
			if errors.As(err, &uerr) && (uerr.Status == http.StatusForbidden || uerr.Status == http.StatusNotFound) {
				continue
			}
			denyUpstream(c, err)
			return
		}
		defer func() { _ = body.Close() }()

		auditEvent(ctx, h.storage, sess.link.ImmutableSubject, "integration.knowledge.file_downloaded", "GET "+c.FullPath(), integrationRequestID(c), map[string]interface{}{
			"result":        "allowed",
			"knowledge_id":  knowledgeID,
			"source_tenant": tenant,
		})

		c.Header("Content-Type", header.Get("Content-Type"))
		if disposition := header.Get("Content-Disposition"); disposition != "" {
			c.Header("Content-Disposition", disposition)
		}
		c.Status(http.StatusOK)
		_, _ = io.Copy(c.Writer, body)
		return
	}
	writeErrorEnvelope(c, http.StatusForbidden, errCodeSpaceForbidden, "knowledge file not downloadable in any entitled tenant")
}
