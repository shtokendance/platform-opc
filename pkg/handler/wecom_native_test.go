package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/authz"
	"weknora-tokendance/pkg/model"
	"weknora-tokendance/pkg/syncservice"
	"weknora-tokendance/pkg/wecom"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

type customerWeCom struct{ detail wecom.UserDetail }

func (w customerWeCom) GetUserInfoByCode(string) (*wecom.OAuthUserResponse, error) {
	return &wecom.OAuthUserResponse{UserID: w.detail.UserID}, nil
}
func (w customerWeCom) GetUserDetailByID(string) (*wecom.UserDetail, error) {
	return &w.detail, nil
}

func TestCustomerWeComCodeDefaultDepartment(t *testing.T) {
	t.Setenv("WORK_JWT_SECRET", "customer-test-work-jwt-secret")
	for _, tc := range []struct {
		name      string
		tenant    uint64
		admins    []string
		wantCode  string
		wantName  string
		wantAdmin bool
	}{
		{"configured administrator", 10001, []string{"another", "jon.long"}, "10001", "公共工作区", true},
		{"ordinary member", 10001, []string{"Jon.Long"}, "10001", "公共工作区", false},
		{"other tenant", 10002, []string{"jon.long"}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := setupIntegrationTest(t, newFakeAccountCenter(t), &fakeWecomIdentity{})
			cfg := &config.Config{
				GraphQL: config.GraphQLConfig{Mode: "wecom"},
				Server:  config.ServerConfig{ExternalBaseURL: "http://127.0.0.1:3002"},
				WeCom:   config.WeComConfig{CorpID: testCorpID},
				WeKnora: config.WeKnoraConfig{RootTenantID: tc.tenant},
				Code:    config.CodeConfig{DefaultWorkspaceAdminUserIDs: tc.admins},
				Auth:    config.AuthConfig{Key: testAuthKey},
			}
			wk := customerWeCom{wecom.UserDetail{UserID: "jon.long", Status: 1}}
			h := NewHandler(cfg, wk, nil, nil, nil, s)
			r := gin.New()
			r.GET("/wecom/callback", h.OAuthCallback)
			res := httptest.NewRecorder()
			r.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/wecom/callback?code=test&state=code-desktop", nil))
			if res.Code != http.StatusFound {
				t.Fatalf("OAuth callback: %d %s", res.Code, res.Body)
			}
			location, err := url.Parse(res.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			claims := jwt.MapClaims{}
			_, err = jwt.ParseWithClaims(location.Query().Get("token"), claims, func(*jwt.Token) (any, error) {
				return []byte(resolveCodeJWTSecret(cfg)), nil
			}, jwt.WithValidMethods([]string{"HS256"}))
			if err != nil {
				t.Fatal(err)
			}
			if claims["dept_code"] != tc.wantCode || claims["dept_name"] != tc.wantName || claims["is_dept_manager"] != tc.wantAdmin {
				t.Fatalf("department = %v %v, admin = %v", claims["dept_code"], claims["dept_name"], claims["is_dept_manager"])
			}
			for _, benlaiKey := range []string{"user_mobile", "user_sysno", "user_name", "employee_id", "user_email"} {
				if _, exists := claims[benlaiKey]; exists {
					t.Fatalf("native wecom mode must not inject Benlai claim %q (claims=%v)", benlaiKey, claims)
				}
			}

			integration := NewIntegrationHandler(cfg, wk, nil, s, nil)
			r.POST("/integration/v1/auth/authorize", integration.Authorize)
			r.GET("/integration/v1/auth/callback", integration.Callback)
			r.POST("/integration/v1/auth/token", integration.Token)
			_, code := authorizeCallbackChain(t, r, clientWorkDesktop, "http://127.0.0.1:5173/callback", "native-state", pkceChallenge(testVerifier), "native-device")
			response := doPostJSON(t, r, "/integration/v1/auth/token", tokenBody(code, clientWorkDesktop, "native-device", audienceWork), nil)
			if response.Code != http.StatusOK {
				t.Fatalf("WorkOPC token: %d %s", response.Code, response.Body)
			}
			body := decodeBody(t, response)
			workClaims, err := parseJWTWithSecret(body["access_token"].(string), "customer-test-work-jwt-secret")
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"wecom_id", "email", "name", "dept_code", "dept_name"} {
				if workClaims[key] != claims[key] || body[key] != claims[key] {
					t.Errorf("WorkOPC %s = %v (JWT) / %v (response), want %v (CodeOPC)", key, workClaims[key], body[key], claims[key])
				}
			}
		})
	}
}

func TestCustomerWeComOIDCWithoutContactFields(t *testing.T) {
	_, s := setupIntegrationTest(t, newFakeAccountCenter(t), &fakeWecomIdentity{})
	cfg := &config.Config{
		GraphQL: config.GraphQLConfig{Mode: "wecom"},
		WeKnora: config.WeKnoraConfig{BaseURL: "http://weknora.internal", RootTenantID: 10001},
		WeCom:   config.WeComConfig{CorpID: testCorpID},
		Auth:    config.AuthConfig{Key: testAuthKey},
		OIDC:    config.OIDCConfig{ClientID: testOIDCClientID, ClientSecret: testOIDCClientSecret},
	}
	if err := s.DB().Create(&model.WeKnoraTenant{ID: 10001, Name: "Root", Status: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	wk := &customerWeCom{wecom.UserDetail{UserID: "employee", Name: "员工", Status: 1}}
	h := NewHandler(cfg, wk, nil, nil, nil, s)
	r := gin.New()
	r.POST("/oidc/token", h.OIDCToken)
	r.GET("/oidc/userinfo", h.OIDCUserInfo)

	login := func(code string) string {
		t.Helper()
		response := doPostForm(t, r, "/oidc/token", oidcTokenForm(code), nil)
		if response.Code != http.StatusOK {
			t.Fatalf("OIDC token: %d %s", response.Code, response.Body)
		}
		token := decodeBody(t, response)["access_token"].(string)
		info := doGet(t, r, "/oidc/userinfo", map[string]string{"Authorization": "Bearer " + token})
		if info.Code != http.StatusOK {
			t.Fatalf("OIDC userinfo: %d %s", info.Code, info.Body)
		}
		claims := decodeBody(t, info)
		email, _ := claims["email"].(string)
		if claims["sub"] != "employee" || !strings.HasSuffix(email, "@wecom.invalid") {
			t.Fatalf("unexpected OIDC claims: %+v", claims)
		}
		return email
	}
	email := login("first-code")
	wk.detail.BizMail = "employee@customer.example"
	if got := login("second-code"); got != email {
		t.Fatalf("repeat login email = %q, want %q", got, email)
	}
	var count int64
	if err := s.DB().Model(&model.WeKnoraUser{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("user count %d, err %v", count, err)
	}
	var user model.WeKnoraUser
	if err := s.DB().First(&user).Error; err != nil || user.TenantID != 10001 {
		t.Fatalf("user tenant = %d, err = %v", user.TenantID, err)
	}
	role, err := s.GetTenantMembershipRole(context.Background(), user.ID, 10001)
	if err != nil || role != "contributor" {
		t.Fatalf("root membership role = %q, err = %v", role, err)
	}
	wk.detail.Status = 2
	response := doPostForm(t, r, "/oidc/token", oidcTokenForm("inactive-code"), nil)
	if response.Code != http.StatusBadRequest || decodeBody(t, response)["error"] != "invalid_grant" {
		t.Fatalf("inactive employee token: %d %s", response.Code, response.Body)
	}
}

func TestCustomerWeComOIDCAndWorkShareOneIdentity(t *testing.T) {
	_, s := setupIntegrationTest(t, newFakeAccountCenter(t), &fakeWecomIdentity{})
	cfg := &config.Config{
		GraphQL: config.GraphQLConfig{Mode: "wecom"},
		Server:  config.ServerConfig{ExternalBaseURL: "http://127.0.0.1:3002"},
		WeKnora: config.WeKnoraConfig{BaseURL: "http://weknora.internal"},
		WeCom:   config.WeComConfig{CorpID: testCorpID},
		Sync:    config.SyncConfig{FallbackEmailDomain: "customer.example"},
		Auth:    config.AuthConfig{Key: testAuthKey},
		OIDC:    config.OIDCConfig{ClientID: testOIDCClientID, ClientSecret: testOIDCClientSecret},
	}
	wk := customerWeCom{wecom.UserDetail{UserID: "employee", Name: "员工", Mobile: "13800138000", Status: 1}}
	h := NewHandler(cfg, wk, nil, nil, nil, s)
	r := gin.New()
	r.POST("/oidc/token", h.OIDCToken)
	r.GET("/oidc/userinfo", h.OIDCUserInfo)
	response := doPostForm(t, r, "/oidc/token", oidcTokenForm("customer-code"), nil)
	if response.Code != http.StatusOK {
		t.Fatalf("OIDC token: %d %s", response.Code, response.Body)
	}
	info := decodeBody(t, response)
	claims := doGet(t, r, "/oidc/userinfo", map[string]string{"Authorization": "Bearer " + info["access_token"].(string)})
	if claims.Code != http.StatusOK || decodeBody(t, claims)["email"] != "13800138000@customer.example" {
		t.Fatalf("userinfo: %d %s", claims.Code, claims.Body)
	}
	ih := NewIntegrationHandler(cfg, wk, nil, s, nil)
	r.POST("/integration/v1/auth/authorize", ih.Authorize)
	r.GET("/integration/v1/auth/callback", ih.Callback)
	r.POST("/integration/v1/auth/token", ih.Token)
	_, code := authorizeCallbackChain(t, r, clientWorkDesktop, "http://127.0.0.1:5173/callback", "customer-state", pkceChallenge(testVerifier), "customer-device")
	work := doPostJSON(t, r, "/integration/v1/auth/token", tokenBody(code, clientWorkDesktop, "customer-device", audienceWork), nil)
	if work.Code != http.StatusOK {
		t.Fatalf("WorkOPC token: %d %s", work.Code, work.Body)
	}
	link, err := ih.resolveLoginIdentity(context.Background(), "employee")
	if err != nil {
		t.Fatal(err)
	}
	var user model.WeKnoraUser
	if err := s.DB().First(&user, "id = ?", link.KnowledgeUserID).Error; err != nil {
		t.Fatal(err)
	}
	if user.TenantID != 0 || user.IsSystemAdmin || user.CanAccessAllTenants || user.Email != "13800138000@customer.example" {
		t.Fatalf("unexpected provisioned user: %+v", user)
	}
	var count int64
	if err := s.DB().Model(&model.WeKnoraUser{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("user count %d, err %v", count, err)
	}
	if err := s.DB().Create(&model.WeKnoraTenant{ID: 123, Name: "Customer workspace", Status: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureTenantMembership(context.Background(), user.ID, 123, "viewer"); err != nil {
		t.Fatal(err)
	}
	entitlements, err := authz.EffectiveSpaceEntitlements(context.Background(), s, link)
	if err != nil || len(entitlements) != 1 || entitlements[0].TenantID != "123" || entitlements[0].Capability != "" {
		t.Fatalf("expected only the manually assigned space, entitlements=%+v, err=%v", entitlements, err)
	}
}

func TestCustomerWeComDisablesOrganizationSync(t *testing.T) {
	svc := syncservice.NewService(&config.Config{GraphQL: config.GraphQLConfig{Mode: "wecom"}}, nil, nil, nil)
	if _, err := svc.Run(context.Background(), "full", "", "test", "admin", "v1"); err != syncservice.ErrDisabled {
		t.Fatalf("sync run: %v", err)
	}
	if _, err := svc.Retry(context.Background(), "old-run"); err != syncservice.ErrDisabled {
		t.Fatalf("sync retry: %v", err)
	}
}

func TestCustomerWeComRejectsExistingUnlinkedEmailAndInactiveEmployee(t *testing.T) {
	for _, status := range []int{1, 2} {
		t.Run(map[int]string{1: "existing email", 2: "inactive employee"}[status], func(t *testing.T) {
			_, s := setupIntegrationTest(t, newFakeAccountCenter(t), &fakeWecomIdentity{})
			if err := s.DB().Create(&model.WeKnoraUser{ID: "existing", Username: "admin", Email: "admin@customer.example", PasswordHash: "hash", IsActive: true, IsSystemAdmin: true}).Error; err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{GraphQL: config.GraphQLConfig{Mode: "wecom"}, WeCom: config.WeComConfig{CorpID: testCorpID}}
			wk := customerWeCom{wecom.UserDetail{UserID: "employee", BizMail: "admin@customer.example", Status: status}}
			ih := NewIntegrationHandler(cfg, wk, nil, s, nil)
			if link, err := ih.resolveLoginIdentity(context.Background(), "employee"); err == nil || link != nil {
				t.Fatalf("unexpected link %+v, err %v", link, err)
			}
		})
	}
}
