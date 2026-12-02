package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	knowledgeMaxRetries     = 3
	knowledgeTotalTimeout   = 12 * time.Second
	knowledgeAttemptTimeout = 8 * time.Second
	errCodeUpstreamAuth     = "UPSTREAM_AUTH_REJECTED"
	errCodeUpstreamTimeout  = "UPSTREAM_TIMEOUT"
	errCodeUpstreamNetwork  = "UPSTREAM_NETWORK_ERROR"
)

type knowledgeRetryKey struct{}

// The knowledge handlers call upstream sequentially and share the same retry
// allowance across all spaces, documents, and pages of one incoming request.
type knowledgeRetryBudget struct{ used int }

func knowledgeRetryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, knowledgeTotalTimeout)
	return context.WithValue(ctx, knowledgeRetryKey{}, &knowledgeRetryBudget{}), cancel
}

type knowledgeNetworkFailure struct {
	cause   error
	stage   string
	code    string
	retries int
}

func (e *knowledgeNetworkFailure) Error() string { return e.stage + ": " + e.code }
func (e *knowledgeNetworkFailure) Unwrap() error { return e.cause }

func knowledgeReadStage(path string) string {
	switch {
	case strings.HasPrefix(path, "/api/v1/chunks/"):
		return "read document text"
	case strings.HasPrefix(path, "/api/v1/knowledge/"):
		return "read document metadata"
	case strings.HasSuffix(path, "/hybrid-search"):
		return "search knowledge base"
	default:
		return "list knowledge bases"
	}
}

func knowledgeNetworkCode(err error) string {
	var nerr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &nerr) && nerr.Timeout()) {
		return errCodeUpstreamTimeout
	}
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsTemporary {
		return errCodeUpstreamNetwork
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return errCodeUpstreamNetwork
	}
	return ""
}

func (u *knowledgeUpstream) invokeKnowledgeWithRetry(req *http.Request, budget *knowledgeRetryBudget) (json.RawMessage, error) {
	ctx := req.Context()
	stage := knowledgeReadStage(req.URL.Path)
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, knowledgeAttemptTimeout)
		data, err := u.invokeOnce(req.WithContext(attemptCtx))
		cancel()
		if err == nil {
			return data, nil
		}
		var rejected *upstreamError
		if errors.As(err, &rejected) && rejected.Status == http.StatusUnauthorized {
			return nil, &upstreamError{Status: http.StatusBadGateway, Code: errCodeUpstreamAuth, Message: stage + ": knowledge service rejected the platform credential"}
		}
		code := knowledgeNetworkCode(err)
		if code == "" {
			return nil, err
		}
		failure := &knowledgeNetworkFailure{cause: err, stage: stage, code: code, retries: budget.used}
		if ctx.Err() != nil || budget.used >= knowledgeMaxRetries || (req.Body != nil && req.GetBody == nil) {
			return nil, failure
		}
		delay := time.NewTimer(time.Duration(budget.used+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			delay.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				failure.code = errCodeUpstreamTimeout
			}
			return nil, failure
		case <-delay.C:
		}
		if ctx.Err() != nil {
			return nil, failure
		}
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req.Body = body
		}
		budget.used++
	}
}

func denyKnowledgeNetworkFailure(c *gin.Context, failure *knowledgeNetworkFailure) {
	status := http.StatusBadGateway
	reason := "temporary network connection failure"
	if failure.code == errCodeUpstreamTimeout {
		status = http.StatusGatewayTimeout
		reason = "knowledge service timed out"
	}
	writeKnowledgeUpstreamFailure(c, status, failure.code, fmt.Sprintf("%s: %s", failure.stage, reason), &failure.retries)
}

func writeKnowledgeUpstreamFailure(c *gin.Context, status int, code, message string, retries *int) {
	requestID := integrationRequestID(c)
	log.Printf("[Knowledge] request_id=%q code=%s message=%q", requestID, code, message)
	failure := gin.H{"code": code, "message": message, "request_id": requestID}
	if retries != nil {
		failure["retries"] = *retries
	}
	c.AbortWithStatusJSON(status, gin.H{"error": failure})
}

func terminalKnowledgeUpstreamFailure(err error) bool {
	var network *knowledgeNetworkFailure
	var upstream *upstreamError
	return errors.As(err, &network) || (errors.As(err, &upstream) && upstream.Code == errCodeUpstreamAuth)
}
