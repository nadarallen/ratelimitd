package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nadarallen/ratelimitd/ratelimit"
)

func TestLoadExampleConfig(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "ratelimitd.example.yaml")
	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load example config: %v", err)
	}
	if len(cfg.Policies) != 3 {
		t.Fatalf("expected 3 policies, got %d", len(cfg.Policies))
	}
	limits, err := cfg.Limits()
	if err != nil {
		t.Fatalf("Limits: %v", err)
	}
	if len(limits) != 3 {
		t.Fatalf("expected 3 limits, got %d", len(limits))
	}
	if limits["api-default"].Algorithm != ratelimit.GCRA {
		t.Fatalf("unexpected algorithm for api-default: %q", limits["api-default"].Algorithm)
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "valid.yaml"), nil)
	if err != nil {
		t.Fatalf("Load valid.yaml: %v", err)
	}
	if cfg.Server.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.Server.HTTPAddr)
	}
	if cfg.Server.GRPCAddr != ":9090" {
		t.Errorf("GRPCAddr = %q, want :9090", cfg.Server.GRPCAddr)
	}
	if cfg.Server.ShutdownTimeout != 8*time.Second {
		t.Errorf("ShutdownTimeout = %s, want 8s", cfg.Server.ShutdownTimeout)
	}
	if cfg.Backend.Redis.Timeout != 50*time.Millisecond {
		t.Errorf("Redis.Timeout = %s, want 50ms", cfg.Backend.Redis.Timeout)
	}
	if cfg.OnBackendError != "allow" {
		t.Errorf("OnBackendError = %q, want allow", cfg.OnBackendError)
	}
}

func TestEnvOverrides(t *testing.T) {
	//nolint:gosec // G101: synthetic test fixtures, not real credentials
	env := map[string]string{
		"RATELIMITD_HTTP_ADDR":      "127.0.0.1:18080",
		"RATELIMITD_GRPC_ADDR":      "127.0.0.1:19090",
		"RATELIMITD_REDIS_ADDR":     "redis.internal:6380",
		"RATELIMITD_REDIS_PASSWORD": "test-redis-secret-value",
		"RATELIMITD_API_TOKEN":      "test-api-token-value",
	}
	cfg, err := Load(filepath.Join("testdata", "valid.yaml"), func(k string) string {
		return env[k]
	})
	if err != nil {
		t.Fatalf("Load with env: %v", err)
	}
	if cfg.Server.HTTPAddr != env["RATELIMITD_HTTP_ADDR"] {
		t.Errorf("HTTPAddr = %q, want %q", cfg.Server.HTTPAddr, env["RATELIMITD_HTTP_ADDR"])
	}
	if cfg.Server.GRPCAddr != env["RATELIMITD_GRPC_ADDR"] {
		t.Errorf("GRPCAddr = %q, want %q", cfg.Server.GRPCAddr, env["RATELIMITD_GRPC_ADDR"])
	}
	if cfg.Backend.Redis.Addr != env["RATELIMITD_REDIS_ADDR"] {
		t.Errorf("Redis.Addr = %q, want %q", cfg.Backend.Redis.Addr, env["RATELIMITD_REDIS_ADDR"])
	}
	if cfg.Backend.Redis.Password != env["RATELIMITD_REDIS_PASSWORD"] {
		t.Errorf("Redis.Password = %q, want %q", cfg.Backend.Redis.Password, env["RATELIMITD_REDIS_PASSWORD"])
	}
	if cfg.Server.APIToken != env["RATELIMITD_API_TOKEN"] {
		t.Errorf("APIToken = %q, want %q", cfg.Server.APIToken, env["RATELIMITD_API_TOKEN"])
	}
}

func TestAPITokenRejectsSurroundingWhitespace(t *testing.T) {
	tests := []struct {
		name     string
		apiValue string
	}{
		{name: "leading space", apiValue: " value"},
		{name: "trailing space", apiValue: "value "},
		{name: "leading tab", apiValue: "\tvalue"},
		{name: "trailing tab", apiValue: "value\t"},
		{name: "leading newline", apiValue: "\nvalue"},
		{name: "trailing newline", apiValue: "value\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(filepath.Join("testdata", "valid.yaml"), func(name string) string {
				if name == "RATELIMITD_API_TOKEN" {
					return tt.apiValue
				}
				return ""
			})
			if err == nil {
				t.Fatal("Load accepted API token with surrounding whitespace")
			}
			for _, want := range []string{"server.api_token", "RATELIMITD_API_TOKEN"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err.Error(), want)
				}
			}
			if strings.Contains(err.Error(), tt.apiValue) {
				t.Fatalf("error contains API token value")
			}
		})
	}
}

func TestValidateErrors(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		yaml    string
		wantSub string
	}{
		{
			name:    "duplicate policy",
			file:    filepath.Join("testdata", "dup_policy.yaml"),
			wantSub: "duplicate policy",
		},
		{
			name:    "unknown algorithm",
			file:    filepath.Join("testdata", "bad_algo.yaml"),
			wantSub: "unknown algorithm",
		},
		{
			name:    "invalid name",
			file:    filepath.Join("testdata", "bad_name.yaml"),
			wantSub: "invalid name",
		},
		{
			name: "unknown YAML field",
			yaml: `
unknown_top_field: 123
policies:
  - name: ok
    algorithm: gcra
    rate: 10
    period: 1s
`,
			wantSub: "not found",
		},
		{
			name: "invalid limit",
			yaml: `
policies:
  - name: bad-rate
    algorithm: gcra
    rate: 0
    period: 1s
`,
			wantSub: "invalid limit",
		},
		{
			name: "bad on_backend_error",
			yaml: `
on_backend_error: ignore
policies:
  - name: ok
    algorithm: gcra
    rate: 10
    period: 1s
`,
			wantSub: "on_backend_error",
		},
		{
			name: "zero policies",
			yaml: `
backend:
  type: memory
policies: []
`,
			wantSub: "at least one policy",
		},
		{
			name: "multiple YAML documents",
			yaml: `
backend:
  type: memory
policies:
  - name: ok
    algorithm: gcra
    rate: 10
    period: 1s
---
on_backend_error: deny
`,
			wantSub: "multiple YAML documents",
		},
		{
			name: "negative memory max_keys",
			yaml: `
backend:
  type: memory
  memory:
    max_keys: -1
policies:
  - name: ok
    algorithm: gcra
    rate: 10
    period: 1s
`,
			wantSub: "max_keys",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.file
			if path == "" {
				path = filepath.Join(t.TempDir(), "cfg.yaml")
				if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Load(path, nil)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestPasswordNotInYAML(t *testing.T) {
	yamlContent := `
backend:
  type: redis
  redis:
    addr: "localhost:6379"
    password: "not-allowed-in-yaml"
policies:
  - name: ok
    algorithm: gcra
    rate: 10
    period: 1s
`
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, nil); err == nil {
		t.Fatal("expected Load to reject password field in YAML")
	}
}
