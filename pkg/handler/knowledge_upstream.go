// WORK-RESOURCES-001（TASK-009/010/011）上游 knowledge REST 客户端。
//
// 只走 knowledge 个人 JWT REST（ADR-006）：桥签发的短时上游 token 作 Bearer，
// base URL 复用 cfg.WeKnora.BaseURL。knowledge 响应统一包 {success, data}，
// 错误包 {success:false, error:{code,message}}（或 AppError 中间件的
// {error:{code,message}} 形态），客户端按状态码 + code 透传映射。
// 目录契约（/api/v1/skills/catalog*）不查询 release/发布状态（BND-010）。
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// upstreamTimeout 桥/上游不可用的判定阈值（P07：15s 超时 → 502 UPSTREAM_UNAVAILABLE）。
// 生产固定 15s；测试可临时改小构造超时场景（包内单测，非并发用例）。
var upstreamTimeout = 15 * time.Second

// mcpInvokeTimeout MCP 透传调用/审批执行超时：下游 MCP 工具（如慢查询）可能超过 15s，
// 放宽到 90s 以避免网关提前掐断返回 502。
var mcpInvokeTimeout = 90 * time.Second

// 归档下载独立预算（BND-105/INT-105）：总预算 120s、连接/无进度等待 ≤15s，
// 不复用元数据的 15s 超时（避免误杀大包）。测试可临时改小构造超时场景。
var (
	archiveDownloadTotalBudget = 120 * time.Second
	archiveDownloadIdleTimeout = 15 * time.Second
)

// errUpstreamUnavailable 表示 knowledge 传输层不可达（超时/连接失败）。
var errUpstreamUnavailable = errors.New("upstream knowledge unavailable")

// upstreamError knowledge 业务错误（带 HTTP 状态与稳定 code，供平台错误映射）。
type upstreamError struct {
	Status  int
	Code    string
	Message string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("upstream %d %s: %s", e.Status, e.Code, e.Message)
}

// upstreamResponse knowledge 统一响应信封（data 延迟解析）。
type upstreamResponse struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// knowledgeUpstream knowledge 个人 REST 客户端（零值不可直接用，经 newKnowledgeUpstream 构造）。
type knowledgeUpstream struct {
	baseURL string
	// client 元数据/检索用：整体 15s 超时。
	client *http.Client
	// mcpClient MCP 透传专用：90s 超时，兼容慢查询 MCP 工具执行。
	mcpClient *http.Client
	// downloadClient 归档下载专用：无整体 Timeout（总预算由调用方 ctx 控），
	// 首包/连接等待 15s；传输层读 idle 由 idleReader 兜底。
	downloadClient *http.Client
}

// newMetadataClient 构造元数据/检索用 HTTP client（15s 整体超时；测试可在
// 装配环境前替换以构造超时场景）。
var newMetadataClient = func() *http.Client {
	return &http.Client{Timeout: upstreamTimeout}
}

var newMCPClient = func() *http.Client {
	timeout := mcpInvokeTimeout
	if upstreamTimeout < 15*time.Second && upstreamTimeout < timeout {
		timeout = upstreamTimeout
	}
	return &http.Client{Timeout: timeout}
}

// newDownloadClient 构造归档下载专用 client：首包/连接等待
// archiveDownloadIdleTimeout；无整体 Timeout（总预算由调用方 ctx 控制，
// 默认 archiveDownloadTotalBudget）。测试可在装配环境前替换。
var newDownloadClient = func() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: archiveDownloadIdleTimeout,
		},
	}
}

func newKnowledgeUpstream(baseURL string) *knowledgeUpstream {
	return &knowledgeUpstream{
		baseURL:        strings.TrimRight(baseURL, "/"),
		client:         newMetadataClient(),
		mcpClient:      newMCPClient(),
		downloadClient: newDownloadClient(),
	}
}

// invoke 解析 knowledge 统一信封。带有知识库重试额度的只读请求可在传输故障后重试。
// 当 tenantID 非空时，注入 X-Tenant-ID 请求头进行空间上下文切换。
func (u *knowledgeUpstream) invoke(ctx context.Context, method, path, bearer, tenantID string, body io.Reader) (json.RawMessage, error) {
	if u.baseURL == "" {
		return nil, errUpstreamUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, u.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if tenantID != "" {
		req.Header.Set("X-Tenant-ID", tenantID)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if budget, ok := ctx.Value(knowledgeRetryKey{}).(*knowledgeRetryBudget); ok {
		return u.invokeKnowledgeWithRetry(req, budget)
	}
	return u.invokeOnce(req)
}

func (u *knowledgeUpstream) invokeOnce(req *http.Request) (json.RawMessage, error) {
	cli := u.mcpClient
	if cli == nil {
		cli = u.client
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUpstreamUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, retryableRead := req.Context().Value(knowledgeRetryKey{}).(*knowledgeRetryBudget)
	if retryableRead && resp.StatusCode == http.StatusUnauthorized {
		return nil, &upstreamError{Status: resp.StatusCode}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil && (!retryableRead || resp.StatusCode < 400) {
		return nil, fmt.Errorf("%w: read body: %w", errUpstreamUnavailable, err)
	}
	var envelope upstreamResponse
	if len(raw) > 0 && json.Valid(raw) {
		_ = json.Unmarshal(raw, &envelope)
	}
	if resp.StatusCode >= 400 {
		code, message := "UPSTREAM_ERROR", strings.TrimSpace(string(raw))
		if envelope.Error != nil {
			if envelope.Error.Code != "" {
				code = envelope.Error.Code
			}
			if envelope.Error.Message != "" {
				message = envelope.Error.Message
			}
		}
		return nil, &upstreamError{Status: resp.StatusCode, Code: code, Message: message}
	}
	if !envelope.Success && len(envelope.Data) == 0 {
		// knowledge 个别成功路由不包 success 标记；视为成功原始负载处理。
		return json.RawMessage(raw), nil
	}
	return envelope.Data, nil
}

// invokePassthrough 原样透传（INT-150）：不解析统一信封、不按状态码改写，
// 返回上游状态码与原始响应字节（4xx/5xx 业务错误同样原样返回，由调用方
// 决定透传策略）；传输层错误返回 errUpstreamUnavailable。
// extra 中的键值对附加为请求头（如 task 查询重放的 X-Invocation-Context）。
func (u *knowledgeUpstream) invokePassthrough(ctx context.Context, method, path, bearer string, body io.Reader, extra map[string]string) (int, []byte, error) {
	if u.baseURL == "" {
		return 0, nil, errUpstreamUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, u.baseURL+path, body)
	if err != nil {
		return 0, nil, fmt.Errorf("build upstream request: %w", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	cli := u.mcpClient
	if cli == nil {
		cli = u.client
	}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", errUpstreamUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: read body: %v", errUpstreamUnavailable, err)
	}
	return resp.StatusCode, raw, nil
}

// invokeRaw 与 invoke 相同，但返回完整原始字节（下载/流式转发用）。
// 当 tenantID 非空时，注入 X-Tenant-ID 请求头进行空间上下文切换。
func (u *knowledgeUpstream) invokeRaw(ctx context.Context, method, path, bearer, tenantID string) (io.ReadCloser, http.Header, int, error) {
	if u.baseURL == "" {
		return nil, nil, 0, errUpstreamUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, u.baseURL+path, nil)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("build upstream request: %w", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if tenantID != "" {
		req.Header.Set("X-Tenant-ID", tenantID)
	}
	cli := u.mcpClient
	if cli == nil {
		cli = u.client
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("%w: %v", errUpstreamUnavailable, err)
	}
	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var envelope upstreamResponse
		if json.Valid(raw) {
			_ = json.Unmarshal(raw, &envelope)
		}
		code, message := "UPSTREAM_ERROR", strings.TrimSpace(string(raw))
		if envelope.Error != nil {
			if envelope.Error.Code != "" {
				code = envelope.Error.Code
			}
			if envelope.Error.Message != "" {
				message = envelope.Error.Message
			}
		}
		return nil, nil, resp.StatusCode, &upstreamError{Status: resp.StatusCode, Code: code, Message: message}
	}
	return resp.Body, resp.Header, resp.StatusCode, nil
}

// ---------- knowledge 检索/内容契约（与 knowledge-opc routes_knowledge.go 对齐） ----------

// upstreamSearchHit hybrid-search 单条结果（types.SearchResult 的 platform 视图）。
type upstreamSearchHit struct {
	ID             string  `json:"id"`
	Content        string  `json:"content"`
	KnowledgeID    string  `json:"knowledge_id"`
	ChunkIndex     int     `json:"chunk_index"`
	KnowledgeTitle string  `json:"knowledge_title"`
	StartAt        int     `json:"start_at"`
	EndAt          int     `json:"end_at"`
	Seq            int     `json:"seq"`
	Score          float64 `json:"score"`
}

// hybridSearch POST /api/v1/knowledge-bases/:id/hybrid-search（Viewer+KBAccessRead）。
func (u *knowledgeUpstream) hybridSearch(ctx context.Context, bearer, tenantID, kbID string, reqBody map[string]interface{}) ([]upstreamSearchHit, error) {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	data, err := u.invoke(ctx, http.MethodPost, "/api/v1/knowledge-bases/"+url.PathEscape(kbID)+"/hybrid-search", bearer, tenantID, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var hits []upstreamSearchHit
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &hits); err != nil {
			return nil, fmt.Errorf("decode hybrid search results: %w", err)
		}
	}
	return hits, nil
}

// getKnowledge GET /api/v1/knowledge/:id（Viewer 预览级元数据/内容）。
func (u *knowledgeUpstream) getKnowledge(ctx context.Context, bearer, tenantID, id string) (json.RawMessage, error) {
	return u.invoke(ctx, http.MethodGet, "/api/v1/knowledge/"+url.PathEscape(id), bearer, tenantID, nil)
}

// upstreamKB knowledge 知识库视图最小子集（INT-120a 跨库检索的列表项）。
// 解析对字段名宽容：knowledge 列表行既有 id/name 也有
// knowledge_base_id/knowledge_base_name 形态（列表视图带 share 包装）。
type upstreamKB struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	SourceTenant string `json:"-"`
	Permission   string `json:"-"`
}

func (k *upstreamKB) UnmarshalJSON(data []byte) error {
	var wire struct {
		ID                string `json:"id"`
		Name              string `json:"name"`
		Description       string `json:"description"`
		KnowledgeBaseID   string `json:"knowledge_base_id"`
		KnowledgeBaseName string `json:"knowledge_base_name"`
		Nested            *struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"knowledge_base"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	k.ID = wire.ID
	if k.ID == "" {
		k.ID = wire.KnowledgeBaseID
	}
	k.Name = wire.Name
	k.Description = wire.Description
	if k.Name == "" {
		k.Name = wire.KnowledgeBaseName
	}
	if k.ID == "" && wire.Nested != nil {
		k.ID = wire.Nested.ID
		k.Name = wire.Nested.Name
		k.Description = wire.Nested.Description
	}
	return nil
}

// listKnowledgeBases GET /api/v1/knowledge-bases：返回上游身份在该租户内可见的知识库列表。
// 通过 tenantID 携带 X-Tenant-ID 进行空间过滤。
func (u *knowledgeUpstream) listKnowledgeBases(ctx context.Context, bearer, tenantID string) ([]upstreamKB, error) {
	data, err := u.invoke(ctx, http.MethodGet, "/api/v1/knowledge-bases", bearer, tenantID, nil)
	if err != nil {
		return nil, err
	}
	var kbs []upstreamKB
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &kbs); err != nil {
			return nil, fmt.Errorf("decode knowledge base list: %w", err)
		}
	}
	return kbs, nil
}

// listAccessibleKnowledgeBases uses the recipient's identity for both upstream
// lists. Knowledge supplies the effective sharing permission and ownership.
func (u *knowledgeUpstream) listAccessibleKnowledgeBases(ctx context.Context, token, tenant string) ([]upstreamKB, error) {
	owned, err := u.listKnowledgeBases(ctx, token, tenant)
	if err != nil {
		return nil, err
	}
	data, err := u.invoke(ctx, http.MethodGet, "/api/v1/shared-knowledge-bases", token, tenant, nil)
	if err != nil {
		return nil, err
	}
	var shared []struct {
		KB         upstreamKB `json:"knowledge_base"`
		Source     uint64     `json:"source_tenant_id"`
		Permission string     `json:"permission"`
	}
	if err := json.Unmarshal(data, &shared); err != nil {
		return nil, fmt.Errorf("%w: invalid shared knowledge base list", errUpstreamUnavailable)
	}
	seen := make(map[string]bool, len(owned)+len(shared))
	items := make([]upstreamKB, 0, len(owned)+len(shared))
	for _, kb := range owned {
		if validResourceID(kb.ID) && !seen[kb.ID] {
			seen[kb.ID] = true
			kb.SourceTenant = tenant
			items = append(items, kb)
		}
	}
	for _, row := range shared {
		switch row.Permission {
		case "viewer", "editor", "admin":
		default:
			continue
		}
		kb := row.KB
		if !validResourceID(kb.ID) || row.Source == 0 || seen[kb.ID] {
			continue
		}
		kb.SourceTenant = strconv.FormatUint(row.Source, 10)
		if kb.SourceTenant == tenant {
			continue
		}
		kb.Permission = row.Permission
		seen[kb.ID] = true
		items = append(items, kb)
	}
	return items, nil
}

// downloadKnowledgeFile GET /api/v1/knowledge/:id/download（原文件，knowledge
// Contributor+KBAccessWrite；Viewer 命中 403 由调用方透传 SPACE_FORBIDDEN）。
func (u *knowledgeUpstream) downloadKnowledgeFile(ctx context.Context, bearer, tenantID, id string) (io.ReadCloser, http.Header, error) {
	body, header, _, err := u.invokeRaw(ctx, http.MethodGet, "/api/v1/knowledge/"+id+"/download", bearer, tenantID)
	if err != nil {
		return nil, nil, err
	}
	return body, header, nil
}

// ---------- WORK-RESOURCES-001 目录契约（INT-101/103，不经过 release） ----------

// upstreamCatalog knowledge /api/v1/skills/catalog 目录视图（INT-101 元数据子集；
// 对应 knowledge service.SkillCatalogView 的 JSON 形态）。
type upstreamCatalog struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Version      string `json:"version"`
	Description  string `json:"description"`
	BundleSHA256 string `json:"bundle_sha256"`
}

// listSkillCatalogs GET /api/v1/skills/catalog（Viewer+ 按空间过滤；只读上传
// 目录，不查 release/published 状态）。
func (u *knowledgeUpstream) listSkillCatalogs(ctx context.Context, bearer, tenantID string) ([]upstreamCatalog, error) {
	data, err := u.invoke(ctx, http.MethodGet, "/api/v1/skills/catalog", bearer, tenantID, nil)
	if err != nil {
		return nil, err
	}
	var catalogs []upstreamCatalog
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &catalogs); err != nil {
			return nil, fmt.Errorf("decode skill catalog list: %w", err)
		}
	}
	return catalogs, nil
}

// getSkillCatalog GET /api/v1/skills/catalog/:id（Viewer+ 且当前空间成员）。
func (u *knowledgeUpstream) getSkillCatalog(ctx context.Context, bearer, tenantID, id string) (*upstreamCatalog, error) {
	data, err := u.invoke(ctx, http.MethodGet, "/api/v1/skills/catalog/"+id, bearer, tenantID, nil)
	if err != nil {
		return nil, err
	}
	var catalog upstreamCatalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, fmt.Errorf("decode skill catalog: %w", err)
	}
	return &catalog, nil
}

// getCatalogArchive GET /api/v1/skills/catalog/:id/archive?expected_sha256=...
// （INT-103；下载独立预算：总 archiveDownloadTotalBudget、连接/无进度
// archiveDownloadIdleTimeout）。返回流式响应体（需 Close）与响应头；
// 上游业务错误以 *upstreamError 上抛，绝不返回假 ZIP。
func (u *knowledgeUpstream) getCatalogArchive(ctx context.Context, bearer, tenantID, id, expectedSHA256 string) (io.ReadCloser, http.Header, error) {
	if u.baseURL == "" {
		return nil, nil, errUpstreamUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		u.baseURL+"/api/v1/skills/catalog/"+id+"/archive?expected_sha256="+expectedSHA256, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("build upstream request: %w", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if tenantID != "" {
		req.Header.Set("X-Tenant-ID", tenantID)
	}
	resp, err := u.downloadClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", errUpstreamUnavailable, err)
	}
	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var envelope upstreamResponse
		if json.Valid(raw) {
			_ = json.Unmarshal(raw, &envelope)
		}
		code, message := "UPSTREAM_ERROR", strings.TrimSpace(string(raw))
		if envelope.Error != nil {
			if envelope.Error.Code != "" {
				code = envelope.Error.Code
			}
			if envelope.Error.Message != "" {
				message = envelope.Error.Message
			}
		}
		return nil, nil, &upstreamError{Status: resp.StatusCode, Code: code, Message: message}
	}
	// 无进度等待 ≤15s：body 包 idleReader，超时时关闭连接使读取失败。
	body := newIdleReader(resp.Body, archiveDownloadIdleTimeout)
	return body, resp.Header, nil
}

// idleReader 包装上游响应体：每次读到字节重置 idle 计时；超时关闭底层连接
// 使 Read 返回错误（BND-105：下载连接/无进度等待不超过 15s）。
type idleReader struct {
	src   io.ReadCloser
	idle  time.Duration
	timer *time.Timer
	ch    chan struct{}
	done  chan struct{}
	once  sync.Once
}

func newIdleReader(src io.ReadCloser, idle time.Duration) *idleReader {
	r := &idleReader{
		src:   src,
		idle:  idle,
		timer: time.NewTimer(idle),
		ch:    make(chan struct{}, 1),
		done:  make(chan struct{}),
	}
	go r.watch()
	return r
}

func (r *idleReader) watch() {
	for {
		select {
		case <-r.timer.C:
			_ = r.src.Close()
			return
		case <-r.ch:
			if !r.timer.Stop() {
				select {
				case <-r.timer.C:
				default:
				}
			}
			r.timer.Reset(r.idle)
		case <-r.done:
			if !r.timer.Stop() {
				select {
				case <-r.timer.C:
				default:
				}
			}
			return
		}
	}
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		select {
		case r.ch <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.once.Do(func() { close(r.done) })
	return r.src.Close()
}
