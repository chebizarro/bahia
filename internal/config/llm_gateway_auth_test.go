package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func validLLMConfigWithGateway(gateway LLMGatewayEndpointConfig) *Config {
	cfg := Defaults()
	cfg.LLM.Enabled = true
	cfg.LLM.RecoveryPollInterval = time.Second
	cfg.LLM.StaleRunTimeout = time.Minute
	cfg.LLM.ReconcileInterval = time.Second
	cfg.LLM.DefaultGatewayRef = "fleet"
	cfg.LLM.Gateways = map[string]LLMGatewayEndpointConfig{"fleet": gateway}
	return cfg
}

func TestValidateLLMGatewayAuthTokenFile(t *testing.T) {
	valid := validLLMConfigWithGateway(LLMGatewayEndpointConfig{
		BaseURL:       "http://bahia-litellm-adapter:8790",
		AuthTokenFile: "/run/secrets/bahia-litellm-adapter-token",
	})
	if err := valid.validateLLM(); err != nil {
		t.Fatalf("validateLLM() error = %v", err)
	}

	for _, tc := range []struct {
		name    string
		gateway LLMGatewayEndpointConfig
		want    string
	}{
		{
			name: "both token sources",
			gateway: LLMGatewayEndpointConfig{
				BaseURL: "http://gateway:8790", AuthToken: "inline", AuthTokenFile: "/run/secrets/token",
			},
			want: "only one of auth_token or auth_token_file",
		},
		{
			name:    "relative token file",
			gateway: LLMGatewayEndpointConfig{BaseURL: "http://gateway:8790", AuthTokenFile: "secrets/token"},
			want:    "auth_token_file must be an absolute path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validLLMConfigWithGateway(tc.gateway).validateLLM()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateLLM() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGatewayAdminConfigValidatedWithLLMDisabled(t *testing.T) {
	for _, change := range []string{"valid", "backend", "version", "id", "label", "static", "file", "url", "userinfo", "query", "fragment", "timeout"} {
		t.Run(change, func(t *testing.T) {
			cfg := validLLMConfigWithGateway(LLMGatewayEndpointConfig{BaseURL: "https://gateway.internal", AdminCredential: &SystemKeyConfig{KeyID: "fleet", CredentialID: "cred_" + strings.Repeat("a", 64), Version: 1}})
			cfg.LLM.Enabled = false
			cfg.SecretStore.Backend = "signet"
			g := cfg.LLM.Gateways["fleet"]
			switch change {
			case "backend":
				cfg.SecretStore.Backend = ""
			case "version":
				g.AdminCredential.Version = 0
			case "id":
				g.AdminCredential.CredentialID = "not-a-signet-id"
			case "label":
				g.AdminCredential.KeyID = "fleet/suffix"
			case "static":
				g.AuthToken = "not-allowed"
			case "file":
				g.AuthTokenFile = "/run/secret"
			case "url":
				g.BaseURL = "ws://gateway.internal"
			case "userinfo":
				g.BaseURL = "https://user:secret@gateway.internal"
			case "query":
				g.BaseURL += "?token=secret"
			case "fragment":
				g.BaseURL += "#secret"
			case "timeout":
				g.Timeout = -time.Second
			}
			cfg.LLM.Gateways["fleet"] = g
			err := cfg.validateLLM()
			if change == "valid" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("unsafe config accepted while LLM disabled")
			}
		})
	}
}

func TestValidateLLMDefaultGatewayRef(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, tc := range []struct {
			name, ref, want string
			unknown         bool
		}{
			{name: "exact", ref: "fleet", want: "fleet"},
			{name: "padded", ref: " \tfleet\n ", want: "fleet"},
			{name: "empty"},
			{name: "whitespace", ref: " \t\n "},
			{name: "unknown", ref: " \tmissing\n ", unknown: true},
		} {
			t.Run(fmt.Sprintf("enabled=%t/%s", enabled, tc.name), func(t *testing.T) {
				gateway := LLMGatewayEndpointConfig{BaseURL: "https://gateway.internal", AdminCredential: &SystemKeyConfig{KeyID: "fleet", CredentialID: "cred_" + strings.Repeat("a", 64), Version: 1}}
				cfg := validLLMConfigWithGateway(gateway)
				cfg.SecretStore.Backend = "signet"
				cfg.LLM.Enabled = enabled
				cfg.LLM.DefaultGatewayRef = tc.ref
				if tc.unknown {
					require.ErrorContains(t, cfg.validateLLM(), `llm.default_gateway_ref "missing" is not configured`)
					return
				}
				require.NoError(t, cfg.validateLLM())
				require.Equal(t, tc.want, cfg.LLM.DefaultGatewayRef)
				require.Equal(t, map[string]LLMGatewayEndpointConfig{"fleet": gateway}, cfg.LLM.Gateways)
				require.NoError(t, cfg.validateLLM())
				require.Equal(t, tc.want, cfg.LLM.DefaultGatewayRef)
			})
		}
	}
}

func TestLoadLLMDefaultGatewayRef(t *testing.T) {
	for _, loader := range []struct {
		name string
		load func(string) (*Config, error)
	}{{"Load", Load}, {"LoadReadOnly", LoadReadOnly}} {
		for _, enabled := range []bool{false, true} {
			for _, tc := range []struct {
				name, ref, want string
				unknown         bool
			}{
				{name: "padded", ref: " \tfleet\n ", want: "fleet"},
				{name: "empty"},
				{name: "whitespace", ref: " \t\n "},
				{name: "unknown", ref: " missing ", unknown: true},
			} {
				t.Run(fmt.Sprintf("%s/enabled=%t/%s", loader.name, enabled, tc.name), func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "config.yaml")
					content := fmt.Sprintf("dev_mode: true\nllm:\n  enabled: %t\n  default_gateway_ref: %q\n  gateways:\n    fleet:\n      base_url: https://gateway.internal\n", enabled, tc.ref)
					require.NoError(t, os.WriteFile(path, []byte(content), 0600))
					cfg, err := loader.load(path)
					if tc.unknown {
						require.ErrorContains(t, err, `llm.default_gateway_ref "missing" is not configured`)
					} else {
						require.NoError(t, err)
						require.Equal(t, tc.want, cfg.LLM.DefaultGatewayRef)
						require.NoError(t, cfg.Validate())
						require.Equal(t, tc.want, cfg.LLM.DefaultGatewayRef)
					}
					after, err := os.ReadFile(path)
					require.NoError(t, err)
					require.Equal(t, content, string(after))
				})
			}
		}
	}
}
