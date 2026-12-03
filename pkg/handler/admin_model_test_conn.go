package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var testConnectionSemaphore = make(chan struct{}, 5)

type testRootModelConnectionReq struct {
	ID       string `json:"id"`
	Name     string `json:"name" binding:"required"`
	Type     string `json:"type" binding:"required"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	APIKey   string `json:"api_key"`
}

type testRootModelConnectionResp struct {
	OK           bool   `json:"ok"`
	RequestID    string `json:"request_id"`
	LatencyMS    int64  `json:"latency_ms"`
	Summary      string `json:"summary"`
	ActualModel  string `json:"actual_model,omitempty"`
	Dimensions   int    `json:"dimensions,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

func (h *Handler) AdminTestRootModelConnection(c *gin.Context) {
	var req testRootModelConnectionReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": fmt.Sprintf("参数错误: %v", err)})
		return
	}

	modelType := strings.TrimSpace(req.Type)
	if modelType != "KnowledgeQA" && modelType != "Embedding" && modelType != "Rerank" {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": "不支持的模型类型"})
		return
	}

	apiKey, err := h.resolveTestConnectionAPIKey(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": err.Error()})
		return
	}

	baseURL, err := h.resolveTestConnectionBaseURL(req.BaseURL)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": -1, "message": err.Error()})
		return
	}

	select {
	case testConnectionSemaphore <- struct{}{}:
		defer func() { <-testConnectionSemaphore }()
	default:
		c.JSON(http.StatusTooManyRequests, gin.H{"code": -1, "message": "并发连接测试过多，请稍后重试"})
		return
	}

	requestID := "tc-" + uuid.NewString()[:8]
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	res := executeModelConnectionProbe(probeCtx, modelType, strings.TrimSpace(req.Name), baseURL, apiKey)
	res.RequestID = requestID
	res.LatencyMS = time.Since(start).Milliseconds()

	c.JSON(http.StatusOK, gin.H{
		"code": 0,
		"data": res,
	})
}

func (h *Handler) resolveTestConnectionAPIKey(ctx context.Context, req testRootModelConnectionReq) (string, error) {
	rawKey := strings.TrimSpace(req.APIKey)
	if rawKey != "" && !strings.Contains(rawKey, "*") {
		return rawKey, nil
	}
	if strings.TrimSpace(req.ID) == "" {
		return "", errors.New("请输入 API Key")
	}
	stored, err := h.storage.GetRootModelCredential(ctx, h.getRootTenantID(), req.ID, h.getAESKey())
	if err != nil {
		return "", errors.New("未找到已保存的模型凭据，请重新输入 API Key")
	}
	reqProvider := strings.TrimSpace(req.Provider)
	if reqProvider == "" {
		reqProvider = "generic"
	}
	if stored.Provider != "" && !strings.EqualFold(stored.Provider, reqProvider) {
		return "", errors.New("供应商已变更，请重新输入匹配的 API Key")
	}
	if stored.BaseURL != "" && strings.TrimSpace(req.BaseURL) != "" {
		if normalizedHostPort(stored.BaseURL) != normalizedHostPort(req.BaseURL) {
			return "", errors.New("目标地址已变更，请重新输入匹配的 API Key")
		}
	}
	if stored.APIKey == "" {
		return "", errors.New("已保存模型未配置 API Key，请输入后测试")
	}
	return stored.APIKey, nil
}

func (h *Handler) resolveTestConnectionBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		if v := strings.TrimRight(strings.TrimSpace(os.Getenv("LITELLM_PUBLIC_URL")), "/"); v != "" {
			trimmed = v
		} else if h.cfg != nil && strings.TrimSpace(h.cfg.Admin.Nav.LLMGatewayURL) != "" {
			trimmed = strings.TrimRight(strings.TrimSpace(h.cfg.Admin.Nav.LLMGatewayURL), "/")
		} else {
			trimmed = defaultLiteLLMPublicURL
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", errors.New("无效的 Base URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("Base URL 仅支持 http/https 协议")
	}
	if isBlockedMetadataHost(parsed.Hostname()) {
		return "", errors.New("不允许探测受限内网元数据地址")
	}
	return ensureV1Suffix(trimmed), nil
}

func normalizedHostPort(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func isBlockedMetadataHost(host string) bool {
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

func executeModelConnectionProbe(ctx context.Context, modelType, modelName, baseURL, apiKey string) testRootModelConnectionResp {
	endpoint := baseURL
	var payload interface{}
	switch modelType {
	case "KnowledgeQA":
		endpoint += "/chat/completions"
		payload = map[string]interface{}{
			"model":      modelName,
			"messages":   []map[string]string{{"role": "user", "content": "hi"}},
			"max_tokens": 8,
			"stream":     false,
		}
	case "Embedding":
		endpoint += "/embeddings"
		payload = map[string]interface{}{
			"model": modelName,
			"input": "hello",
		}
	case "Rerank":
		endpoint += "/rerank"
		payload = map[string]interface{}{
			"model":     modelName,
			"query":     "test",
			"documents": []string{"alpha", "beta"},
		}
	}

	bodyBytes, _ := json.Marshal(payload)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return testRootModelConnectionResp{OK: false, Summary: "请求构造失败", ErrorCode: "network_error", ErrorMessage: "请求地址无效"}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return testRootModelConnectionResp{OK: false, Summary: "连接超时", ErrorCode: "timeout", ErrorMessage: "模型端点响应超时"}
		}
		return testRootModelConnectionResp{OK: false, Summary: "网络请求失败", ErrorCode: "network_error", ErrorMessage: "无法连接目标模型端点"}
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return testRootModelConnectionResp{OK: false, Summary: "凭据被拒绝", ErrorCode: "auth_rejected", ErrorMessage: fmt.Sprintf("HTTP %d 鉴权失败", resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusNotFound {
		return testRootModelConnectionResp{OK: false, Summary: "模型或端点不存在", ErrorCode: "model_not_found", ErrorMessage: "HTTP 404 未找到目标模型或端点"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractSanitizedUpstreamError(respBytes, apiKey)
		code := "invalid_response"
		if strings.Contains(strings.ToLower(msg), "model") && strings.Contains(strings.ToLower(msg), "not found") {
			code = "model_not_found"
		}
		return testRootModelConnectionResp{OK: false, Summary: fmt.Sprintf("上游返回 HTTP %d", resp.StatusCode), ErrorCode: code, ErrorMessage: msg}
	}

	return parseModelProbeResponse(modelType, respBytes)
}

func extractSanitizedUpstreamError(body []byte, secret string) string {
	var parsed map[string]interface{}
	msg := ""
	if json.Unmarshal(body, &parsed) == nil {
		if errObj, ok := parsed["error"].(map[string]interface{}); ok {
			if m, ok := errObj["message"].(string); ok {
				msg = m
			}
		} else if m, ok := parsed["message"].(string); ok {
			msg = m
		}
	}
	if msg == "" {
		msg = "模型服务返回异常"
	}
	if secret != "" {
		msg = strings.ReplaceAll(msg, secret, "***")
	}
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

func parseModelProbeResponse(modelType string, body []byte) testRootModelConnectionResp {
	switch modelType {
	case "KnowledgeQA":
		var out struct {
			Model   string `json:"model"`
			Choices []struct {
				Message struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(body, &out); err != nil || len(out.Choices) == 0 {
			return testRootModelConnectionResp{OK: false, Summary: "响应格式错误", ErrorCode: "invalid_response", ErrorMessage: "未返回有效的 choices"}
		}
		if strings.TrimSpace(out.Choices[0].Message.Content) == "" && strings.TrimSpace(out.Choices[0].Message.ReasoningContent) == "" {
			return testRootModelConnectionResp{OK: false, Summary: "响应内容为空", ErrorCode: "invalid_response", ErrorMessage: "模型返回了空回复"}
		}
		summary := "对话探测成功"
		if out.Model != "" {
			summary = "对话探测成功（命中 " + out.Model + "）"
		}
		return testRootModelConnectionResp{OK: true, Summary: summary, ActualModel: out.Model}

	case "Embedding":
		var out struct {
			Data []struct {
				Embedding []float64 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &out); err != nil || len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
			return testRootModelConnectionResp{OK: false, Summary: "向量响应格式错误", ErrorCode: "invalid_response", ErrorMessage: "未返回有效向量"}
		}
		for _, v := range out.Data[0].Embedding {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return testRootModelConnectionResp{OK: false, Summary: "向量数值无效", ErrorCode: "invalid_response", ErrorMessage: "向量包含 NaN 或 Inf"}
			}
		}
		dims := len(out.Data[0].Embedding)
		return testRootModelConnectionResp{OK: true, Summary: fmt.Sprintf("向量探测成功（维度 %d）", dims), Dimensions: dims}

	case "Rerank":
		var out struct {
			Results []struct {
				Index          int     `json:"index"`
				RelevanceScore float64 `json:"relevance_score"`
			} `json:"results"`
		}
		if err := json.Unmarshal(body, &out); err != nil || len(out.Results) == 0 {
			return testRootModelConnectionResp{OK: false, Summary: "重排响应格式错误", ErrorCode: "invalid_response", ErrorMessage: "未返回有效的 results"}
		}
		for _, item := range out.Results {
			if item.Index < 0 || item.Index > 1 || math.IsNaN(item.RelevanceScore) || math.IsInf(item.RelevanceScore, 0) {
				return testRootModelConnectionResp{OK: false, Summary: "重排评分或索引无效", ErrorCode: "invalid_response", ErrorMessage: "重排结果字段异常"}
			}
		}
		return testRootModelConnectionResp{OK: true, Summary: fmt.Sprintf("重排探测成功（返回 %d 条）", len(out.Results))}
	}
	return testRootModelConnectionResp{OK: false, Summary: "未知类型", ErrorCode: "invalid_response", ErrorMessage: "不支持的模型类型"}
}
