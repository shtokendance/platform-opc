package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
)

type knowledgeTestTransport func(*http.Request) (*http.Response, error)

func (f knowledgeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKnowledgeRetrySharesThreeRetriesAndReplaysSearchBody(t *testing.T) {
	calls := 0
	u := newKnowledgeUpstream("http://knowledge.example.test")
	u.client.Transport = knowledgeTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method == http.MethodPost {
			defer r.Body.Close()
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"query_text":"question"}` {
				t.Fatalf("search body = %s, %v", body, err)
			}
		}
		if calls == 2 {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":[]}`))}, nil
		}
		return nil, syscall.ECONNRESET
	})
	ctx, cancel := knowledgeRetryContext(context.Background())
	defer cancel()
	if _, err := u.hybridSearch(ctx, "token", "1001", "kb", map[string]interface{}{"query_text": "question"}); err != nil {
		t.Fatal(err)
	}
	_, err := u.getKnowledge(ctx, "token", "1001", "doc")
	var failure *knowledgeNetworkFailure
	if calls != 5 || !errors.As(err, &failure) || failure.retries != 3 || failure.code != errCodeUpstreamNetwork {
		t.Fatalf("calls=%d failure=%+v err=%v", calls, failure, err)
	}
}

func TestKnowledgeReadChunkAuthFailureDoesNotRetry(t *testing.T) {
	var paths []string
	u := newKnowledgeUpstream("http://knowledge.example.test")
	u.client.Transport = knowledgeTestTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/api/v1/knowledge/doc" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"data":{"tenant_id":1001,"knowledge_base_id":"kb"}}`))}, nil
		}
		return &http.Response{StatusCode: 401, Body: io.NopCloser(unreadableKnowledgeResponse{t})}, nil
	})
	ctx, cancel := knowledgeRetryContext(context.Background())
	defer cancel()
	data, err := u.readKnowledgeInSpace(ctx, "workspace-token", "1001", "doc", "kb", true)
	var failure *upstreamError
	if len(data) != 0 || len(paths) != 2 || paths[1] != "/api/v1/chunks/doc" || !errors.As(err, &failure) ||
		failure.Code != errCodeUpstreamAuth || !strings.Contains(failure.Message, "read document text") {
		t.Fatalf("calls=%v data=%q err=%v", paths, data, err)
	}
}

type unreadableKnowledgeResponse struct{ t *testing.T }

func (r unreadableKnowledgeResponse) Read([]byte) (int, error) {
	r.t.Fatal("must report the rejected credential as soon as response headers arrive")
	return 0, io.EOF
}
