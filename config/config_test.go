package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfig_AccountCenterMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("graphql:\n  endpoint: http://omni-router.benlai.com/graphql\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACCOUNT_CENTER_MODE", "wecom")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GraphQL.Endpoint != "" || !cfg.GraphQL.UsesNativeWeCom() {
		t.Fatal("expected no GraphQL endpoint in WeCom mode")
	}
	t.Setenv("ACCOUNT_CENTER_MODE", "")
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GraphQL.Endpoint == "" || cfg.GraphQL.UsesNativeWeCom() {
		t.Fatal("expected GraphQL compatibility mode")
	}
	t.Setenv("ACCOUNT_CENTER_MODE", "bad-mode")
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unexpected success for invalid mode")
	}
}

func TestLoadConfig_FallbackEmailDomain(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, env, want string
	}{
		{"default", "", "", "benlai.com"},
		{"yaml", "sync:\n  fallback_email_domain: customer.example\n", "", "customer.example"},
		{"env overrides yaml", "sync:\n  fallback_email_domain: customer.example\n", " COMPANY.EXAMPLE ", "company.example"},
		{"invalid env", "", "https://customer.example", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SYNC_FALLBACK_EMAIL_DOMAIN", tc.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected invalid email domain to be rejected")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Sync.EffectiveFallbackEmailDomain(); got != tc.want {
				t.Fatalf("fallback email domain = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadConfig_SystemAESKey(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
system_aes_key: "0123456789abcdef0123456789abcdef"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads system_aes_key from yaml", func(t *testing.T) {
		t.Setenv("SYSTEM_AES_KEY", "")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.SystemAESKey != "0123456789abcdef0123456789abcdef" {
			t.Errorf("expected 0123456789abcdef0123456789abcdef, got %s", cfg.SystemAESKey)
		}
		key := cfg.GetAESKey()
		if string(key) != "0123456789abcdef0123456789abcdef" {
			t.Errorf("GetAESKey returned incorrect key: %s", string(key))
		}
	})

	t.Run("env SYSTEM_AES_KEY overrides yaml", func(t *testing.T) {
		overrideKey := "12345678901234567890123456789012"
		t.Setenv("SYSTEM_AES_KEY", overrideKey)
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.SystemAESKey != overrideKey {
			t.Errorf("expected env override %s, got %s", overrideKey, cfg.SystemAESKey)
		}
		if string(cfg.GetAESKey()) != overrideKey {
			t.Errorf("expected %s, got %s", overrideKey, string(cfg.GetAESKey()))
		}
	})

	t.Run("GetAESKey returns nil for invalid length", func(t *testing.T) {
		cfg := &Config{SystemAESKey: "short-key"}
		if cfg.GetAESKey() != nil {
			t.Errorf("expected nil for short key, got %v", cfg.GetAESKey())
		}
	})
}

func TestLoadConfig_AppDeploy(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
app_deploy:
  intranet_root_domain: "internal.company.net"
  caprover_url: "http://deploy.internal:3000"
  caprover_password: "initial-password"
  knowledge_base_url: "http://knowledge.internal:8080"
  knowledge_admin_token: "init-token"
  online_resources:
    - id: "pg-shared"
      name: "Shared Postgres"
      type: "postgres"
      description: "Company shared DB"
      env_vars:
        DATABASE_URL: "postgres://user:pass@10.0.0.1:5432/db"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads app_deploy config from yaml", func(t *testing.T) {
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.AppDeploy.IntranetRootDomain != "internal.company.net" {
			t.Errorf("expected internal.company.net, got %s", cfg.AppDeploy.IntranetRootDomain)
		}
		if len(cfg.AppDeploy.OnlineResources) != 1 {
			t.Fatalf("expected 1 online resource, got %d", len(cfg.AppDeploy.OnlineResources))
		}
		if cfg.AppDeploy.OnlineResources[0].ID != "pg-shared" {
			t.Errorf("expected pg-shared, got %s", cfg.AppDeploy.OnlineResources[0].ID)
		}
	})

	t.Run("env overrides app_deploy values", func(t *testing.T) {
		t.Setenv("APP_DEPLOY_INTRANET_ROOT_DOMAIN", "apps.custom.intra")
		t.Setenv("APP_DEPLOY_CAPROVER_URL", "http://custom-deploy:3000")
		t.Setenv("APP_DEPLOY_CAPROVER_PASSWORD", "secret-caprover")
		t.Setenv("APP_DEPLOY_KNOWLEDGE_BASE_URL", "http://custom-knowledge:8080")
		t.Setenv("APP_DEPLOY_KNOWLEDGE_ADMIN_TOKEN", "secret-knowledge-token")

		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.AppDeploy.IntranetRootDomain != "apps.custom.intra" {
			t.Errorf("expected apps.custom.intra, got %s", cfg.AppDeploy.IntranetRootDomain)
		}
		if cfg.AppDeploy.CaproverURL != "http://custom-deploy:3000" {
			t.Errorf("expected http://custom-deploy:3000, got %s", cfg.AppDeploy.CaproverURL)
		}
		if cfg.AppDeploy.CaproverPassword != "secret-caprover" {
			t.Errorf("expected secret-caprover, got %s", cfg.AppDeploy.CaproverPassword)
		}
		if cfg.AppDeploy.KnowledgeBaseURL != "http://custom-knowledge:8080" {
			t.Errorf("expected http://custom-knowledge:8080, got %s", cfg.AppDeploy.KnowledgeBaseURL)
		}
		if cfg.AppDeploy.KnowledgeAdminToken != "secret-knowledge-token" {
			t.Errorf("expected secret-knowledge-token, got %s", cfg.AppDeploy.KnowledgeAdminToken)
		}
	})
}

func TestLoadConfig_StateDB(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
statedb:
  host: "state-db"
  port: 5433
  user: "state-user"
  password: "yaml-state-pass"
  dbname: "custom_state"
  sslmode: "require"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads statedb from yaml", func(t *testing.T) {
		for _, key := range []string{"STATE_DB_HOST", "STATE_DB_PORT", "STATE_DB_USER", "STATE_DB_PASSWORD", "STATE_DB_NAME", "STATE_DB_SSLMODE"} {
			t.Setenv(key, "")
		}
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.StateDB.Host != "state-db" || cfg.StateDB.Port != 5433 || cfg.StateDB.User != "state-user" ||
			cfg.StateDB.Password != "yaml-state-pass" || cfg.StateDB.DBName != "custom_state" || cfg.StateDB.SSLMode != "require" {
			t.Errorf("unexpected statedb config: %+v", cfg.StateDB)
		}
	})

	t.Run("env STATE_DB_* overrides yaml", func(t *testing.T) {
		t.Setenv("STATE_DB_HOST", "env-state-db")
		t.Setenv("STATE_DB_PORT", "5544")
		t.Setenv("STATE_DB_USER", "env-user")
		t.Setenv("STATE_DB_PASSWORD", "env-pass")
		t.Setenv("STATE_DB_NAME", "env_state")
		t.Setenv("STATE_DB_SSLMODE", "disable")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.StateDB.Host != "env-state-db" || cfg.StateDB.Port != 5544 || cfg.StateDB.User != "env-user" ||
			cfg.StateDB.Password != "env-pass" || cfg.StateDB.DBName != "env_state" || cfg.StateDB.SSLMode != "disable" {
			t.Errorf("env override failed: %+v", cfg.StateDB)
		}
	})

	t.Run("dbname defaults to weknora_gateway_state", func(t *testing.T) {
		for _, key := range []string{"STATE_DB_HOST", "STATE_DB_PORT", "STATE_DB_USER", "STATE_DB_PASSWORD", "STATE_DB_NAME", "STATE_DB_SSLMODE"} {
			t.Setenv(key, "")
		}
		emptyPath := filepath.Join(tempDir, "config-empty.yaml")
		if err := os.WriteFile(emptyPath, []byte("server:\n  port: 3002\n"), 0644); err != nil {
			t.Fatalf("failed to write temp config: %v", err)
		}
		cfg, err := LoadConfig(emptyPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.StateDB.DBName != "weknora_gateway_state" {
			t.Errorf("expected default dbname weknora_gateway_state, got %q", cfg.StateDB.DBName)
		}
	})
}

func TestLoadConfig_AuthKey(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
auth:
  key: "yaml-auth-key"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads auth key from yaml", func(t *testing.T) {
		t.Setenv("PLATFORM_AUTH_KEY", "")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Auth.Key != "yaml-auth-key" {
			t.Errorf("expected yaml-auth-key, got %q", cfg.Auth.Key)
		}
	})

	t.Run("env PLATFORM_AUTH_KEY overrides yaml", func(t *testing.T) {
		t.Setenv("PLATFORM_AUTH_KEY", "env-auth-key")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Auth.Key != "env-auth-key" {
			t.Errorf("expected env override env-auth-key, got %q", cfg.Auth.Key)
		}
	})
}

func TestLoadConfig_BridgeKey(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
bridge:
  key: "yaml-bridge-key"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads bridge key from yaml", func(t *testing.T) {
		t.Setenv("PLATFORM_BRIDGE_KEY", "")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Bridge.Key != "yaml-bridge-key" {
			t.Errorf("expected yaml-bridge-key, got %q", cfg.Bridge.Key)
		}
	})

	t.Run("env PLATFORM_BRIDGE_KEY overrides yaml", func(t *testing.T) {
		t.Setenv("PLATFORM_BRIDGE_KEY", "env-bridge-key")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Bridge.Key != "env-bridge-key" {
			t.Errorf("expected env override env-bridge-key, got %q", cfg.Bridge.Key)
		}
	})
}

func TestLoadConfig_OIDC(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
oidc:
  client_id: "yaml-oidc-client"
  client_secret: "yaml-oidc-secret"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads oidc client credentials from yaml", func(t *testing.T) {
		t.Setenv("OIDC_CLIENT_ID", "")
		t.Setenv("OIDC_CLIENT_SECRET", "")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.OIDC.ClientID != "yaml-oidc-client" {
			t.Errorf("expected yaml-oidc-client, got %q", cfg.OIDC.ClientID)
		}
		if cfg.OIDC.ClientSecret != "yaml-oidc-secret" {
			t.Errorf("expected yaml-oidc-secret, got %q", cfg.OIDC.ClientSecret)
		}
	})

	t.Run("env OIDC_CLIENT_ID/OIDC_CLIENT_SECRET overrides yaml", func(t *testing.T) {
		t.Setenv("OIDC_CLIENT_ID", "env-oidc-client")
		t.Setenv("OIDC_CLIENT_SECRET", "env-oidc-secret")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.OIDC.ClientID != "env-oidc-client" {
			t.Errorf("expected env override env-oidc-client, got %q", cfg.OIDC.ClientID)
		}
		if cfg.OIDC.ClientSecret != "env-oidc-secret" {
			t.Errorf("expected env override env-oidc-secret, got %q", cfg.OIDC.ClientSecret)
		}
	})

	t.Run("unconfigured oidc stays empty (endpoints fail closed 501)", func(t *testing.T) {
		t.Setenv("OIDC_CLIENT_ID", "")
		t.Setenv("OIDC_CLIENT_SECRET", "")
		emptyPath := filepath.Join(tempDir, "empty.yaml")
		if err := os.WriteFile(emptyPath, []byte("server:\n  port: 3002\n"), 0644); err != nil {
			t.Fatalf("failed to write temp config: %v", err)
		}
		cfg, err := LoadConfig(emptyPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.OIDC.ClientID != "" || cfg.OIDC.ClientSecret != "" {
			t.Errorf("expected empty oidc config, got %+v", cfg.OIDC)
		}
	})
}

func TestLoadConfig_ServiceTokenEnvOverride(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")
	yamlContent := `
server:
  port: 3002
  service_token: yaml-token
system_aes_key: "0123456789abcdef0123456789abcdef"
`
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	t.Setenv("PLATFORM_SERVICE_TOKEN", "svc-env-token")
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Server.ServiceToken != "svc-env-token" {
		t.Fatalf("service token env override not applied: %q", cfg.Server.ServiceToken)
	}
	// 未设 env 时回落 yaml
	t.Setenv("PLATFORM_SERVICE_TOKEN", "")
	cfg2, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if cfg2.Server.ServiceToken != "yaml-token" {
		t.Fatalf("yaml fallback broken: %q", cfg2.Server.ServiceToken)
	}
}

func TestLoadConfig_MinIOAndMilvus(t *testing.T) {
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.yaml")
	yamlContent := `
server:
  port: 3002
minio:
  endpoint: "minio:9000"
  bucket_name: "weknora"
  access_key_id: "yaml-ak"
  secret_access_key: "yaml-sk"
  use_ssl: false
  path_prefix: "weknora/"
milvus:
  address: "milvus:19530"
  collection: "weknora_embeddings"
  metric_type: "IP"
`
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	t.Run("loads minio and milvus from yaml", func(t *testing.T) {
		t.Setenv("MINIO_ENDPOINT", "")
		t.Setenv("MILVUS_ADDRESS", "")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if cfg.MinIO.Endpoint != "minio:9000" || cfg.MinIO.BucketName != "weknora" || cfg.MinIO.AccessKeyID != "yaml-ak" {
			t.Errorf("unexpected minio config: %+v", cfg.MinIO)
		}
		if cfg.Milvus.Address != "milvus:19530" || cfg.Milvus.Collection != "weknora_embeddings" || cfg.Milvus.MetricType != "IP" {
			t.Errorf("unexpected milvus config: %+v", cfg.Milvus)
		}
	})

	t.Run("env overrides minio and milvus", func(t *testing.T) {
		t.Setenv("MINIO_ENDPOINT", "custom-minio:9000")
		t.Setenv("MINIO_BUCKET_NAME", "custom-bucket")
		t.Setenv("MINIO_ACCESS_KEY_ID", "env-ak")
		t.Setenv("MINIO_SECRET_ACCESS_KEY", "env-sk")
		t.Setenv("MINIO_USE_SSL", "true")
		t.Setenv("MINIO_PATH_PREFIX", "custom-prefix/")
		t.Setenv("MILVUS_ADDRESS", "custom-milvus:19530")
		t.Setenv("MILVUS_COLLECTION", "custom_embeddings")
		t.Setenv("MILVUS_METRIC_TYPE", "L2")

		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if cfg.MinIO.Endpoint != "custom-minio:9000" || cfg.MinIO.BucketName != "custom-bucket" ||
			cfg.MinIO.AccessKeyID != "env-ak" || cfg.MinIO.SecretAccessKey != "env-sk" ||
			!cfg.MinIO.UseSSL || cfg.MinIO.PathPrefix != "custom-prefix/" {
			t.Errorf("minio env override failed: %+v", cfg.MinIO)
		}
		if cfg.Milvus.Address != "custom-milvus:19530" || cfg.Milvus.Collection != "custom_embeddings" || cfg.Milvus.MetricType != "L2" {
			t.Errorf("milvus env override failed: %+v", cfg.Milvus)
		}
	})
}

func TestLoadConfig_AdminNav(t *testing.T) {
	tempDir := t.TempDir()
	yamlContent := `
server:
  port: 3002
admin:
  key: "test-admin-key"
  nav:
    llm_gateway_url: "https://litellm.example.com"
    mcp_admin_url: "https://mcp-admin.example.com"
    mcp_gateway_url: "https://mcp-gateway.example.com"
    knowledge_url: "https://knowledge.example.com"
    langfuse_url: "https://langfuse.example.com"
    deploy_path: "/admin/deploy"
`
	configPath := filepath.Join(tempDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write temp config: %v", err)
	}

	t.Run("loads nav entries from yaml", func(t *testing.T) {
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		nav := cfg.Admin.Nav
		if nav.LLMGatewayURL != "https://litellm.example.com" {
			t.Errorf("llm_gateway_url = %q", nav.LLMGatewayURL)
		}
		if nav.MCPAdminURL != "https://mcp-admin.example.com" {
			t.Errorf("mcp_admin_url = %q", nav.MCPAdminURL)
		}
		if nav.MCPGatewayURL != "https://mcp-gateway.example.com" {
			t.Errorf("mcp_gateway_url = %q", nav.MCPGatewayURL)
		}
		if nav.KnowledgeURL != "https://knowledge.example.com" {
			t.Errorf("knowledge_url = %q", nav.KnowledgeURL)
		}
		if nav.LangfuseURL != "https://langfuse.example.com" {
			t.Errorf("langfuse_url = %q", nav.LangfuseURL)
		}
		if nav.DeployPath != "/admin/deploy" {
			t.Errorf("deploy_path = %q", nav.DeployPath)
		}
	})

	t.Run("env overrides yaml", func(t *testing.T) {
		t.Setenv("NAV_LLM_GATEWAY_URL", "https://litellm-env.example.com")
		t.Setenv("NAV_MCP_ADMIN_URL", "https://mcp-admin-env.example.com")
		t.Setenv("NAV_MCP_GATEWAY_URL", "https://mcp-gateway-env.example.com")
		t.Setenv("NAV_KNOWLEDGE_URL", "https://knowledge-env.example.com")
		t.Setenv("NAV_LANGFUSE_URL", "https://langfuse-env.example.com")
		t.Setenv("NAV_DEPLOY_PATH", "/custom/deploy")
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		nav := cfg.Admin.Nav
		if nav.LLMGatewayURL != "https://litellm-env.example.com" {
			t.Errorf("llm_gateway_url = %q", nav.LLMGatewayURL)
		}
		if nav.MCPAdminURL != "https://mcp-admin-env.example.com" {
			t.Errorf("mcp_admin_url = %q", nav.MCPAdminURL)
		}
		if nav.MCPGatewayURL != "https://mcp-gateway-env.example.com" {
			t.Errorf("mcp_gateway_url = %q", nav.MCPGatewayURL)
		}
		if nav.KnowledgeURL != "https://knowledge-env.example.com" {
			t.Errorf("knowledge_url = %q", nav.KnowledgeURL)
		}
		if nav.LangfuseURL != "https://langfuse-env.example.com" {
			t.Errorf("langfuse_url = %q", nav.LangfuseURL)
		}
		if nav.DeployPath != "/custom/deploy" {
			t.Errorf("deploy_path = %q", nav.DeployPath)
		}
	})

	t.Run("nav absent leaves entries empty", func(t *testing.T) {
		minimalPath := filepath.Join(tempDir, "minimal.yaml")
		if err := os.WriteFile(minimalPath, []byte("server:\n  port: 3002\n"), 0644); err != nil {
			t.Fatalf("failed to write temp config: %v", err)
		}
		cfg, err := LoadConfig(minimalPath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		nav := cfg.Admin.Nav
		if nav.LLMGatewayURL != "" || nav.MCPAdminURL != "" || nav.MCPGatewayURL != "" ||
			nav.KnowledgeURL != "" || nav.LangfuseURL != "" || nav.DeployPath != "" {
			t.Errorf("expected empty nav, got %+v", nav)
		}
	})
}
