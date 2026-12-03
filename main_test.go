package main

import (
	"html/template"
	"strings"
	"testing"

	"weknora-tokendance/config"
	"weknora-tokendance/pkg/web"
)

func mustNavTemplate(t *testing.T) *template.Template {
	t.Helper()
	content, err := web.AdminFS.ReadFile("nav.html")
	if err != nil {
		t.Fatalf("read embedded nav.html: %v", err)
	}
	tmpl, err := template.New("nav").Parse(string(content))
	if err != nil {
		t.Fatalf("parse nav template: %v", err)
	}
	return tmpl
}

func TestRenderNavPage_AllConfigured(t *testing.T) {
	cfg := &config.Config{}
	cfg.Admin.Nav = config.NavConfig{
		LLMGatewayURL: "https://opc-litellm.benlai.com",
		MCPAdminURL:   "https://opc-mcp-admin.benlai.com",
		MCPGatewayURL: "https://opc-mcp-admin.benlai.com/mcp-gateway",
		KnowledgeURL:  "https://aiwork.benlai.com",
		LangfuseURL:   "https://langfuse.tokendance.sh",
		DeployPath:    "/admin/deploy",
	}

	out, err := renderNavPage(mustNavTemplate(t), cfg)
	if err != nil {
		t.Fatalf("renderNavPage: %v", err)
	}
	page := string(out)

	if strings.Contains(page, "{{") {
		t.Errorf("rendered page contains unresolved template actions")
	}
	for _, want := range []string{
		`href="https://opc-litellm.benlai.com"`,
		`href="https://opc-mcp-admin.benlai.com"`,
		`href="https://opc-mcp-admin.benlai.com/mcp-gateway"`,
		`href="https://aiwork.benlai.com"`,
		`href="https://langfuse.tokendance.sh"`,
		`href="/admin/deploy"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("rendered page missing %s", want)
		}
	}
	// 5 张平台组件卡片 + 1 张可观测性卡片
	if !strings.Contains(page, `border-indigo-200">5<`) {
		t.Errorf("platform count badge not rendered as 5")
	}
	if !strings.Contains(page, `border-rose-200">1<`) {
		t.Errorf("observability count badge not rendered as 1")
	}
}

func TestRenderNavPage_PartialOverridesKeepDefaults(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{ExternalBaseURL: "https://aiwork.banlai.com"},
	}
	cfg.Admin.Nav = config.NavConfig{
		KnowledgeURL: "https://custom-knowledge.example.com",
	}

	out, err := renderNavPage(mustNavTemplate(t), cfg)
	if err != nil {
		t.Fatalf("renderNavPage: %v", err)
	}
	page := string(out)

	if strings.Contains(page, "{{") {
		t.Errorf("rendered page contains unresolved template actions")
	}
	for _, want := range []string{
		`href="https://opc-litellm.benlai.com"`,
		`href="https://opc-mcp-admin.benlai.com"`,
		`href="https://custom-knowledge.example.com"`,
		`href="/admin/deploy"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("rendered page missing %s", want)
		}
	}
	if strings.Contains(page, "Langfuse") || strings.Contains(page, "可观测性") {
		t.Errorf("unconfigured Langfuse should not be rendered")
	}
	if got := strings.Count(page, `href="https://opc-mcp-admin.benlai.com"`); got != 2 {
		t.Errorf("MCP admin and gateway links = %d, want 2", got)
	}
	if !strings.Contains(page, `border-indigo-200">5<`) {
		t.Errorf("platform count badge not rendered as 5")
	}
}

func TestRenderNavPage_NoneConfiguredUsesDefaultsAndUnifiedLayout(t *testing.T) {
	cfg := &config.Config{}

	out, err := renderNavPage(mustNavTemplate(t), cfg)
	if err != nil {
		t.Fatalf("renderNavPage: %v", err)
	}
	page := string(out)

	if strings.Contains(page, "{{") {
		t.Errorf("rendered page contains unresolved template actions")
	}
	for _, want := range []string{
		"系统导航",
		"同步控制台",
		"平台组件",
		`href="https://opc-litellm.benlai.com"`,
		`href="https://opc-mcp-admin.benlai.com"`,
		`href="/admin/deploy"`,
		`href="https://shtokendance.benlai.com/"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("default nav page missing %q", want)
		}
	}
	if strings.Contains(page, "Langfuse") || strings.Contains(page, "可观测性") || strings.Contains(page, "langfuse.tokendance.sh") {
		t.Errorf("default nav page should not render Langfuse")
	}
	if !strings.Contains(page, "<aside") || !strings.Contains(page, "部署治理") {
		t.Errorf("nav.html should use the unified left navigation")
	}
	adminHTML, err := web.AdminFS.ReadFile("admin.html")
	if err != nil {
		t.Fatalf("read embedded admin.html: %v", err)
	}
	if !strings.Contains(string(adminHTML), "<aside") || !strings.Contains(string(adminHTML), "部署治理") {
		t.Errorf("admin.html should use the unified left navigation")
	}
}

func TestRenderNavPage_EnvLabelCodeOPCAndDisableSentinel(t *testing.T) {
	cfg := &config.Config{}
	cfg.Admin.Nav = config.NavConfig{
		EnvLabel:      "测试",
		LLMGatewayURL: "http://10.101.102.116:3004",
		MCPAdminURL:   "http://10.101.102.116:3005",
		MCPGatewayURL: "off",
		KnowledgeURL:  "https://shtokendance.benlai.com",
		LangfuseURL:   "-",
		DeployPath:    "/admin/deploy",
		CodeOPCURL:    "http://10.101.102.116:3080",
	}

	out, err := renderNavPage(mustNavTemplate(t), cfg)
	if err != nil {
		t.Fatalf("renderNavPage: %v", err)
	}
	page := string(out)

	if strings.Contains(page, "{{") {
		t.Errorf("rendered page contains unresolved template actions")
	}
	if !strings.Contains(page, ">测试<") {
		t.Errorf("rendered page missing custom env label 测试")
	}
	if !strings.Contains(page, `href="http://10.101.102.116:3080"`) {
		t.Errorf("rendered page missing CodeOPC link")
	}
	if strings.Contains(page, "MCP Gateway") {
		t.Errorf("disabled MCPGatewayURL should not be rendered")
	}
	if strings.Contains(page, "Langfuse") || strings.Contains(page, "可观测性") {
		t.Errorf("disabled LangfuseURL should hide Langfuse and empty group")
	}
	if !strings.Contains(page, `border-indigo-200">5<`) {
		t.Errorf("platform count badge should be 5 when MCPGateway is off and CodeOPC is enabled")
	}
}

func TestRenderNavPage_CustomItemsOverride(t *testing.T) {
	cfg := &config.Config{}
	cfg.Admin.Nav = config.NavConfig{
		Items: []config.NavItemConfig{
			{
				Group:       "自定义分组",
				Title:       "内部监控",
				Description: "Grafana 监控面板",
				URL:         "https://grafana.example.com",
				Icon:        "📊",
				Badge:       "内网",
				Color:       "indigo",
			},
		},
	}

	out, err := renderNavPage(mustNavTemplate(t), cfg)
	if err != nil {
		t.Fatalf("renderNavPage: %v", err)
	}
	page := string(out)

	for _, want := range []string{
		"自定义分组",
		"内部监控",
		"Grafana 监控面板",
		`href="https://grafana.example.com"`,
		"内网",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("custom nav page missing %q", want)
		}
	}
	if strings.Contains(page, "LLM Gateway Admin") {
		t.Errorf("custom items should replace default cards")
	}
}

func TestAdminUsesOPCBrand(t *testing.T) {
	content, err := web.AdminFS.ReadFile("admin.html")
	if err != nil {
		t.Fatalf("read embedded admin.html: %v", err)
	}
	page := string(content)
	if !strings.Contains(page, ">OPC系统配置后台</div>") {
		t.Errorf("admin.html should use the OPC system configuration brand")
	}
	if strings.Contains(page, ">WeKnora</div>") {
		t.Errorf("admin.html should not use the legacy WeKnora brand")
	}
}

func TestSystemNavigationIsInWorkspaceSection(t *testing.T) {
	for _, name := range []string{"admin.html", "deploy_admin.html", "workopc_admin.html", "nav.html"} {
		t.Run(name, func(t *testing.T) {
			content, err := web.AdminFS.ReadFile(name)
			if err != nil {
				t.Fatalf("read embedded %s: %v", name, err)
			}
			page := string(content)
			if got := strings.Count(page, `href="/admin/nav"`); got != 1 {
				t.Fatalf("system navigation links = %d, want 1", got)
			}
			workspace := strings.Index(page, ">工作台</h2>")
			governance := strings.Index(page, ">部署治理</h2>")
			navigation := strings.Index(page, `href="/admin/nav"`)
			if workspace < 0 || governance < 0 || navigation < workspace || navigation > governance {
				t.Errorf("system navigation should be between 工作台 and 部署治理")
			}
			if strings.Contains(page, ">其他</h2>") {
				t.Errorf("legacy bottom navigation section is still present")
			}
		})
	}
}
