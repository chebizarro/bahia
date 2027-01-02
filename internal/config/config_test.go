package config

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
)

func TestSupervisionDefaultsAndValidation(t *testing.T) {
	cfg := Defaults()
	if cfg.Supervision.Enabled || !cfg.Supervision.ObserveOnly || cfg.Supervision.Interval != 30*time.Second || cfg.Supervision.ObservationTimeout != 30*time.Second || cfg.Supervision.MemoryThreshold != 0.9 {
		t.Fatalf("unexpected safe supervision defaults: %+v", cfg.Supervision)
	}
	cfg.Supervision.Enabled = true
	cfg.Supervision.Instances = []SupervisionInstanceConfig{{ServiceID: uuid.NewString(), EnvironmentID: uuid.NewString(), DeploymentUnitID: uuid.NewString(), RuntimeTargetName: "api", SupervisorType: "docker", DesiredRunning: true, RestartMaxAttempts: 3, RestartWindow: time.Hour, BackoffBase: time.Minute, BackoffCap: 10 * time.Minute}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid supervision config: %v", err)
	}
	cfg.Supervision.Interval = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid interval")
	}
	cfg.Supervision.Interval = 30 * time.Second
	cfg.Supervision.ObservationTimeout = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid observation timeout")
	}
}

func TestDefaults(t *testing.T) {
	cfg := Defaults()

	if cfg.Server.Port != 8080 {
		t.Errorf("expected default port 8080, got %d", cfg.Server.Port)
	}

	if cfg.Server.Host != "127.0.0.1" {
		t.Errorf("expected default host 127.0.0.1, got %s", cfg.Server.Host)
	}

	if cfg.DB.Host != "localhost" {
		t.Errorf("expected default DB host localhost, got %s", cfg.DB.Host)
	}

	if cfg.DB.Port != 5432 {
		t.Errorf("expected default DB port 5432, got %d", cfg.DB.Port)
	}

	if cfg.DB.Password != "" {
		t.Error("expected default DB password to be empty")
	}

	if cfg.DB.SSLMode != "require" {
		t.Errorf("expected default SSL mode require, got %s", cfg.DB.SSLMode)
	}
	if cfg.DB.StartupProbeTimeout != 2*time.Second {
		t.Errorf("expected default DB startup probe timeout 2s, got %s", cfg.DB.StartupProbeTimeout)
	}

	if cfg.Reconcile.Interval != 60*time.Second {
		t.Errorf("expected default reconcile interval 60s, got %s", cfg.Reconcile.Interval)
	}

	if !cfg.Reconcile.Enabled {
		t.Error("expected reconcile enabled by default")
	}

	if cfg.Runtime.Type != "docker" {
		t.Errorf("expected default runtime type docker, got %s", cfg.Runtime.Type)
	}
	if cfg.Adoption.Enabled {
		t.Error("expected adoption disabled by default")
	}
	if cfg.DirectRuntime.Enabled {
		t.Error("expected direct runtime actions disabled by default")
	}
	if cfg.Assistant.LLMStreaming {
		t.Error("expected assistant LLM streaming disabled by default")
	}
	if cfg.Nostr.Sidecar.Enabled {
		t.Error("expected relay sidecar disabled by default")
	}
	if cfg.Nostr.Sidecar.ListenAddr != "127.0.0.1:3334" {
		t.Errorf("default sidecar ListenAddr = %q", cfg.Nostr.Sidecar.ListenAddr)
	}
	if len(cfg.Nostr.ContextVMRelays) != 0 {
		t.Errorf("expected no default ContextVM relays, got %v", cfg.Nostr.ContextVMRelays)
	}
	if cfg.Nostr.StaleRunAfter != 5*time.Minute {
		t.Errorf("default Nostr.StaleRunAfter = %v, want 5m", cfg.Nostr.StaleRunAfter)
	}
	if cfg.Nostr.Sidecar.MaxQueryLimit != 2000 {
		t.Errorf("default sidecar MaxQueryLimit = %d", cfg.Nostr.Sidecar.MaxQueryLimit)
	}
	if cfg.Nostr.Sidecar.SubscriberQueueSize != 1024 {
		t.Errorf("default sidecar SubscriberQueueSize = %d, want 1024", cfg.Nostr.Sidecar.SubscriberQueueSize)
	}
	if cfg.SoulFactory.Enabled {
		t.Error("expected SoulFactory disabled by default")
	}
	if cfg.SBOM.Cdxgen.Enabled {
		t.Error("expected cdxgen SBOM generator disabled by default")
	}
	if cfg.SBOM.Cdxgen.BinaryPath != "cdxgen" {
		t.Errorf("expected default cdxgen binary path cdxgen, got %q", cfg.SBOM.Cdxgen.BinaryPath)
	}
	if cfg.DevMode {
		t.Error("expected dev_mode disabled by default")
	}
	if len(cfg.SoulFactory.Relays) != 0 || len(cfg.SoulFactory.AdditionalRelays) != 0 || len(cfg.SoulFactory.NIP05Relays) != 0 {
		t.Errorf("expected default SoulFactory relays to be empty, got relays=%v additional=%v nip05=%v", cfg.SoulFactory.Relays, cfg.SoulFactory.AdditionalRelays, cfg.SoulFactory.NIP05Relays)
	}
	if len(cfg.OCI.AllowAnonymousPullCIDRs) != 0 || len(cfg.OCI.ServiceAccounts) != 0 {
		t.Errorf("expected no default OCI trust grants, got cidrs=%v service_accounts=%v", cfg.OCI.AllowAnonymousPullCIDRs, cfg.OCI.ServiceAccounts)
	}
	if cfg.WorkerPressure.MemoryWarningMinGB != 4 || cfg.WorkerPressure.DiskWarningMinGB != 40 || cfg.WorkerPressure.VRAMWarningMinGB != 4 {
		t.Errorf("worker pressure defaults = %#v", cfg.WorkerPressure)
	}
	if cfg.Loom.CanonicalProjection.Enabled {
		t.Error("expected Loom canonical projection disabled by default")
	}
	if cfg.Loom.CanonicalProjection.AllowRawKeyDev {
		t.Error("expected Loom raw-key projection compatibility disabled by default")
	}
}

func TestDatabaseStartupProbeTimeoutBounds(t *testing.T) {
	for _, invalid := range []time.Duration{-time.Millisecond, 6 * time.Second} {
		cfg := Defaults()
		cfg.DB.StartupProbeTimeout = invalid
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.startup_probe_timeout") {
			t.Fatalf("startup probe timeout %s: got error %v", invalid, err)
		}
	}
}

func TestLoadTelemetryOTLPHTTPProtocol(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.yaml")
	if err := os.WriteFile(path, []byte("telemetry:\n  enabled: true\n  otlp_endpoint: http://collector:4318\n  otlp_protocol: http\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Telemetry.Enabled || cfg.Telemetry.OTLPEndpoint != "http://collector:4318" || cfg.Telemetry.OTLPProtocol != "http" {
		t.Fatalf("OTLP HTTP config = %+v", cfg.Telemetry)
	}
}

func TestIntentDomainDisabledKeyLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "intent-domains.yaml")
	content := "nostr:\n  intent_domains_disabled: [service, policy]\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Nostr.IntentDomainsDisabled; len(got) != 2 || got[0] != "service" || got[1] != "policy" {
		t.Fatalf("disabled domains = %v", got)
	}

}

func TestValidateHiveCIInitiatorSourceProvider(t *testing.T) {
	validConfig := func() *Config {
		cfg := Defaults()
		cfg.HiveCI.Initiator = HiveCIInitiatorConfig{
			Enabled:                 true,
			GiteaBaseURL:            "https://fleet-gitea.example",
			GiteaToken:              "fleet-admin-token",
			MirrorOwner:             "fleet",
			WorkflowPath:            ".gitea/workflows/release.yml",
			SourceProvider:          "github",
			MirrorReadUsername:      "bahia-mirror-reader",
			MirrorReadCredentialRef: "22222222-2222-4222-8222-222222222222",
			RepoAnnouncementAddr:    "30617:" + strings.Repeat("a", 64) + ":repo",
		}
		return cfg
	}

	t.Run("GitHub derives clone URL", func(t *testing.T) {
		if err := validConfig().Validate(); err != nil {
			t.Fatalf("valid GitHub initiator config: %v", err)
		}
	})

	t.Run("private Gitea requires explicit clone and username", func(t *testing.T) {
		cfg := validConfig()
		cfg.HiveCI.Initiator.SourceProvider = " GITEA "
		cfg.HiveCI.Initiator.SourceCloneURL = "https://git.sharegap.net/fleet/private.git"
		cfg.HiveCI.Initiator.SourceAuthUsername = "bahia-mirror"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid private Gitea initiator config: %v", err)
		}
		if cfg.HiveCI.Initiator.SourceProvider != "gitea" {
			t.Fatalf("source provider was not normalized: %q", cfg.HiveCI.Initiator.SourceProvider)
		}
	})

	for _, tc := range []struct {
		name        string
		mutate      func(*Config)
		wantMessage string
	}{
		{name: "missing provider", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.SourceProvider = "" }, wantMessage: "source_provider"},
		{name: "unsupported provider", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.SourceProvider = "auto" }, wantMessage: "source_provider"},
		{name: "Gitea clone URL", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.SourceProvider = "gitea" }, wantMessage: "source_clone_url"},
		{name: "Gitea username", mutate: func(cfg *Config) {
			cfg.HiveCI.Initiator.SourceProvider = "gitea"
			cfg.HiveCI.Initiator.SourceCloneURL = "https://git.example/private/repo.git"
		}, wantMessage: "source_auth_username"},
		{name: "GitHub username ambiguity", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.SourceAuthUsername = "unused" }, wantMessage: "source_auth_username"},
		{name: "missing mirror-read username", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.MirrorReadUsername = "" }, wantMessage: "mirror_read_username"},
		{name: "missing mirror-read credential ref", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.MirrorReadCredentialRef = "" }, wantMessage: "mirror_read_credential_ref"},
		{name: "invalid mirror-read credential ref", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.MirrorReadCredentialRef = "not-a-uuid" }, wantMessage: "mirror_read_credential_ref"},
		{name: "zero mirror-read credential ref", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.MirrorReadCredentialRef = uuid.Nil.String() }, wantMessage: "mirror_read_credential_ref"},
		{name: "control character in mirror-read username", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.MirrorReadUsername = "reader\nattacker" }, wantMessage: "mirror_read_username"},
		{name: "non-HTTPS clone URL", mutate: func(cfg *Config) { cfg.HiveCI.Initiator.SourceCloneURL = "http://github.example/private/repo.git" }, wantMessage: "absolute https URL"},
		{name: "credential-bearing clone URL", mutate: func(cfg *Config) {
			cfg.HiveCI.Initiator.SourceCloneURL = "https://user:secret@git.example/private/repo.git"
		}, wantMessage: "must not contain credentials"},
		{name: "fragment-bearing clone URL", mutate: func(cfg *Config) {
			cfg.HiveCI.Initiator.SourceCloneURL = "https://github.com/private/repo.git#secret"
		}, wantMessage: "must not contain credentials"},
		{name: "GitHub foreign host", mutate: func(cfg *Config) {
			cfg.HiveCI.Initiator.SourceCloneURL = "https://attacker.example/private/repo.git"
		}, wantMessage: "must use github.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			tc.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantMessage) {
				t.Fatalf("Validate() error = %v, want %q", err, tc.wantMessage)
			}
		})
	}
}

func TestHiveCIInitiatorRequiresRepositoryAnnouncementAddress(t *testing.T) {
	cfg := Defaults()
	cfg.HiveCI.Initiator = HiveCIInitiatorConfig{
		Enabled:                 true,
		GiteaBaseURL:            "https://git.fleet.internal",
		GiteaToken:              "opaque-configured-token",
		MirrorOwner:             "fleet",
		WorkflowPath:            ".hive/workflows/build.yml",
		SourceProvider:          "github",
		MirrorReadUsername:      "bahia-mirror-reader",
		MirrorReadCredentialRef: "22222222-2222-4222-8222-222222222222",
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "hiveci.initiator.repo_announcement_addr") {
		t.Fatalf("missing repository announcement address error = %v", err)
	}

	cfg.HiveCI.Initiator.RepoAnnouncementAddr = "30617:not-a-pubkey:repo"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "30617:<64-hex-pubkey>:<repo-id>") {
		t.Fatalf("malformed repository announcement address error = %v", err)
	}

	cfg.HiveCI.Initiator.RepoAnnouncementAddr = "30617:" + strings.Repeat("a", 64) + ":repo"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid Hive-CI initiator config: %v", err)
	}
}

func TestValidateRejectsInsecureProductionConfig(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name: "wildcard server bind",
			mutate: func(cfg *Config) {
				cfg.Server.Host = "0.0.0.0"
				cfg.Auth.Enabled = true
			},
			wantErr: "server.host must not be a wildcard",
		},
		{
			name: "auth disabled on non-loopback listener",
			mutate: func(cfg *Config) {
				cfg.Server.Host = "192.0.2.10"
				cfg.Auth.Enabled = false
			},
			wantErr: "auth.enabled=true is required for a non-loopback server.host",
		},
		{
			name:    "bundled database password",
			mutate:  func(cfg *Config) { cfg.DB.Password = "bahia" },
			wantErr: "db.password must not use the bundled default",
		},
		{
			name:    "database TLS disabled",
			mutate:  func(cfg *Config) { cfg.DB.SSLMode = "disable" },
			wantErr: "db.sslmode must require TLS",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.mutate(cfg)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.wantErr)
			}
		})
	}

	cfg := Defaults()
	cfg.DevMode = true
	cfg.Server.Host = "0.0.0.0"
	cfg.Auth.Enabled = false
	cfg.DB.Password = "bahia"
	cfg.DB.SSLMode = "disable"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("explicit dev_mode should permit local insecure compatibility: %v", err)
	}
}

func TestLoadDevModeFromEnv(t *testing.T) {
	t.Setenv("BAHIA_DEV_MODE", "true")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.DevMode {
		t.Fatal("BAHIA_DEV_MODE=true did not enable dev_mode")
	}
}

func TestLoadHiveCIDisabledAllowsMalformedInertPubkeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`dev_mode: true
hiveci:
  enabled: false
  trusted_ci_pubkeys:
    - npub1truncated
  trusted_loom_worker_pubkeys:
    - not-a-worker-pubkey
  trusted_release_attestors:
    - deadbeef
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("disabled HiveCI config with inert malformed pubkeys must load: %v", err)
	}
	if got := cfg.HiveCI.TrustedCIPubkeys; len(got) != 1 || got[0] != "npub1truncated" {
		t.Fatalf("disabled trusted_ci_pubkeys = %#v", got)
	}
}

// Each of the attestor's Signet credentials is given as text or as the id of
// a secret in the secret store, never both; outside dev mode the bunker
// address is required in one of the two forms.
func TestLoadReleaseAttestorCredentialsAsTextOrSecretReference(t *testing.T) {
	key := strings.Repeat("a", 64)
	ref := "0195f3c2-7a10-7c3e-9b1d-2f6f0c9d4e11"
	for name, tc := range map[string]struct {
		attestor   string
		production bool
		wantErr    string
	}{
		"both by reference": {production: true, attestor: "    signet_bunker_uri_ref: " + strings.ToUpper(ref) + "\n    signet_client_secret_key_ref: " + ref + "\n"},
		"bunker as text":    {production: true, attestor: "    signet_bunker_uri: bunker://" + key + "\n"},
		"no bunker address": {production: true, wantErr: "signet_bunker_uri or signet_bunker_uri_ref is required"},
		"bunker given twice": {attestor: "    signet_bunker_uri: bunker://" + key + "\n    signet_bunker_uri_ref: " + ref + "\n",
			wantErr: "set only one of hiveci.release_attestor.signet_bunker_uri and hiveci.release_attestor.signet_bunker_uri_ref"},
		"client key given twice": {attestor: "    signet_bunker_uri_ref: " + ref + "\n    signet_client_secret_key: " + key + "\n    signet_client_secret_key_ref: " + ref + "\n",
			wantErr: "set only one of hiveci.release_attestor.signet_client_secret_key and hiveci.release_attestor.signet_client_secret_key_ref"},
		"reference is not a secret id": {attestor: "    signet_bunker_uri_ref: bunker://" + key + "\n",
			wantErr: "hiveci.release_attestor.signet_bunker_uri_ref must be a non-zero secret UUID"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "dev_mode: true\nhiveci:\n  enabled: true\n  trusted_ci_pubkeys:\n    - " + key +
				"\n  trusted_release_attestors:\n    - " + key + "\n  release_attestor:\n    enabled: true\n" + tc.attestor
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err == nil && tc.production {
				// The same validation as a production start. Anything it
				// says about the rest of this minimal configuration is not
				// about the attestor.
				cfg.DevMode = false
				if err = cfg.validate(); err != nil && !strings.Contains(err.Error(), "hiveci.release_attestor") {
					err = nil
				}
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want mention of %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.attestor, "signet_bunker_uri_ref") && cfg.HiveCI.ReleaseAttestor.SignetBunkerURIRef != ref {
				t.Fatalf("reference = %q, want the canonical id %q", cfg.HiveCI.ReleaseAttestor.SignetBunkerURIRef, ref)
			}
		})
	}
}

func TestLoadReleaseAttestorNeedsATrustedKey(t *testing.T) {
	key := strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		attestors string
		wantErr   string
	}{
		"attestor key listed": {attestors: "\n    - " + key},
		"no attestor listed":  {attestors: " []", wantErr: "hiveci.trusted_release_attestors"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "dev_mode: true\nhiveci:\n  enabled: true\n  trusted_ci_pubkeys:\n    - " + key +
				"\n  trusted_release_attestors:" + tc.attestors + "\n  release_attestor:\n    enabled: true\n"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load() error = %v, want mention of %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !cfg.HiveCI.ReleaseAttestor.Enabled || cfg.HiveCI.ReleaseAttestor.SignetConnectTimeout <= 0 {
				t.Fatalf("release attestor = %+v", cfg.HiveCI.ReleaseAttestor)
			}
		})
	}
}

func TestLoadHiveCIEnabledRejectsMalformedPubkey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`dev_mode: true
hiveci:
  enabled: true
  trusted_ci_pubkeys:
    - npub1truncated
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "hiveci.trusted_ci_pubkeys") {
		t.Fatalf("Load() error = %v, want malformed enabled HiveCI pubkey rejection", err)
	}
}

func TestLoadHiveCIAuthorizedBuildDependencies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`dev_mode: true
hiveci:
  enabled: true
  trusted_ci_pubkeys:
    - 79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798
  dependency_gitea:
    base_url: https://git.sharegap.net
    token: fleet-read-token
  policies:
    - repo_coordinate: 30617:owner:astillero
      workflow_path: .gitea/workflows/release.yml
      service_name: astillero
      build_dependencies:
        - name: cascadia-go
          clone_url: https://git.sharegap.net/cascadia/cascadia-go.git
        - name: drydock
          clone_url: https://git.sharegap.net/cascadia/drydock.git
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.HiveCI.Policies) != 1 || len(cfg.HiveCI.Policies[0].BuildDependencies) != 2 {
		t.Fatalf("build dependencies = %#v", cfg.HiveCI.Policies)
	}
	baseURL, token := cfg.HiveCI.DependencyGiteaEndpoint()
	if baseURL != "https://git.sharegap.net" || token != "fleet-read-token" {
		t.Fatalf("dependency Gitea endpoint = (%q, %q)", baseURL, token)
	}
}

func TestLoadRejectsHiveCIDispatchPolicySeedFields(t *testing.T) {
	for _, field := range []string{"environment_name: edge-01-production", "branch_pattern: main", "metadata: {}", "service_id: 0199c693-7b5f-7a42-b13e-fb6107ff039c", "environment_id: 0199c693-7b5f-7a42-b13e-fb6107ff039d", "id: 0199c693-7b5f-7a42-b13e-fb6107ff039b"} {
		t.Run(strings.Split(field, ":")[0], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "dev_mode: true\nhiveci:\n  policies:\n    - repo_coordinate: 30617:owner:astillero\n      enabled: false\n      " + field + "\n"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), "hiveci.policies[0]."+strings.Split(field, ":")[0]) || !strings.Contains(err.Error(), "hiveci-policy intents") {
				t.Fatalf("Load() error = %v, want explicit policy-seed migration", err)
			}
		})
	}
}

func TestLoadRejectsHiveCIDispatchPolicySeedEnv(t *testing.T) {
	t.Setenv("BAHIA_HIVECI__POLICIES__0__BRANCH_PATTERN", "main")
	_, err := Load("")
	if err == nil || !strings.Contains(err.Error(), "hiveci.policies[0].branch_pattern") {
		t.Fatalf("Load() error = %v, want explicit policy-seed migration", err)
	}
}

func TestLoadHiveCIRejectsUnsafeBuildDependencyConfiguration(t *testing.T) {
	tests := []struct {
		name     string
		cloneURL string
	}{
		{name: "plain http", cloneURL: "http://git.sharegap.net/cascadia/drydock.git"},
		{name: "other origin", cloneURL: "https://other.example/cascadia/drydock.git"},
		{name: "credential", cloneURL: "https://user:secret@git.sharegap.net/cascadia/drydock.git"},
		{name: "query credential", cloneURL: "https://git.sharegap.net/cascadia/drydock.git?token=secret"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.DevMode = true
			cfg.HiveCI.Enabled = true
			cfg.HiveCI.TrustedCIPubkeys = []string{"79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"}
			cfg.HiveCI.DependencyGitea = HiveCIDependencyGiteaConfig{BaseURL: "https://git.sharegap.net", Token: "fleet-read-token"}
			cfg.HiveCI.Policies = []HiveCIDispatchPolicyConfig{{
				RepoCoordinate: "30617:owner:astillero", WorkflowPath: ".gitea/workflows/release.yml", ServiceName: "astillero",
				BuildDependencies: []HiveCIBuildDependencyConfig{{Name: "drydock", CloneURL: test.cloneURL}},
			}}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "credential-free https URL") || strings.Contains(err.Error(), "secret") {
				t.Fatalf("Validate() error = %v, want scrubbed dependency URL rejection", err)
			}
		})
	}
}

func TestHiveCIDependencyGiteaEndpointFallsBackToInitiator(t *testing.T) {
	cfg := HiveCIConfig{Initiator: HiveCIInitiatorConfig{GiteaBaseURL: " https://git.sharegap.net ", GiteaToken: " token "}}
	baseURL, token := cfg.DependencyGiteaEndpoint()
	if baseURL != "https://git.sharegap.net" || token != "token" {
		t.Fatalf("fallback endpoint = (%q, %q)", baseURL, token)
	}
}

func TestHiveCIDependencyGiteaEndpointNeverMixesDedicatedAndInitiatorCredentials(t *testing.T) {
	cfg := HiveCIConfig{
		DependencyGitea: HiveCIDependencyGiteaConfig{BaseURL: "https://dependencies.example"},
		Initiator:       HiveCIInitiatorConfig{GiteaBaseURL: "https://git.sharegap.net", GiteaToken: "initiator-token"},
	}
	baseURL, token := cfg.DependencyGiteaEndpoint()
	if baseURL != "https://dependencies.example" || token != "" {
		t.Fatalf("dedicated endpoint = (%q, %q), want no initiator credential mixing", baseURL, token)
	}
}

func TestLoadLoomCanonicalProjectionConfigFromYAMLAndEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`mode: full
loom:
  canonical_projection:
    enabled: true
    signet_bunker_uri: " bunker://` + strings.Repeat("a", 64) + `?relay=wss://relay.example "
    signet_client_secret_key: "` + strings.Repeat("b", 64) + `"
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	t.Setenv("BAHIA_LOOM_CANONICAL_PROJECTION_SIGNET_CLIENT_SECRET_KEY", strings.Repeat("c", 64))

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	projection := cfg.Loom.CanonicalProjection
	if !projection.Enabled {
		t.Fatal("loom.canonical_projection.enabled = false")
	}
	if projection.SignetBunkerURI != "bunker://"+strings.Repeat("a", 64)+"?relay=wss://relay.example" {
		t.Fatalf("signet_bunker_uri = %q", projection.SignetBunkerURI)
	}
	if projection.SignetClientSecretKey != strings.Repeat("c", 64) {
		t.Fatalf("signet_client_secret_key = %q", projection.SignetClientSecretKey)
	}
}

func TestLoadMutableSidecarPolicyFileWinsOverEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`dev_mode: true
nostr:
  contextvm_relays: ["wss://config.example"]
  sidecar:
    enabled: true
    public_url: "wss://public.config.example/relay"
    backend_url: "wss://backend.config.example/relay"
    max_query_limit: 321
reconcile:
  enabled: false
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("BAHIA_NOSTR__SIDECAR__ENABLED", "false")
	t.Setenv("BAHIA_NOSTR__SIDECAR__PUBLIC_URL", "wss://env.example/relay")
	t.Setenv("BAHIA_NOSTR__SIDECAR__BACKEND_URL", "wss://env-backend.example/relay")
	t.Setenv("BAHIA_NOSTR__SIDECAR__MAX_QUERY_LIMIT", "999")
	t.Setenv("BAHIA_NOSTR__CONTEXTVM_RELAYS", "wss://env-context.example")
	t.Setenv("BAHIA_RECONCILE__ENABLED", "true")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Nostr.Sidecar.Enabled || cfg.Nostr.Sidecar.PublicURL != "wss://public.config.example/relay" || cfg.Nostr.Sidecar.BackendURL != "wss://backend.config.example/relay" {
		t.Fatalf("sidecar config did not win: %#v", cfg.Nostr.Sidecar)
	}
	if cfg.Nostr.Sidecar.MaxQueryLimit != 321 {
		t.Fatalf("max query limit = %d, want 321", cfg.Nostr.Sidecar.MaxQueryLimit)
	}
	if got := cfg.Nostr.ContextVMRelays; len(got) != 1 || got[0] != "wss://config.example" {
		t.Fatalf("contextvm relays = %#v", got)
	}
	if cfg.Reconcile.Enabled {
		t.Fatal("reconcile.enabled environment value overrode mounted config")
	}
}

func TestLoadMutableSidecarEnvironmentSeedsOnceAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("dev_mode: true\n"), 0o640); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("BAHIA_NOSTR__SIDECAR__ENABLED", "true")
	t.Setenv("BAHIA_NOSTR__SIDECAR__PUBLIC_URL", "ws://127.0.0.1:3334/relay")
	t.Setenv("BAHIA_NOSTR__SIDECAR__BACKEND_URL", "ws://127.0.0.1:4334/relay")
	t.Setenv("BAHIA_NOSTR__SIDECAR__MAX_QUERY_LIMIT", "456")
	t.Setenv("BAHIA_NOSTR__CONTEXTVM_RELAYS", "wss://one.example,wss://two.example")
	t.Setenv("BAHIA_RECONCILE__ENABLED", "false")

	first, err := Load(path)
	if err != nil {
		t.Fatalf("first Load: %v", err)
	}
	if !first.Nostr.Sidecar.Enabled || first.Nostr.Sidecar.MaxQueryLimit != 456 || first.Reconcile.Enabled {
		t.Fatalf("bootstrap values not applied: sidecar=%#v reconcile=%#v", first.Nostr.Sidecar, first.Reconcile)
	}
	if got := first.Nostr.ContextVMRelays; len(got) != 2 || got[0] != "wss://one.example" || got[1] != "wss://two.example" {
		t.Fatalf("contextvm bootstrap relays = %#v", got)
	}

	t.Setenv("BAHIA_NOSTR__SIDECAR__ENABLED", "false")
	t.Setenv("BAHIA_NOSTR__SIDECAR__MAX_QUERY_LIMIT", "999")
	t.Setenv("BAHIA_NOSTR__CONTEXTVM_RELAYS", "wss://changed.example")
	t.Setenv("BAHIA_RECONCILE__ENABLED", "true")
	second, err := Load(path)
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if !second.Nostr.Sidecar.Enabled || second.Nostr.Sidecar.MaxQueryLimit != 456 || second.Reconcile.Enabled {
		t.Fatalf("persisted bootstrap did not win: sidecar=%#v reconcile=%#v", second.Nostr.Sidecar, second.Reconcile)
	}
	if got := second.Nostr.ContextVMRelays; len(got) != 2 || got[0] != "wss://one.example" || got[1] != "wss://two.example" {
		t.Fatalf("persisted contextvm relays = %#v", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("config mode changed: info=%v err=%v", info, err)
	}
}

func TestLoadReadOnlyNeverBootstrapsMutablePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("dev_mode: true\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BAHIA_NOSTR__SIDECAR__ENABLED", "true")
	if _, err := LoadReadOnly(path); err == nil || !strings.Contains(err.Error(), "read-only config load refuses mutable-policy bootstrap") {
		t.Fatalf("LoadReadOnly error = %v, want bootstrap refusal", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("LoadReadOnly mutated config: %q, err=%v", got, err)
	}
}

func TestLoadRejectsReadOnlyMutablePolicySeedWithActionableGuidance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("dev_mode: true\n"), 0o444); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("make config mount read-only: %v", err)
	}
	defer os.Chmod(dir, 0o755) //nolint:errcheck
	t.Setenv("BAHIA_NOSTR__SIDECAR__ENABLED", "true")

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load() error = nil, want read-only seed rejection")
	}
	for _, guidance := range []string{"mounted YAML is not writable", "mount it read-write", "writable state path", "unset the mutable-policy"} {
		if !strings.Contains(err.Error(), guidance) {
			t.Fatalf("Load() error = %q, want actionable guidance %q", err, guidance)
		}
	}
}

func TestValidateLoomCanonicalProjectionRawKeyGate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name: "enabled requires signet by default",
			mutate: func(cfg *Config) {
				cfg.Loom.CanonicalProjection.Enabled = true
			},
			wantErr: "loom.canonical_projection.signet_bunker_uri is required",
		},
		{
			name: "raw private key is unavailable in runtime config",
			mutate: func(cfg *Config) {
				cfg.Loom.CanonicalProjection.RawPrivateKey = strings.Repeat("d", 64)
			},
			wantErr: "raw_private_key is unavailable in validated runtime configuration",
		},
		{
			name: "allow raw dev flag is unavailable in runtime config",
			mutate: func(cfg *Config) {
				cfg.Mode = "degraded"
				cfg.Loom.CanonicalProjection.AllowRawKeyDev = true
			},
			wantErr: "allow_raw_key_dev is unavailable in validated runtime configuration",
		},
		{
			name: "signet enabled is accepted in full mode",
			mutate: func(cfg *Config) {
				cfg.Loom.CanonicalProjection.Enabled = true
				cfg.Loom.CanonicalProjection.SignetBunkerURI = "bunker://" + strings.Repeat("e", 64)
			},
		},
		{
			name: "dev mode permits missing signet for explicit local projection",
			mutate: func(cfg *Config) {
				cfg.DevMode = true
				cfg.Loom.CanonicalProjection.Enabled = true
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.mutate(cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestAssistantLLMStreamingLoadsFromYAMLAndEnv(t *testing.T) {
	t.Run("yaml", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		content := []byte(`assistant:
  llm_streaming: true
`)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}

		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		if !cfg.Assistant.LLMStreaming {
			t.Fatal("assistant.llm_streaming = false, want true from yaml")
		}
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("BAHIA_ASSISTANT_LLM_STREAMING", "true")

		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		if !cfg.Assistant.LLMStreaming {
			t.Fatal("assistant.llm_streaming = false, want true from env")
		}
	})
}

func TestAssistantDefaultWorkflowSelection(t *testing.T) {
	cases := []struct {
		name     string
		explicit string
		agentic  bool
		want     string
	}{
		{name: "deprecated flag true maps to iterative", agentic: true, want: "iterative"},
		{name: "deprecated flag false maps to batch", agentic: false, want: "batch"},
		{name: "explicit batch wins over flag", explicit: "batch", agentic: true, want: "batch"},
		{name: "explicit iterative wins over flag", explicit: " Iterative ", agentic: false, want: "iterative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Assistant.DefaultWorkflow = tc.explicit
			cfg.Assistant.Agentic.Enabled = tc.agentic
			if err := cfg.validate(); err != nil {
				t.Fatalf("validate() error = %v", err)
			}
			if cfg.Assistant.DefaultWorkflow != tc.want {
				t.Fatalf("default_workflow = %q, want %q", cfg.Assistant.DefaultWorkflow, tc.want)
			}
		})
	}
	t.Run("invalid default rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.DefaultWorkflow = "hybrid"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.default_workflow") {
			t.Fatalf("validate() error = %v, want default_workflow rejection", err)
		}
	})
	t.Run("loads from yaml and env", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("assistant:\n  default_workflow: batch\n"), 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		if cfg.Assistant.DefaultWorkflow != "batch" {
			t.Fatalf("yaml default_workflow = %q", cfg.Assistant.DefaultWorkflow)
		}
		t.Setenv("BAHIA_ASSISTANT_DEFAULT_WORKFLOW", "iterative")
		cfg, err = Load("")
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		if cfg.Assistant.DefaultWorkflow != "iterative" {
			t.Fatalf("env default_workflow = %q", cfg.Assistant.DefaultWorkflow)
		}
	})
}

// assistant.llm_model (the batch proposer's model) is required exactly when the
// effective default workflow is batch, as before the unified executor. An
// iterative default without it starts with the batch workflow unavailable.
func TestAssistantBatchProposerModelRequirement(t *testing.T) {
	cases := []struct {
		name            string
		defaultWorkflow string
		agentic         bool
		llmModel        string
		agenticModel    string
		wantDefault     string
		wantErr         string
		wantBatch       bool
	}{
		{name: "explicit batch default with llm_model", defaultWorkflow: "batch", agentic: true, llmModel: "planner-model", wantDefault: "batch", wantBatch: true},
		{name: "explicit batch default without llm_model", defaultWorkflow: "batch", agentic: true, agenticModel: "agentic-model", wantErr: "assistant.llm_model (batch proposer) is required"},
		{name: "deprecated agentic=false default with llm_model", agentic: false, llmModel: "planner-model", wantDefault: "batch", wantBatch: true},
		{name: "deprecated agentic=false default without llm_model", agentic: false, agenticModel: "agentic-model", wantErr: "assistant.llm_model (batch proposer) is required"},
		{name: "iterative default with llm_model", agentic: true, llmModel: "planner-model", wantDefault: "iterative", wantBatch: true},
		{name: "iterative default without llm_model", agentic: true, agenticModel: "agentic-model", wantDefault: "iterative", wantBatch: false},
		{name: "explicit iterative default without llm_model", defaultWorkflow: "iterative", agentic: false, agenticModel: "agentic-model", wantDefault: "iterative", wantBatch: false},
		{name: "iterative default without any model", agentic: true, wantErr: "assistant.agentic.model or assistant.llm_model (iterative proposer) is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Assistant.Enabled = true
			cfg.Assistant.DefaultWorkflow = tc.defaultWorkflow
			cfg.Assistant.Agentic.Enabled = tc.agentic
			cfg.Assistant.LLMModel = tc.llmModel
			cfg.Assistant.Agentic.Model = tc.agenticModel
			cfg.Nostr.PrivateKey = "test-secret-key"
			withAssistantTranscriptKey(cfg)
			err := cfg.validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validate() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate() error = %v", err)
			}
			if cfg.Assistant.DefaultWorkflow != tc.wantDefault || cfg.Assistant.BatchWorkflowAvailable() != tc.wantBatch {
				t.Fatalf("default=%q batch available=%v, want %q/%v", cfg.Assistant.DefaultWorkflow, cfg.Assistant.BatchWorkflowAvailable(), tc.wantDefault, tc.wantBatch)
			}
			if cfg.Assistant.Agentic.Model == "" {
				t.Fatal("iterative proposer model not resolved")
			}
		})
	}
}

// The configuration deployed on master since agentic mode became the default
// (assistant enabled, agentic model, no llm_model) keeps starting after the
// unified executor lands, with the batch workflow unavailable.
func TestLoadMasterEraAgenticOnlyAssistantConfig(t *testing.T) {
	assertAgenticOnly := func(t *testing.T, cfg *Config) {
		t.Helper()
		if !cfg.Assistant.Enabled || cfg.Assistant.LLMModel != "" || cfg.Assistant.Agentic.Model != "agentic-model" {
			t.Fatalf("assistant config = %+v", cfg.Assistant)
		}
		if cfg.Assistant.DefaultWorkflow != AssistantWorkflowIterative || cfg.Assistant.BatchWorkflowAvailable() {
			t.Fatalf("default=%q batch available=%v, want iterative/false", cfg.Assistant.DefaultWorkflow, cfg.Assistant.BatchWorkflowAvailable())
		}
	}
	t.Run("yaml", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		content := []byte(`assistant:
  enabled: true
  agentic:
    enabled: true
    model: "agentic-model"
nostr:
  private_key: "test-secret-key"
` + assistantTranscriptKeyYAML + `
`)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		assertAgenticOnly(t, cfg)
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("BAHIA_ASSISTANT_ENABLED", "true")
		t.Setenv("BAHIA_ASSISTANT_AGENTIC_MODEL", "agentic-model")
		t.Setenv("BAHIA_NOSTR_PRIVATE_KEY", "test-secret-key")
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(assistantTranscriptKeyYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		assertAgenticOnly(t, cfg)
	})
}

func TestAssistantAgenticDefaults(t *testing.T) {
	cfg := Defaults()
	if !cfg.Assistant.Agentic.Enabled {
		t.Fatal("assistant.agentic.enabled should default true")
	}
	if cfg.Assistant.Agentic.Provider != "openai_compatible" {
		t.Fatalf("assistant.agentic.provider = %q", cfg.Assistant.Agentic.Provider)
	}
	if cfg.Assistant.Agentic.ToolMode != AssistantAgenticToolModeNative {
		t.Fatalf("assistant.agentic.tool_mode = %q, want native", cfg.Assistant.Agentic.ToolMode)
	}
	if cfg.Assistant.Permissions.Mode != domain.AssistantPermissionModeAudited {
		t.Fatalf("assistant.permissions.mode = %q, want audited", cfg.Assistant.Permissions.Mode)
	}
	if cfg.Assistant.MCP.AsyncObservation.MaxWait != 30*time.Minute {
		t.Fatalf("assistant.mcp.async_observation.max_wait = %s", cfg.Assistant.MCP.AsyncObservation.MaxWait)
	}
	if cfg.Assistant.MCP.AsyncObservation.BackfillLimit != 50 {
		t.Fatalf("assistant.mcp.async_observation.backfill_limit = %d", cfg.Assistant.MCP.AsyncObservation.BackfillLimit)
	}
}

func TestLoadAssistantAgenticConfigFromYAMLAndEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`assistant:
  enabled: true
  llm_base_url: "https://legacy.example/"
  llm_model: "legacy-model"
  llm_api_key: "legacy-key"
  agentic:
    enabled: true
    provider: "openai-compatible"
    tool_mode: "native"
    base_url: "https://agentic.example/"
    model: "agentic-model"
    api_key: "agentic-key"
    max_iterations: 20
    max_consecutive_tool_failures: 4
    request_timeout: 45s
  permissions:
    mode: "audited"
  mcp:
    async_observation:
      max_wait: 10m
      backfill_limit: 75
nostr:
  private_key: "test-secret-key"
` + assistantTranscriptKeyYAML + `
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	t.Setenv("BAHIA_ASSISTANT_AGENTIC_MODEL", "agentic-env-model")
	t.Setenv("BAHIA_ASSISTANT_AGENTIC_TOOL_MODE", "prompted")
	t.Setenv("BAHIA_ASSISTANT_PERMISSIONS_MODE", "review")
	t.Setenv("BAHIA_ASSISTANT_MCP_ASYNC_OBSERVATION_BACKFILL_LIMIT", "90")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.Assistant.Agentic.Enabled {
		t.Fatal("assistant.agentic.enabled = false")
	}
	if cfg.Assistant.Agentic.Provider != "openai_compatible" {
		t.Fatalf("assistant.agentic.provider = %q", cfg.Assistant.Agentic.Provider)
	}
	if cfg.Assistant.Agentic.BaseURL != "https://agentic.example" {
		t.Fatalf("assistant.agentic.base_url = %q", cfg.Assistant.Agentic.BaseURL)
	}
	if cfg.Assistant.Agentic.Model != "agentic-env-model" {
		t.Fatalf("assistant.agentic.model = %q", cfg.Assistant.Agentic.Model)
	}
	if cfg.Assistant.Agentic.APIKey != "agentic-key" {
		t.Fatalf("assistant.agentic.api_key = %q", cfg.Assistant.Agentic.APIKey)
	}
	if cfg.Assistant.Agentic.ToolMode != AssistantAgenticToolModePrompted {
		t.Fatalf("assistant.agentic.tool_mode = %q", cfg.Assistant.Agentic.ToolMode)
	}
	if cfg.Assistant.Agentic.MaxIterations != 20 || cfg.Assistant.Agentic.MaxConsecutiveToolFailures != 4 || cfg.Assistant.Agentic.RequestTimeout != 45*time.Second {
		t.Fatalf("assistant.agentic limits = %+v", cfg.Assistant.Agentic)
	}
	if cfg.Assistant.Permissions.Mode != domain.AssistantPermissionModeReview {
		t.Fatalf("assistant.permissions.mode = %q", cfg.Assistant.Permissions.Mode)
	}
	if cfg.Assistant.MCP.AsyncObservation.MaxWait != 10*time.Minute || cfg.Assistant.MCP.AsyncObservation.BackfillLimit != 90 {
		t.Fatalf("assistant.mcp.async_observation = %+v", cfg.Assistant.MCP.AsyncObservation)
	}
}

func TestLoadAssistantAgenticInheritsLegacyLLMConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`assistant:
  enabled: true
  llm_base_url: "https://legacy.example/v1/"
  llm_model: "legacy-model"
  llm_api_key: "legacy-key"
nostr:
  private_key: "test-secret-key"
` + assistantTranscriptKeyYAML + `
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.Assistant.Agentic.Enabled {
		t.Fatal("assistant.agentic.enabled = false, want default true")
	}
	if cfg.Assistant.Agentic.Model != "legacy-model" {
		t.Fatalf("assistant.agentic.model = %q, want inherited legacy-model", cfg.Assistant.Agentic.Model)
	}
	if cfg.Assistant.Agentic.BaseURL != "https://legacy.example/v1" {
		t.Fatalf("assistant.agentic.base_url = %q, want inherited legacy base URL", cfg.Assistant.Agentic.BaseURL)
	}
	if cfg.Assistant.Agentic.APIKey != "legacy-key" {
		t.Fatalf("assistant.agentic.api_key = %q, want inherited legacy-key", cfg.Assistant.Agentic.APIKey)
	}
}

func TestAssistantAgenticValidation(t *testing.T) {
	t.Run("legacy assistant valid when agentic disabled", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = false
		cfg.Assistant.LLMModel = "legacy-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err != nil {
			t.Fatalf("legacy assistant config should validate with agentic disabled: %v", err)
		}
	})

	t.Run("iterative stack validated even when the default is batch", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = false
		cfg.Assistant.DefaultWorkflow = "batch"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Assistant.Agentic.Provider = "unknown"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.agentic.provider") {
			t.Fatalf("validate() error = %v, want iterative provider validation regardless of default", err)
		}
	})

	t.Run("anthropic agentic provider accepted", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = true
		cfg.Assistant.Agentic.Provider = "anthropic"
		cfg.Assistant.Agentic.BaseURL = ""
		cfg.Assistant.Agentic.Model = "agentic-model"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate() error = %v", err)
		}
		if cfg.Assistant.Agentic.BaseURL != "https://api.anthropic.com" {
			t.Fatalf("anthropic base_url = %q", cfg.Assistant.Agentic.BaseURL)
		}
	})

	t.Run("unsupported agentic provider rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = true
		cfg.Assistant.Agentic.Provider = "unknown"
		cfg.Assistant.Agentic.Model = "agentic-model"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.agentic.provider") {
			t.Fatalf("validate() error = %v, want provider rejection", err)
		}
	})

	t.Run("agentic prompted tool mode accepted and normalized", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = true
		cfg.Assistant.Agentic.ToolMode = " PROMPTED "
		cfg.Assistant.Agentic.Model = "agentic-model"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate() error = %v", err)
		}
		if cfg.Assistant.Agentic.ToolMode != AssistantAgenticToolModePrompted {
			t.Fatalf("tool mode = %q", cfg.Assistant.Agentic.ToolMode)
		}
	})

	t.Run("unsupported agentic tool mode rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = true
		cfg.Assistant.Agentic.ToolMode = "native-jsonish"
		cfg.Assistant.Agentic.Model = "agentic-model"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.agentic.tool_mode") {
			t.Fatalf("validate() error = %v, want tool_mode rejection", err)
		}
	})

	t.Run("prompted tool mode rejected for anthropic provider", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Enabled = true
		cfg.Assistant.Agentic.Enabled = true
		cfg.Assistant.Agentic.Provider = "anthropic"
		cfg.Assistant.Agentic.ToolMode = AssistantAgenticToolModePrompted
		cfg.Assistant.Agentic.Model = "agentic-model"
		cfg.Assistant.LLMModel = "planner-model"
		cfg.Nostr.PrivateKey = "test-secret-key"
		withAssistantTranscriptKey(cfg)
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "tool_mode=prompted requires") {
			t.Fatalf("validate() error = %v, want provider/tool_mode rejection", err)
		}
	})

	t.Run("readonly and emergency permission modes accepted", func(t *testing.T) {
		for _, mode := range []domain.AssistantPermissionMode{domain.AssistantPermissionModeReadonly, domain.AssistantPermissionModeEmergency} {
			cfg := Defaults()
			cfg.Assistant.Permissions.Mode = mode
			if err := cfg.validate(); err != nil {
				t.Fatalf("validate(%s) error = %v", mode, err)
			}
		}
	})

	t.Run("invalid permission mode rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.Permissions.Mode = domain.AssistantPermissionMode("unsafe")
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.permissions.mode") {
			t.Fatalf("validate() error = %v, want permissions mode rejection", err)
		}
	})

	t.Run("negative async observation rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Assistant.MCP.AsyncObservation.MaxWait = -time.Second
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "assistant.mcp.async_observation.max_wait") {
			t.Fatalf("validate() error = %v, want async observation rejection", err)
		}
	})
}

func TestDBConfigDSN(t *testing.T) {
	cfg := DBConfig{
		Host:     "db.example.com",
		Port:     5432,
		User:     "admin",
		Password: "secret",
		Name:     "mydb",
		SSLMode:  "require",
	}

	expected := "postgres://admin:secret@db.example.com:5432/mydb?sslmode=require"
	if got := cfg.DSN(); got != expected {
		t.Errorf("expected DSN %s, got %s", expected, got)
	}
}

func TestDBConfigDSN_SpecialCharacters(t *testing.T) {
	tests := []struct {
		name     string
		user     string
		password string
		host     string
		port     int
		dbName   string
		sslMode  string
		wantSub  string // substring that must appear in the DSN
	}{
		{
			name:     "password with @",
			user:     "admin",
			password: "p@ssword",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "p%40ssword",
		},
		{
			name:     "password with colon",
			user:     "admin",
			password: "pass:word",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "pass%3Aword",
		},
		{
			name:     "password with slash",
			user:     "admin",
			password: "pass/word",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "pass%2Fword",
		},
		{
			name:     "password with hash",
			user:     "admin",
			password: "pass#word",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "pass%23word",
		},
		{
			name:     "password with question mark",
			user:     "admin",
			password: "pass?word",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "pass%3Fword",
		},
		{
			name:     "user with special characters",
			user:     "admin@corp",
			password: "secret",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "admin%40corp:secret@",
		},
		{
			name:     "password with multiple special chars",
			user:     "admin",
			password: "p@ss:w/rd#1?",
			host:     "localhost",
			port:     5432,
			dbName:   "mydb",
			sslMode:  "disable",
			wantSub:  "p%40ss%3Aw%2Frd%231%3F",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DBConfig{
				Host:     tt.host,
				Port:     tt.port,
				User:     tt.user,
				Password: tt.password,
				Name:     tt.dbName,
				SSLMode:  tt.sslMode,
			}
			got := cfg.DSN()

			if !strings.Contains(got, tt.wantSub) {
				t.Errorf("DSN %q should contain escaped %q", got, tt.wantSub)
			}

			// Verify the DSN is a valid URL that can be parsed back
			parsed, err := url.Parse(got)
			if err != nil {
				t.Fatalf("DSN is not a valid URL: %v", err)
			}

			if parsed.User.Username() != tt.user {
				t.Errorf("parsed user = %q, want %q", parsed.User.Username(), tt.user)
			}

			pw, _ := parsed.User.Password()
			if pw != tt.password {
				t.Errorf("parsed password = %q, want %q", pw, tt.password)
			}
		})
	}
}

func TestLoadFromEnvVars(t *testing.T) {
	// Set env vars using single-underscore convention (matches .env.example).
	envs := map[string]string{
		"BAHIA_DB_HOST":                               "envhost",
		"BAHIA_DB_PORT":                               "9999",
		"BAHIA_DB_MAX_OPEN_CONNS":                     "42",
		"BAHIA_SERVER_READ_TIMEOUT":                   "5s",
		"BAHIA_SERVER_PORT":                           "3000",
		"BAHIA_NOSTR_PUBLISH_ENABLED":                 "false",
		"BAHIA_NOSTR_STALE_RUN_AFTER":                 "7m",
		"BAHIA_RUNTIME_DOCKER_HOST":                   "tcp://remote:2375",
		"BAHIA_LOG_LEVEL":                             "debug",
		"BAHIA_RECONCILE_ENABLED":                     "false",
		"BAHIA_SBOM_CDXGEN_ENABLED":                   "true",
		"BAHIA_SBOM_CDXGEN_BINARY_PATH":               "/opt/cdxgen/bin/cdxgen",
		"BAHIA_WORKER_PRESSURE_MEMORY_WARNING_MIN_GB": "8",
	}
	for k, v := range envs {
		t.Setenv(k, v)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.DB.Host != "envhost" {
		t.Errorf("DB.Host = %q, want %q", cfg.DB.Host, "envhost")
	}
	if cfg.DB.Port != 9999 {
		t.Errorf("DB.Port = %d, want %d", cfg.DB.Port, 9999)
	}
	if cfg.DB.MaxOpenConns != 42 {
		t.Errorf("DB.MaxOpenConns = %d, want %d", cfg.DB.MaxOpenConns, 42)
	}
	if cfg.Server.ReadTimeout != 5*time.Second {
		t.Errorf("Server.ReadTimeout = %v, want %v", cfg.Server.ReadTimeout, 5*time.Second)
	}
	if cfg.Server.Port != 3000 {
		t.Errorf("Server.Port = %d, want %d", cfg.Server.Port, 3000)
	}
	if cfg.Nostr.PublishEnabled != false {
		t.Error("Nostr.PublishEnabled should be false")
	}
	if cfg.Nostr.StaleRunAfter != 7*time.Minute {
		t.Errorf("Nostr.StaleRunAfter = %v, want 7m", cfg.Nostr.StaleRunAfter)
	}
	if cfg.Runtime.DockerHost != "tcp://remote:2375" {
		t.Errorf("Runtime.DockerHost = %q, want %q", cfg.Runtime.DockerHost, "tcp://remote:2375")
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("Log.Level = %q, want %q", cfg.Log.Level, "debug")
	}
	if cfg.Reconcile.Enabled != false {
		t.Error("Reconcile.Enabled should be false")
	}
	if cfg.WorkerPressure.MemoryWarningMinGB != 8 {
		t.Errorf("WorkerPressure.MemoryWarningMinGB = %d, want 8", cfg.WorkerPressure.MemoryWarningMinGB)
	}
	if !cfg.SBOM.Cdxgen.Enabled {
		t.Error("SBOM.Cdxgen.Enabled should be true")
	}
	if cfg.SBOM.Cdxgen.BinaryPath != "/opt/cdxgen/bin/cdxgen" {
		t.Errorf("SBOM.Cdxgen.BinaryPath = %q, want /opt/cdxgen/bin/cdxgen", cfg.SBOM.Cdxgen.BinaryPath)
	}
}

func TestLoadSBOMCdxgenConfigFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`sbom:
  cdxgen:
    enabled: true
    binary_path: "/usr/local/bin/cdxgen"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.SBOM.Cdxgen.Enabled {
		t.Fatal("SBOM.Cdxgen.Enabled = false, want true")
	}
	if cfg.SBOM.Cdxgen.BinaryPath != "/usr/local/bin/cdxgen" {
		t.Fatalf("SBOM.Cdxgen.BinaryPath = %q, want /usr/local/bin/cdxgen", cfg.SBOM.Cdxgen.BinaryPath)
	}
}

func TestLoadSoulFactoryConfigFromYAMLAndEnv(t *testing.T) {
	controller := strings.Repeat("a", 64)
	authorized := strings.Repeat("b", 64)
	communityID := strings.Repeat("f", 64)
	concordID := strings.Repeat("d", 64)
	sealedConcordID := strings.Repeat("e", 64)
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`soul_factory:
  enabled: true
  relays:
    - " wss://relay.example "
    - "wss://relay.example"
  additional_relays:
    - "wss://private.example"
  nip05_relays:
    - "wss://identity.example"
  nip29_groups:
    - relay: " wss://groups.example/ "
      id: " fleet-dev "
    - relay: "wss://groups.example"
      id: "fleet-dev"
  communikeys_communities:
    - definition_address: " 32222:` + controller + `:` + communityID + ` "
      list_author: " ` + controller + ` "
      purposes: [" apps ", "apps", "chat"]
    - definition_address: "32222:` + controller + `:` + communityID + `"
      list_author: "` + controller + `"
      purposes: ["chat", "threads"]
  concord_communities:
    - community_id: " ` + strings.ToUpper(concordID) + ` "
      invite_bundle_env: " FLEET_CONCORD_INVITE "
    - community_id: "` + concordID + `"
      invite_bundle_env: "FLEET_CONCORD_INVITE"
    - community_id: "` + sealedConcordID + `"
      invite_bundle_sealed_file: " /run/secrets/concord.sealed "
  authorized_pubkeys:
    - "` + authorized + `"
  soul_factory_pubkey: "` + controller + `"
  signet_bunker_uri: "bunker://` + controller + `?relay=wss://relay.example"
  startup_timeout: 20s
  llm_base_url: "https://llm.example/"
  llm_model: "soul-model"
  llm_api_key: "from-yaml"
  llm_timeout: 45s
  workspace_gitea_url: "https://git.example/"
  workspace_private_key_ref: "secret://souls/openclaw/nostr-private-key"
  workspace_agent_memory_mcp_url_ref: "config://souls/agent-memory-mcp-url"
  agent_memory_task_id_file: " /var/lib/bahia/agent-memory/task-ids.json "
  workspace_gateway_port: 18781
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	t.Setenv("BAHIA_SOUL_FACTORY_LLM_API_KEY", "from-env")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.SoulFactory.Enabled {
		t.Fatal("SoulFactory should be enabled")
	}
	if got := cfg.SoulFactory.Relays; len(got) != 1 || got[0] != "wss://relay.example" {
		t.Fatalf("SoulFactory relays = %v", got)
	}
	if got := cfg.SoulFactory.AdditionalRelays; len(got) != 1 || got[0] != "wss://private.example" {
		t.Fatalf("SoulFactory additional relays = %v", got)
	}
	if got := cfg.SoulFactory.NIP05Relays; len(got) != 1 || got[0] != "wss://identity.example" {
		t.Fatalf("SoulFactory NIP-05 relays = %v", got)
	}
	if got := cfg.SoulFactory.NIP29Groups; len(got) != 1 || got[0].Relay != "wss://groups.example" || got[0].ID != "fleet-dev" {
		t.Fatalf("SoulFactory NIP-29 groups = %#v", got)
	}
	if got := cfg.SoulFactory.CommunikeysCommunities; len(got) != 1 ||
		got[0].DefinitionAddress != "32222:"+controller+":"+communityID ||
		got[0].ListAuthor != controller || got[0].Shard != 1 ||
		strings.Join(got[0].Purposes, ",") != "apps,chat,threads" {
		t.Fatalf("SoulFactory Communikeys communities = %#v", got)
	}
	if got := cfg.SoulFactory.ConcordCommunities; len(got) != 2 || got[0].CommunityID != concordID || got[0].InviteBundleEnv != "FLEET_CONCORD_INVITE" ||
		got[1].CommunityID != sealedConcordID || got[1].InviteBundleSealedFile != "/run/secrets/concord.sealed" {
		t.Fatalf("SoulFactory Concord communities = %#v", got)
	}
	if cfg.SoulFactory.SoulFactoryPubkey != controller {
		t.Fatalf("SoulFactory pubkey = %q", cfg.SoulFactory.SoulFactoryPubkey)
	}
	if cfg.SoulFactory.AuthorizedPubkeys[0] != authorized {
		t.Fatalf("SoulFactory authorized pubkeys = %v", cfg.SoulFactory.AuthorizedPubkeys)
	}
	if cfg.SoulFactory.StartupTimeout != 20*time.Second {
		t.Fatalf("SoulFactory startup_timeout = %s", cfg.SoulFactory.StartupTimeout)
	}
	if cfg.SoulFactory.LLMBaseURL != "https://llm.example" {
		t.Fatalf("SoulFactory llm_base_url = %q", cfg.SoulFactory.LLMBaseURL)
	}
	if cfg.SoulFactory.LLMAPIKey != "from-env" {
		t.Fatalf("SoulFactory llm_api_key = %q", cfg.SoulFactory.LLMAPIKey)
	}
	if cfg.SoulFactory.LLMTimeout != 45*time.Second {
		t.Fatalf("SoulFactory llm_timeout = %s", cfg.SoulFactory.LLMTimeout)
	}
	if cfg.SoulFactory.WorkspaceGiteaURL != "https://git.example" {
		t.Fatalf("SoulFactory workspace_gitea_url = %q", cfg.SoulFactory.WorkspaceGiteaURL)
	}
	if cfg.SoulFactory.WorkspacePrivateKeyRef != "secret://souls/openclaw/nostr-private-key" {
		t.Fatalf("SoulFactory workspace_private_key_ref = %q", cfg.SoulFactory.WorkspacePrivateKeyRef)
	}
	if cfg.SoulFactory.WorkspaceAgentMemoryMCPURLRef != "config://souls/agent-memory-mcp-url" {
		t.Fatalf("SoulFactory workspace_agent_memory_mcp_url_ref = %q", cfg.SoulFactory.WorkspaceAgentMemoryMCPURLRef)
	}
	if cfg.SoulFactory.AgentMemoryTaskIDFile != "/var/lib/bahia/agent-memory/task-ids.json" {
		t.Fatalf("SoulFactory agent_memory_task_id_file = %q", cfg.SoulFactory.AgentMemoryTaskIDFile)
	}
	if cfg.SoulFactory.WorkspaceGatewayPort != 18781 {
		t.Fatalf("SoulFactory workspace_gateway_port = %d", cfg.SoulFactory.WorkspaceGatewayPort)
	}
}

func TestLoadSoulFactoryAgentRuntimes(t *testing.T) {
	validPubkey := strings.Repeat("c", 64)
	base := `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`
	load := func(t *testing.T, yaml string) *Config {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load() error: %v", err)
		}
		return cfg
	}

	t.Run("defaults to openclaw when unset", func(t *testing.T) {
		cfg := load(t, base)
		got := cfg.SoulFactory.AgentRuntimes
		if len(got) != 1 || got[0] != "openclaw" {
			t.Fatalf("AgentRuntimes = %v, want [openclaw]", got)
		}
	})

	t.Run("normalizes and preserves multiple runtimes", func(t *testing.T) {
		cfg := load(t, "soul_factory:\n  agent_runtimes: [\" OpenClaw \", \"metiq\", \"synthetic-3\"]\n  runtime_pubkeys:\n    openclaw: [\""+strings.Repeat("d", 64)+"\"]\n    metiq: [\""+strings.Repeat("e", 64)+"\"]\n"+strings.TrimPrefix(base, "soul_factory:\n"))
		got := cfg.SoulFactory.AgentRuntimes
		want := []string{"openclaw", "metiq", "synthetic-3"}
		if len(got) != len(want) {
			t.Fatalf("AgentRuntimes = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("AgentRuntimes = %v, want %v", got, want)
			}
		}
		if got := cfg.SoulFactory.RuntimePubkeys; len(got) != 2 || got["openclaw"][0] != strings.Repeat("d", 64) || got["metiq"][0] != strings.Repeat("e", 64) {
			t.Fatalf("RuntimePubkeys = %v", got)
		}
	})
}

func TestLoadRejectsInvalidSoulFactoryConfig(t *testing.T) {
	validPubkey := strings.Repeat("c", 64)
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing relays",
			yaml: `soul_factory:
  enabled: true
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.relays requires at least one relay",
		},
		{
			name: "missing signet",
			yaml: `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.signet_bunker_uri is required",
		},
		{
			name: "invalid authorized pubkey",
			yaml: `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["not-hex"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.authorized_pubkeys",
		},
		{
			name: "missing llm",
			yaml: `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
`,
			want: "soul_factory.llm_base_url is required",
		},
		{
			name: "llm base url with path",
			yaml: `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example/v1"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.llm_base_url must be an API origin without a path",
		},
		{
			name: "Communikeys bare pubkey is not a definition address",
			yaml: `soul_factory:
  communikeys_communities:
    - definition_address: "` + validPubkey + `"
      list_author: "` + validPubkey + `"
      purposes: ["apps"]
`,
			want: "soul_factory.communikeys_communities[0].definition_address must have the form 32222:<owner-pubkey>:<community-id>",
		},
		{
			name: "invalid Communikeys list author",
			yaml: `soul_factory:
  communikeys_communities:
    - definition_address: "32222:` + validPubkey + `:` + validPubkey + `"
      list_author: "not-hex"
      purposes: ["apps"]
`,
			want: "soul_factory.communikeys_communities[0].list_author must be 64 hex characters",
		},
		{
			name: "Communikeys community without purposes",
			yaml: `soul_factory:
  communikeys_communities:
    - definition_address: "32222:` + validPubkey + `:` + validPubkey + `"
      list_author: "` + validPubkey + `"
      purposes: []
`,
			want: "soul_factory.communikeys_communities[0].purposes requires at least one section purpose",
		},
		{
			name: "Communikeys uppercase purpose",
			yaml: `soul_factory:
  communikeys_communities:
    - definition_address: "32222:` + validPubkey + `:` + validPubkey + `"
      list_author: "` + validPubkey + `"
      purposes: ["General"]
`,
			want: "must be a lowercase token of letters, digits, and single hyphens",
		},
		{
			name: "Communikeys negative shard",
			yaml: `soul_factory:
  communikeys_communities:
    - definition_address: "32222:` + validPubkey + `:` + validPubkey + `"
      list_author: "` + validPubkey + `"
      purposes: ["apps"]
      shard: -1
`,
			want: "soul_factory.communikeys_communities[0].shard must be 0/1 (unsharded) or >= 2",
		},
		{
			name: "invalid Concord community id",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "not-hex"
      invite_bundle_env: "FLEET_CONCORD_INVITE"
`,
			want: "soul_factory.concord_communities[0].community_id",
		},
		{
			name: "Concord community without invite source",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "` + validPubkey + `"
`,
			want: "requires exactly one of invite_bundle_env, invite_bundle_file, or invite_bundle_sealed_file",
		},
		{
			name: "Concord community with two invite sources",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "` + validPubkey + `"
      invite_bundle_env: "FLEET_CONCORD_INVITE"
      invite_bundle_file: "/run/secrets/concord.json"
`,
			want: "requires exactly one of invite_bundle_env, invite_bundle_file, or invite_bundle_sealed_file",
		},
		{
			name: "Concord community with sealed and plaintext invite sources",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "` + validPubkey + `"
      invite_bundle_env: "FLEET_CONCORD_INVITE"
      invite_bundle_sealed_file: "/run/secrets/concord.sealed"
`,
			want: "requires exactly one of invite_bundle_env, invite_bundle_file, or invite_bundle_sealed_file",
		},
		{
			name: "Concord community with relative sealed custody file",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "` + validPubkey + `"
      invite_bundle_sealed_file: "secrets/concord.sealed"
`,
			want: "invite_bundle_sealed_file must be an absolute secret path",
		},
		{
			name: "Concord community with relative invite file",
			yaml: `soul_factory:
  concord_communities:
    - community_id: "` + validPubkey + `"
      invite_bundle_file: "secrets/concord.json"
`,
			want: "invite_bundle_file must be an absolute secret path",
		},
		{
			name: "workspace missing private key ref",
			yaml: `soul_factory:
  enabled: true
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
  workspace_gitea_url: "https://git.example"
  workspace_agent_memory_mcp_url_ref: "config://souls/agent-memory"
`,
			want: "soul_factory.workspace_private_key_ref is required",
		},
		{
			name: "agent runtime with empty entry",
			yaml: `soul_factory:
  enabled: true
  agent_runtimes: ["openclaw", " "]
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.agent_runtimes",
		},
		{
			name: "agent runtime with malformed target",
			yaml: `soul_factory:
  enabled: true
  agent_runtimes: ["Open Claw!"]
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "soul_factory.agent_runtimes",
		},
		{
			name: "agent runtime with duplicate target",
			yaml: `soul_factory:
  enabled: true
  agent_runtimes: ["openclaw", "metiq", "OPENCLAW"]
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "duplicates runtime target",
		},
		{
			name: "runtime pubkey target is not enabled",
			yaml: `soul_factory:
  enabled: true
  agent_runtimes: ["openclaw"]
  runtime_pubkeys:
    metiq: ["` + validPubkey + `"]
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "runtime_pubkeys target \"metiq\" is not enabled",
		},
		{
			name: "runtime pubkey is invalid",
			yaml: `soul_factory:
  enabled: true
  agent_runtimes: ["openclaw", "metiq"]
  runtime_pubkeys:
    metiq: ["not-hex"]
  relays: ["wss://relay.example"]
  authorized_pubkeys: ["` + validPubkey + `"]
  signet_bunker_uri: "bunker://` + validPubkey + `"
  llm_base_url: "https://llm.example"
  llm_model: "soul-model"
  llm_api_key: "secret"
`,
			want: "runtime_pubkeys.metiq requires at least one 64-character hex pubkey",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0o644); err != nil {
				t.Fatalf("writing temp config: %v", err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadWorkerPressureConfigOverridesDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`worker_pressure:
  memory_warning_min_gb: 12
  memory_warning_min_ratio: 0.25
  thermal_warning_c: 80
`), 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.WorkerPressure.MemoryWarningMinGB != 12 {
		t.Fatalf("MemoryWarningMinGB = %d, want 12", cfg.WorkerPressure.MemoryWarningMinGB)
	}
	if cfg.WorkerPressure.MemoryWarningRatio != 0.25 {
		t.Fatalf("MemoryWarningRatio = %v, want 0.25", cfg.WorkerPressure.MemoryWarningRatio)
	}
	if cfg.WorkerPressure.DiskWarningMinGB != 40 {
		t.Fatalf("DiskWarningMinGB default = %d, want 40", cfg.WorkerPressure.DiskWarningMinGB)
	}
	if cfg.WorkerPressure.ThermalWarningC != 80 {
		t.Fatalf("ThermalWarningC = %v, want 80", cfg.WorkerPressure.ThermalWarningC)
	}
}

func TestValidateWorkerPressureRejectsUnsafeThresholds(t *testing.T) {
	cfg := Defaults()
	cfg.WorkerPressure.MemoryWarningMinGB = 1
	cfg.WorkerPressure.MemoryCriticalMinGB = 2
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "memory_warning_min_gb") {
		t.Fatalf("validate() error = %v, want memory threshold ordering error", err)
	}
}

func TestLoadRejectsRemovedAuthKeys(t *testing.T) {
	t.Run("jwt_secret yaml", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("auth:\n  jwt_secret: test-secret\n"), 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "auth.jwt_secret has been removed") {
			t.Fatalf("Load() error = %v, want removed jwt_secret error", err)
		}
	})

	t.Run("nip98_enabled yaml", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("auth:\n  enabled: true\n  nip98_enabled: true\n"), 0o644); err != nil {
			t.Fatalf("writing temp config: %v", err)
		}
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), "auth.nip98_enabled has been removed") {
			t.Fatalf("Load() error = %v, want removed nip98_enabled error", err)
		}
	})

	t.Run("jwt_secret env", func(t *testing.T) {
		t.Setenv("BAHIA_AUTH_JWT_SECRET", "test-secret")
		_, err := Load("")
		if err == nil || !strings.Contains(err.Error(), "auth.jwt_secret has been removed") {
			t.Fatalf("Load() error = %v, want removed jwt_secret error", err)
		}
	})
}

func TestLoadFromEnvVars_DoubleUnderscore(t *testing.T) {
	// Double-underscore should still work as an explicit separator.
	t.Setenv("BAHIA_DB__HOST", "legacy-host")
	t.Setenv("BAHIA_DB__MAX_OPEN_CONNS", "77")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.DB.Host != "legacy-host" {
		t.Errorf("DB.Host = %q, want %q (via double-underscore)", cfg.DB.Host, "legacy-host")
	}
	if cfg.DB.MaxOpenConns != 77 {
		t.Errorf("DB.MaxOpenConns = %d, want %d (via double-underscore)", cfg.DB.MaxOpenConns, 77)
	}
}

func TestLoadNestedRuntimeConfigFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`runtime:
  type: docker
  docker_host: unix:///legacy.sock
  podman_host: unix:///run/podman/flat.sock
  default:
    type: compose
    execution_mode: cli
    docker_host: tcp://default:2375
    podman_host: unix:///run/podman/default.sock
    compose_dir: /srv/bahia/default
    bahia_owned: true
  environments:
    production:
      endpoint_ref: prod-docker
      execution_mode: cli
      compose_dir: /srv/bahia/production
      bahia_owned: false
      docker_host: tcp://prod:2375
      podman_host: unix:///run/podman/prod.sock
    staging:
      type: kubernetes
      kube_context: staging-cluster
      kube_namespace: staging
  endpoints:
    prod-docker:
      docker_host: tcp://docker-prod.example.com:2376
      ca_cert_file: /etc/bahia/docker/ca.pem
      client_cert_file: /etc/bahia/docker/cert.pem
      client_key_file: /etc/bahia/docker/key.pem
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.Runtime.PodmanHost != "unix:///run/podman/flat.sock" || cfg.Runtime.Default.PodmanHost != "unix:///run/podman/default.sock" || cfg.Runtime.Environments["production"].PodmanHost != "unix:///run/podman/prod.sock" {
		t.Fatalf("Podman hosts not loaded: %+v", cfg.Runtime)
	}
	if cfg.Runtime.Type != "docker" {
		t.Errorf("legacy Runtime.Type = %q, want docker", cfg.Runtime.Type)
	}
	if cfg.Runtime.Default.Type != "compose" {
		t.Errorf("Runtime.Default.Type = %q, want compose", cfg.Runtime.Default.Type)
	}
	if cfg.Runtime.Default.ComposeDir != "/srv/bahia/default" {
		t.Errorf("Runtime.Default.ComposeDir = %q", cfg.Runtime.Default.ComposeDir)
	}
	if cfg.Runtime.Default.ExecutionMode != "cli" {
		t.Errorf("Runtime.Default.ExecutionMode = %q", cfg.Runtime.Default.ExecutionMode)
	}
	if cfg.Runtime.Default.BahiaOwned == nil || !*cfg.Runtime.Default.BahiaOwned {
		t.Errorf("Runtime.Default.BahiaOwned = %v, want true", cfg.Runtime.Default.BahiaOwned)
	}
	prod := cfg.Runtime.Environments["production"]
	if prod.ComposeDir != "/srv/bahia/production" || prod.ExecutionMode != "cli" || prod.DockerHost != "tcp://prod:2375" || prod.EndpointRef != "prod-docker" {
		t.Errorf("production runtime target = %+v", prod)
	}
	if prod.BahiaOwned == nil || *prod.BahiaOwned {
		t.Errorf("production BahiaOwned = %v, want false", prod.BahiaOwned)
	}
	staging := cfg.Runtime.Environments["staging"]
	if staging.Type != "kubernetes" || staging.KubeContext != "staging-cluster" || staging.KubeNamespace != "staging" {
		t.Errorf("staging runtime target = %+v", staging)
	}
	endpoint := cfg.Runtime.Endpoints["prod-docker"]
	if endpoint.DockerHost != "tcp://docker-prod.example.com:2376" || endpoint.ClientKeyFile == "" {
		t.Errorf("runtime endpoint not loaded: %+v", endpoint)
	}
}

func TestLoadRelaySidecarConfigFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`nostr:
  private_key: ""
  browser_relays:
    - "ws://localhost:3000/relay"
  sidecar:
    enabled: true
    listen_addr: "127.0.0.1:3334"
    public_url: "ws://localhost:3000/relay"
    backend_url: "wss://relay.example:3334"
    data_dir: "/tmp/bahia-relay"
    mirror_external: false
    event_retention: 168h
    request_retention: 24h
    auth_private_key: ""
    max_query_limit: 250
    subscriber_queue_size: 4096
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.Nostr.Sidecar.Enabled {
		t.Fatal("expected sidecar enabled")
	}
	if cfg.Nostr.Sidecar.ListenAddr != "127.0.0.1:3334" {
		t.Errorf("ListenAddr = %q", cfg.Nostr.Sidecar.ListenAddr)
	}
	if cfg.Nostr.Sidecar.EventRetention != 168*time.Hour {
		t.Errorf("EventRetention = %s", cfg.Nostr.Sidecar.EventRetention)
	}
	if cfg.Nostr.Sidecar.BackendURL != "wss://relay.example:3334" {
		t.Errorf("BackendURL = %q", cfg.Nostr.Sidecar.BackendURL)
	}
	if got := cfg.Nostr.BrowserRelays; len(got) != 1 || got[0] != "ws://localhost:3000/relay" {
		t.Fatalf("BrowserRelays = %#v", got)
	}
	if cfg.Nostr.Sidecar.SubscriberQueueSize != 4096 {
		t.Errorf("SubscriberQueueSize = %d, want 4096", cfg.Nostr.Sidecar.SubscriberQueueSize)
	}
}

func TestNormalizeNostrRelaysFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`nostr:
  relays:
    - " wss://relay-backend.example "
    - "wss://relay-backend.example"
  browser_relays:
    - "wss://relay-browser.example"
    - ""
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	assertStringSlice(t, cfg.Nostr.Relays, []string{"wss://relay-backend.example"})
	assertStringSlice(t, cfg.Nostr.BrowserRelays, []string{"wss://relay-browser.example"})
}

func TestNostrRelayPolicySourcesAreIndependent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`nostr:
  relays:
    - " wss://legacy-service.example "
  service_relays:
    - "wss://service-write.example"
    - "wss://service-write.example"
  browser_relays:
    - "wss://browser-read.example"
  contextvm_relays:
    - "wss://contextvm-request.example"
  relay_auth_unavailable: "exclude_and_fail"
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	assertStringSlice(t, cfg.Nostr.ServiceRelays, []string{"wss://service-write.example"})
	assertStringSlice(t, cfg.Nostr.Relays, []string{"wss://service-write.example"})
	assertStringSlice(t, cfg.Nostr.ServiceRelayPolicyRelays(), []string{"wss://service-write.example"})
	assertStringSlice(t, cfg.Nostr.BrowserRelayPolicyRelays(), []string{"wss://browser-read.example"})
	assertStringSlice(t, cfg.Nostr.ContextVMRelays, []string{"wss://contextvm-request.example"})
	assertStringSlice(t, cfg.Nostr.ContextVMRelayPolicyRelays(), []string{"wss://contextvm-request.example"})
	if cfg.Nostr.RelayAuthUnavailableSemantics() != RelayAuthUnavailableExcludeAndFail {
		t.Fatalf("RelayAuthUnavailableSemantics() = %q", cfg.Nostr.RelayAuthUnavailableSemantics())
	}
}

func TestNostrRelayPolicyCompatibilityFallbacks(t *testing.T) {
	cfg := Defaults()
	cfg.Nostr.Relays = []string{"wss://service-compat.example"}
	cfg.Nostr.BrowserRelays = []string{"wss://browser.example"}
	cfg.Nostr.ContextVMRelays = nil // clear defaults to test fallback behavior

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() error: %v", err)
	}

	assertStringSlice(t, cfg.Nostr.ServiceRelays, []string{"wss://service-compat.example"})
	assertStringSlice(t, cfg.Nostr.ServiceRelayPolicyRelays(), []string{"wss://service-compat.example"})
	if len(cfg.Nostr.ContextVMRelays) != 0 {
		t.Fatalf("ContextVMRelays = %#v, want empty configured source", cfg.Nostr.ContextVMRelays)
	}
	assertStringSlice(t, cfg.Nostr.ContextVMRelayPolicyRelays(), []string{"wss://browser.example"})
	if cfg.Nostr.RelayAuthUnavailablePolicy != RelayAuthUnavailableExcludeAndFail {
		t.Fatalf("RelayAuthUnavailablePolicy = %q", cfg.Nostr.RelayAuthUnavailablePolicy)
	}
}

func TestNostrDMRelayListsAreExplicitAndSeparated(t *testing.T) {
	cfg := Defaults()
	cfg.Nostr.BrowserRelays = []string{"wss://browser.example"}
	cfg.Nostr.ContextVMRelays = []string{"wss://contextvm.example"}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() error: %v", err)
	}
	if len(cfg.Nostr.EnabledDMRelayLists()) != 0 {
		t.Fatalf("EnabledDMRelayLists() = %#v, want no default DM receive readiness", cfg.Nostr.EnabledDMRelayLists())
	}

	cfg = Defaults()
	cfg.Nostr.PrivateKey = "test-secret-key"
	cfg.Notifications.Enabled = true
	cfg.Notifications.NostrDM = true
	cfg.Nostr.BrowserRelays = []string{"wss://browser.example"}
	cfg.Nostr.ContextVMRelays = []string{"wss://contextvm.example"}
	cfg.Nostr.ControlledRelays = []string{"wss://browser.example", "wss://contextvm.example"}
	cfg.Nostr.DMRelayLists = []DMRelayListConfig{{
		Enabled:  true,
		Feature:  " Notifications ",
		Identity: " Service ",
		Relays:   []string{" wss://dm.example "},
	}}
	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() explicit DM relay list error: %v", err)
	}
	enabled := cfg.Nostr.EnabledDMRelayLists()
	if len(enabled) != 1 {
		t.Fatalf("EnabledDMRelayLists() length = %d", len(enabled))
	}
	if enabled[0].Feature != DMRelayListFeatureNotifications || enabled[0].Identity != DMRelayListIdentityService {
		t.Fatalf("DM relay list not normalized: %#v", enabled[0])
	}
	assertStringSlice(t, enabled[0].Relays, []string{"wss://dm.example"})
	assertStringSlice(t, cfg.Nostr.BrowserRelayPolicyRelays(), []string{"wss://browser.example"})
	assertStringSlice(t, cfg.Nostr.ContextVMRelayPolicyRelays(), []string{"wss://contextvm.example"})
}

func TestNostrDMRelayListValidationRequiresDMEnabledFeature(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{
			name: "notifications dm disabled",
			mutate: func(cfg *Config) {
				cfg.Nostr.PrivateKey = "test-secret-key"
				cfg.Notifications.Enabled = true
				cfg.Nostr.DMRelayLists = []DMRelayListConfig{{Enabled: true, Feature: DMRelayListFeatureNotifications, Identity: DMRelayListIdentityService, Relays: []string{"wss://dm.example"}}}
			},
			want: "notifications.enabled=true and notifications.nostr_dm=true",
		},
		{
			name: "unsupported feature",
			mutate: func(cfg *Config) {
				cfg.Nostr.PrivateKey = "test-secret-key"
				cfg.Notifications.Enabled = true
				cfg.Notifications.NostrDM = true
				cfg.Nostr.DMRelayLists = []DMRelayListConfig{{Enabled: true, Feature: "browser", Identity: DMRelayListIdentityService, Relays: []string{"wss://dm.example"}}}
			},
			want: "not a DM-enabled Bahia feature",
		},
		{
			name: "unsupported identity",
			mutate: func(cfg *Config) {
				cfg.Nostr.PrivateKey = "test-secret-key"
				cfg.Notifications.Enabled = true
				cfg.Notifications.NostrDM = true
				cfg.Nostr.DMRelayLists = []DMRelayListConfig{{Enabled: true, Feature: DMRelayListFeatureNotifications, Identity: "browser", Relays: []string{"wss://dm.example"}}}
			},
			want: "only \"service\" can be signed by Bahia",
		},
		{
			name: "no private key",
			mutate: func(cfg *Config) {
				cfg.Notifications.Enabled = true
				cfg.Notifications.NostrDM = true
				cfg.Nostr.DMRelayLists = []DMRelayListConfig{{Enabled: true, Feature: DMRelayListFeatureNotifications, Identity: DMRelayListIdentityService, Relays: []string{"wss://dm.example"}}}
			},
			want: "a service signer (nostr.private_key or nostr.signer) is required",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.mutate(cfg)
			err := cfg.validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validate() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestNostrRelayPolicyLoadsFromEnvironment(t *testing.T) {
	t.Setenv("BAHIA_NOSTR_SERVICE_RELAYS", "wss://service1.example, wss://service2.example")
	t.Setenv("BAHIA_NOSTR_BROWSER_RELAYS", "wss://browser.example")
	t.Setenv("BAHIA_NOSTR_CONTEXTVM_RELAYS", "wss://contextvm.example")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	assertStringSlice(t, cfg.Nostr.ServiceRelayPolicyRelays(), []string{"wss://service1.example", "wss://service2.example"})
	assertStringSlice(t, cfg.Nostr.BrowserRelayPolicyRelays(), []string{"wss://browser.example"})
	assertStringSlice(t, cfg.Nostr.ContextVMRelayPolicyRelays(), []string{"wss://contextvm.example"})
}

func TestNostrRelayAdministrationDefaultDisabled(t *testing.T) {
	cfg := Defaults()
	if cfg.Nostr.RelayAdministration.Enabled {
		t.Fatal("relay administration must be disabled by default")
	}
	if cfg.Nostr.RelayAdministration.AdministratorPrivateKeyRef != "" {
		t.Fatalf("AdministratorPrivateKeyRef = %q, want empty", cfg.Nostr.RelayAdministration.AdministratorPrivateKeyRef)
	}
	if len(cfg.Nostr.RelayAdministration.Targets) != 0 {
		t.Fatalf("Targets = %#v, want empty", cfg.Nostr.RelayAdministration.Targets)
	}
}

func TestNostrRelayAdministrationEnabledValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(strings.Join([]string{
		"nostr:",
		"  relay_administration:",
		"    enabled: true",
		"    administrator_private_key_ref: \"secret://relay-admin/sidecar\"",
		"    targets:",
		"      - ref: \" sidecar \"",
		"        relay_url: \" wss://relay.example.com/nostr/ \"",
		"        http_url: \" https://relay.example.com/relay/ \"",
		"        authorization: \" BAHIA_OWNED \"",
		"        administrator_pubkeys:",
		"          - \"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\"",
		"          - \"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"",
		"",
	}, "\n"))
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	admin := cfg.Nostr.RelayAdministration
	if !admin.Enabled {
		t.Fatal("RelayAdministration.Enabled = false")
	}
	if admin.AdministratorPrivateKeyRef != "secret://relay-admin/sidecar" {
		t.Fatalf("AdministratorPrivateKeyRef = %q", admin.AdministratorPrivateKeyRef)
	}
	if len(admin.Targets) != 1 {
		t.Fatalf("Targets len = %d", len(admin.Targets))
	}
	target := admin.Targets[0]
	if target.Ref != "sidecar" || target.RelayURL != "wss://relay.example.com/nostr/" || target.HTTPURL != "https://relay.example.com/relay/" {
		t.Fatalf("target normalized incorrectly or pathful URL not preserved: %#v", target)
	}
	if target.Authorization != RelayAdministrationBahiaOwned {
		t.Fatalf("Authorization = %q", target.Authorization)
	}
	assertStringSlice(t, target.AdministratorPubkeys, []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
}

func TestNostrRelayAdministrationRejectsUnsafeEnabledConfig(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{
			name: "missing secret ref",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = RelayAdministrationConfig{Enabled: true}
			},
			want: "administrator_private_key_ref is required",
		},
		{
			name: "raw private key ref rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.AdministratorPrivateKeyRef = strings.Repeat("a", 64)
			},
			want: "must be a secret reference",
		},
		{
			name: "unasserted authorization rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.Targets[0].Authorization = "public_relay"
			},
			want: "authorization must be",
		},
		{
			name: "missing administrator pubkey rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.Targets[0].AdministratorPubkeys = nil
			},
			want: "requires administrator_pubkeys",
		},
		{
			name: "non relay url rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.Targets[0].RelayURL = "https://relay.example.com"
			},
			want: "scheme must be ws or wss",
		},
		{
			name: "external plaintext relay rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.Targets[0].RelayURL = "ws://relay.example.com"
			},
			want: "use wss",
		},
		{
			name: "external plaintext http endpoint rejected",
			mutate: func(cfg *Config) {
				cfg.Nostr.RelayAdministration = validRelayAdministrationConfig()
				cfg.Nostr.RelayAdministration.Targets[0].HTTPURL = "http://relay.example.com"
			},
			want: "use https",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Defaults()
			tt.mutate(cfg)
			err := cfg.validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validate() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func validRelayAdministrationConfig() RelayAdministrationConfig {
	return RelayAdministrationConfig{
		Enabled:                    true,
		AdministratorPrivateKeyRef: "secret://relay-admin/sidecar",
		Targets: []RelayAdministrationTarget{{
			Ref:                  "sidecar",
			RelayURL:             "wss://relay.example.com",
			Authorization:        RelayAdministrationBahiaAuthorized,
			AdministratorPubkeys: []string{strings.Repeat("b", 64)},
		}},
	}
}

func TestNostrRelayAuthUnavailablePolicyValidation(t *testing.T) {
	valid := Defaults()
	valid.Nostr.RelayAuthUnavailablePolicy = " EXCLUDE_AND_FAIL "
	if err := valid.validate(); err != nil {
		t.Fatalf("exclude_and_fail policy should validate: %v", err)
	}
	if valid.Nostr.RelayAuthUnavailablePolicy != RelayAuthUnavailableExcludeAndFail {
		t.Fatalf("RelayAuthUnavailablePolicy normalized to %q", valid.Nostr.RelayAuthUnavailablePolicy)
	}

	invalid := Defaults()
	invalid.Nostr.RelayAuthUnavailablePolicy = "fallback_to_rest"
	if err := invalid.validate(); err == nil || !strings.Contains(err.Error(), "nostr.relay_auth_unavailable") {
		t.Fatalf("validate() error = %v, want relay_auth_unavailable validation error", err)
	}
}

func TestLoadRejectsRemovedEncryptedRequestKeys(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		envKey      string
		envValue    string
		want        string
		replacement string
	}{
		{
			name:        "private relays yaml",
			yaml:        "nostr:\n  private_relays:\n    - wss://legacy-backend.example\n",
			want:        "nostr.private_relays has been removed",
			replacement: "use nostr.relays",
		},
		{
			name:        "private browser relays yaml",
			yaml:        "nostr:\n  private_browser_relays:\n    - wss://legacy-browser.example\n",
			want:        "nostr.private_browser_relays has been removed",
			replacement: "use nostr.browser_relays",
		},
		{
			name:        "encrypted request relays yaml",
			yaml:        "nostr:\n  encrypted_request_relays:\n    - wss://legacy-encrypted.example\n",
			want:        "nostr.encrypted_request_relays has been removed",
			replacement: "use nostr.relays",
		},
		{
			name:        "browser encrypted request relays yaml",
			yaml:        "nostr:\n  browser_encrypted_request_relays:\n    - wss://legacy-browser-encrypted.example\n",
			want:        "nostr.browser_encrypted_request_relays has been removed",
			replacement: "use nostr.browser_relays",
		},
		{
			name:        "private transport feature yaml",
			yaml:        "features:\n  private_nostr_transport: true\n",
			want:        "features.private_nostr_transport has been removed",
			replacement: "use the encrypted_nostr_requests discovery feature; configure nostr.private_key and Bahia browser relay discovery to enable it",
		},
		{
			name:        "private relays env",
			envKey:      "BAHIA_NOSTR_PRIVATE_RELAYS",
			envValue:    "wss://legacy-backend.example",
			want:        "nostr.private_relays has been removed",
			replacement: "use nostr.relays",
		},
		{
			name:        "private browser relays env",
			envKey:      "BAHIA_NOSTR_PRIVATE_BROWSER_RELAYS",
			envValue:    "wss://legacy-browser.example",
			want:        "nostr.private_browser_relays has been removed",
			replacement: "use nostr.browser_relays",
		},
		{
			name:        "encrypted request relays env",
			envKey:      "BAHIA_NOSTR_ENCRYPTED_REQUEST_RELAYS",
			envValue:    "wss://legacy-encrypted.example",
			want:        "nostr.encrypted_request_relays has been removed",
			replacement: "use nostr.relays",
		},
		{
			name:        "browser encrypted request relays env",
			envKey:      "BAHIA_NOSTR_BROWSER_ENCRYPTED_REQUEST_RELAYS",
			envValue:    "wss://legacy-browser-encrypted.example",
			want:        "nostr.browser_encrypted_request_relays has been removed",
			replacement: "use nostr.browser_relays",
		},
		{
			name:        "private transport feature env",
			envKey:      "BAHIA_FEATURES_PRIVATE_NOSTR_TRANSPORT",
			envValue:    "true",
			want:        "features.private_nostr_transport has been removed",
			replacement: "use the encrypted_nostr_requests discovery feature; configure nostr.private_key and Bahia browser relay discovery to enable it",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.yaml != "" {
				path = filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tt.yaml), 0o644); err != nil {
					t.Fatalf("writing temp config: %v", err)
				}
			}
			if tt.envKey != "" {
				t.Setenv(tt.envKey, tt.envValue)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), tt.replacement) {
				t.Fatalf("Load() error = %v, want %q and %q", err, tt.want, tt.replacement)
			}
		})
	}
}

func assertStringSlice(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("slice length = %d, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("slice[%d] = %q, want %q; full slice %#v", i, got[i], want[i], got)
		}
	}
}

func TestRelaySidecarValidation(t *testing.T) {
	t.Run("requires public URL", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.Sidecar.Enabled = true
		cfg.Nostr.Sidecar.PublicURL = ""
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "nostr.sidecar.public_url") {
			t.Fatalf("validate error = %v, want public_url requirement", err)
		}
	})

	t.Run("rejects plaintext external URLs", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.Sidecar.Enabled = true
		cfg.Nostr.Sidecar.BackendURL = "ws://relay.example:3334"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "nostr.sidecar.backend_url") {
			t.Fatalf("validate error = %v, want secure backend URL requirement", err)
		}
	})

	// Production Compose: the sidecar listens on every interface of its
	// container, browsers reach it over TLS, and the daemon dials it by its
	// name on the shared container network.
	t.Run("accepts a container network name for the daemon's address", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.Sidecar.Enabled = true
		cfg.Nostr.Sidecar.ListenAddr = "0.0.0.0:3334"
		cfg.Nostr.Sidecar.PublicURL = "wss://bahia.example/relay"
		cfg.Nostr.Sidecar.BackendURL = "ws://bahia-relay:3334/relay"
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
		for _, routable := range []string{"ws://relay.example:3334", "ws://192.168.40.104:3334", "ws://[fd00::1]:3334"} {
			cfg.Nostr.Sidecar.BackendURL = routable
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "nostr.sidecar.backend_url") {
				t.Fatalf("%s: validate error = %v, want refusal", routable, err)
			}
		}
		// Browsers never get a plaintext address that is not loopback.
		cfg.Nostr.Sidecar.BackendURL = "ws://bahia-relay:3334/relay"
		cfg.Nostr.Sidecar.PublicURL = "ws://bahia-relay:3334/relay"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "nostr.sidecar.public_url") {
			t.Fatalf("validate error = %v, want public_url refusal", err)
		}
	})

	t.Run("rejects legacy wildcard plaintext sidecar", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.Sidecar.Enabled = true
		cfg.Nostr.Sidecar.ListenAddr = "0.0.0.0:3334"
		cfg.Nostr.Sidecar.PublicURL = "ws://localhost:3334"
		cfg.Nostr.Sidecar.BackendURL = "ws://localhost:3334"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "must use wss when listen_addr is non-loopback") {
			t.Fatalf("validate error = %v, want wildcard plaintext rejection", err)
		}
	})

	t.Run("accepts TLS external URLs", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.Sidecar.Enabled = true
		cfg.Nostr.Sidecar.PublicURL = "wss://relay.example"
		cfg.Nostr.Sidecar.BackendURL = "wss://relay.example"
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
	})

	t.Run("bounds subscriber queue size", func(t *testing.T) {
		for _, size := range []int{0, -1, MaxRelaySidecarSubscriberQueueSize + 1} {
			cfg := Defaults()
			cfg.Nostr.Sidecar.Enabled = true
			cfg.Nostr.Sidecar.SubscriberQueueSize = size
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "nostr.sidecar.subscriber_queue_size") {
				t.Fatalf("size %d: validate error = %v, want subscriber_queue_size bound", size, err)
			}
		}
		for _, size := range []int{1, MaxRelaySidecarSubscriberQueueSize} {
			cfg := Defaults()
			cfg.Nostr.Sidecar.Enabled = true
			cfg.Nostr.Sidecar.SubscriberQueueSize = size
			if err := cfg.validate(); err != nil {
				t.Fatalf("size %d: validate error = %v", size, err)
			}
		}
	})
}

func TestOCIRejectsBundledServiceAccountHash(t *testing.T) {
	cfg := Defaults()
	cfg.DevMode = true // the globally shared credential is unsafe even in development
	cfg.OCI.ServiceAccounts = []OCIServiceAccountConfig{{
		Username:     "hive-ci",
		PasswordHash: "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy",
	}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "bundled password hash") {
		t.Fatalf("Validate() error = %v, want bundled password hash rejection", err)
	}
}

func TestPrivilegedRouteConfigValidation(t *testing.T) {
	t.Run("adoption requires auth", func(t *testing.T) {
		cfg := Defaults()
		cfg.Adoption.Enabled = true
		cfg.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "auth.enabled=true") {
			t.Fatalf("validate error = %v, want auth requirement", err)
		}
	})

	t.Run("adoption has a compose root and requires one", func(t *testing.T) {
		cfg := Defaults()
		if cfg.Adoption.ComposeRoot == "" {
			t.Fatal("no default adoption.compose_root")
		}
		cfg.Auth.Enabled = true
		cfg.Adoption.Enabled = true
		cfg.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		cfg.Adoption.ComposeRoot = "  "
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "adoption.compose_root") {
			t.Fatalf("validate error = %v, want compose root requirement", err)
		}
	})

	t.Run("adoption requires allowlist", func(t *testing.T) {
		cfg := Defaults()
		cfg.Auth.Enabled = true
		cfg.Adoption.Enabled = true
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "adoption operator allowlist") {
			t.Fatalf("validate error = %v, want adoption allowlist requirement", err)
		}
	})

	t.Run("direct runtime requires allowlist", func(t *testing.T) {
		cfg := Defaults()
		cfg.Auth.Enabled = true
		cfg.DirectRuntime.Enabled = true
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "direct_runtime_actions operator allowlist") {
			t.Fatalf("validate error = %v, want direct runtime allowlist requirement", err)
		}
	})

	t.Run("enabled with auth and allowlists is valid", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.PrivateKey = "test-secret-key"
		cfg.Auth.Enabled = true
		cfg.Adoption.Enabled = true
		cfg.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		cfg.DirectRuntime.Enabled = true
		cfg.DirectRuntime.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		cfg.LLM.Enabled = true
		cfg.LLM.AllowedSubjects = []string{"llm-ops"}
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
	})

	t.Run("runtime endpoint requires docker host", func(t *testing.T) {
		cfg := Defaults()
		cfg.Runtime.Endpoints["prod"] = RuntimeEndpointConfig{}
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "runtime endpoint \"prod\" requires docker_host") {
			t.Fatalf("validate error = %v, want endpoint docker_host requirement", err)
		}
	})

	t.Run("runtime endpoint requires cert key pair", func(t *testing.T) {
		cfg := Defaults()
		cfg.Runtime.Endpoints["prod"] = RuntimeEndpointConfig{DockerHost: "tcp://docker:2376", ClientCertFile: "cert.pem"}
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "requires both client_cert_file and client_key_file") {
			t.Fatalf("validate error = %v, want endpoint cert pair requirement", err)
		}
	})

	t.Run("runtime endpoint refs must exist", func(t *testing.T) {
		cfg := Defaults()
		cfg.Runtime.Environments["prod"] = RuntimeTargetConfig{EndpointRef: "missing"}
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), `endpoint_ref "missing" is not configured`) {
			t.Fatalf("validate error = %v, want unknown endpoint_ref requirement", err)
		}
	})

	t.Run("auth enabled satisfies privileged auth method", func(t *testing.T) {
		cfg := Defaults()
		cfg.Nostr.PrivateKey = "test-secret-key"
		cfg.Auth.Enabled = true
		cfg.Adoption.Enabled = true
		cfg.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
	})
}

func TestCashuConfigValidation(t *testing.T) {
	cfg := Defaults()
	cfg.Cashu.Enabled = true
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "cashu.enabled=true is unsupported") {
		t.Fatalf("validate error = %v, want unsupported cashu live-mode requirement", err)
	}

	cfg.Cashu.MintURL = "https://mint.example.com"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "cashu.enabled=true is unsupported") {
		t.Fatalf("validate with mint URL error = %v, want unsupported cashu live-mode requirement", err)
	}
}

func TestQdrantConfigValidation(t *testing.T) {
	t.Run("url requires api key by default", func(t *testing.T) {
		cfg := Defaults()
		cfg.Qdrant.URL = "https://qdrant.example.com/"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "qdrant.api_key") {
			t.Fatalf("validate error = %v, want qdrant.api_key requirement", err)
		}
	})

	t.Run("url with api key is valid and normalized", func(t *testing.T) {
		cfg := Defaults()
		cfg.Qdrant.URL = " https://qdrant.example.com/ "
		cfg.Qdrant.APIKey = " secret "
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
		if cfg.Qdrant.URL != "https://qdrant.example.com" || cfg.Qdrant.APIKey != "secret" {
			t.Fatalf("qdrant config not normalized: %+v", cfg.Qdrant)
		}
	})

	t.Run("explicit unauthenticated local mode is valid", func(t *testing.T) {
		cfg := Defaults()
		cfg.Qdrant.URL = "http://localhost:6333"
		cfg.Qdrant.AllowUnauthenticatedLocal = true
		if err := cfg.validate(); err != nil {
			t.Fatalf("validate error = %v", err)
		}
	})

	t.Run("unauthenticated remote mode is rejected", func(t *testing.T) {
		cfg := Defaults()
		cfg.Qdrant.URL = "https://qdrant.example.com"
		cfg.Qdrant.AllowUnauthenticatedLocal = true
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "allow_unauthenticated_local") {
			t.Fatalf("validate error = %v, want unauthenticated local-only requirement", err)
		}
	})

	t.Run("invalid url fails", func(t *testing.T) {
		cfg := Defaults()
		cfg.Qdrant.URL = "://bad-url"
		cfg.Qdrant.APIKey = "secret"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "qdrant.url") {
			t.Fatalf("validate error = %v, want qdrant.url requirement", err)
		}
	})
}

// Adoption and direct runtime actions derive nothing from the raw service
// key: secrets resolve through the secret store, canonical state is signed
// and read through the injected Keyer. A remote signer serves them.
func TestAdoptionAndDirectRuntimeAcceptRemoteSigners(t *testing.T) {
	for name, enable := range map[string]func(*Config){
		"adoption": func(c *Config) {
			c.Adoption.Enabled = true
			c.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		},
		"direct runtime": func(c *Config) {
			c.DirectRuntime.Enabled = true
			c.DirectRuntime.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Defaults()
			cfg.Auth.Enabled = true
			enable(cfg)
			cfg.Nostr.PublicKey = strings.Repeat("cd", 32)
			cfg.Nostr.Signer.Method = NostrSignerNIP55L
			if err := cfg.validate(); err != nil {
				t.Fatalf("validate with the NIP-55L signer: %v", err)
			}
		})
	}
}

func TestLoadPrivilegedRouteConfigFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := []byte(`auth:
  enabled: true
nostr:
  private_key: test-secret-key
adoption:
  enabled: true
  allow_compose_takeover: true
  allowed_subjects:
    - ops-user
  allowed_pubkeys:
    - abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01
  allowed_emails:
    - ops@example.com
direct_runtime_actions:
  enabled: true
  allowed_subjects:
    - runtime-user
  allowed_pubkeys:
    - abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01abcdef01
llm:
  enabled: true
  allowed_subjects:
    - llm-ops
`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if !cfg.Adoption.Enabled || !cfg.Adoption.AllowComposeTakeover || len(cfg.Adoption.AllowedSubjects) != 1 || cfg.Adoption.AllowedSubjects[0] != "ops-user" {
		t.Fatalf("adoption config not loaded: %+v", cfg.Adoption)
	}
	if !cfg.DirectRuntime.Enabled || len(cfg.DirectRuntime.AllowedSubjects) != 1 || cfg.DirectRuntime.AllowedSubjects[0] != "runtime-user" {
		t.Fatalf("direct runtime config not loaded: %+v", cfg.DirectRuntime)
	}
	if len(cfg.LLM.AllowedSubjects) != 1 || cfg.LLM.AllowedSubjects[0] != "llm-ops" {
		t.Fatalf("llm operator allowlist config not loaded: %+v", cfg.LLM)
	}
}

func TestLoadRejectsRemovedLLMOperationalREST(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("llm:\n  allow_operational_rest: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "llm.allow_operational_rest was removed") {
		t.Fatalf("Load() error = %v, want removed operational REST key", err)
	}
}

func TestLoadNestedRuntimeConfigFromEnvVars(t *testing.T) {
	t.Setenv("BAHIA_RUNTIME__DEFAULT__TYPE", "compose")
	t.Setenv("BAHIA_RUNTIME__DEFAULT__COMPOSE_DIR", "/srv/bahia/default")
	t.Setenv("BAHIA_RUNTIME__DEFAULT__BAHIA_OWNED", "true")
	t.Setenv("BAHIA_RUNTIME__ENVIRONMENTS__production__DOCKER_HOST", "tcp://prod:2375")
	t.Setenv("BAHIA_RUNTIME__ENVIRONMENTS__production__ENDPOINT_REF", "prod")
	t.Setenv("BAHIA_RUNTIME__ENVIRONMENTS__production__COMPOSE_DIR", "/srv/bahia/production")
	t.Setenv("BAHIA_RUNTIME__ENVIRONMENTS__production__BAHIA_OWNED", "false")
	t.Setenv("BAHIA_RUNTIME__ENDPOINTS__prod__DOCKER_HOST", "tcp://docker-prod:2376")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.Runtime.Default.Type != "compose" {
		t.Errorf("Runtime.Default.Type = %q, want compose", cfg.Runtime.Default.Type)
	}
	if cfg.Runtime.Default.ComposeDir != "/srv/bahia/default" {
		t.Errorf("Runtime.Default.ComposeDir = %q", cfg.Runtime.Default.ComposeDir)
	}
	if cfg.Runtime.Default.BahiaOwned == nil || !*cfg.Runtime.Default.BahiaOwned {
		t.Errorf("Runtime.Default.BahiaOwned = %v, want true", cfg.Runtime.Default.BahiaOwned)
	}
	prod, ok := cfg.Runtime.Environments["production"]
	if !ok {
		t.Fatalf("missing production environment target: %+v", cfg.Runtime.Environments)
	}
	if prod.DockerHost != "tcp://prod:2375" || prod.ComposeDir != "/srv/bahia/production" || prod.EndpointRef != "prod" {
		t.Errorf("production runtime target = %+v", prod)
	}
	if prod.BahiaOwned == nil || *prod.BahiaOwned {
		t.Errorf("production BahiaOwned = %v, want false", prod.BahiaOwned)
	}
	if cfg.Runtime.Endpoints["prod"].DockerHost != "tcp://docker-prod:2376" {
		t.Errorf("runtime endpoint env config = %+v", cfg.Runtime.Endpoints)
	}
}

func TestLoadEnvOverridesDefaults(t *testing.T) {
	// Without env vars, defaults should apply.
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Server.Port != 8080 {
		t.Fatalf("default Server.Port = %d, want 8080", cfg.Server.Port)
	}

	// With an env var, it should override the default.
	t.Setenv("BAHIA_SERVER_PORT", "4444")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.Server.Port != 4444 {
		t.Errorf("Server.Port = %d, want %d after env override", cfg.Server.Port, 4444)
	}
}

func TestServerAddress(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"127.0.0.1", "127.0.0.1:9090"},
		{"localhost", "localhost:9090"},
		{"::1", "[::1]:9090"},
		{"[::1]", "[::1]:9090"},
		{"", ":9090"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			cfg := &Config{Server: ServerConfig{Host: tc.host, Port: 9090}}
			if got := cfg.ServerAddress(); got != tc.want {
				t.Errorf("expected address %s, got %s", tc.want, got)
			}
		})
	}
}

func TestAuthBootstrapOwnerPubkeysNormalization(t *testing.T) {
	cfg := Defaults()
	pkAUpper := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	pkALower := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pkBLower := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cfg.Auth.BootstrapOwnerPubkeys = []string{"  " + pkAUpper + "  ", pkALower, pkBLower, "   "}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() error = %v", err)
	}

	if len(cfg.Auth.BootstrapOwnerPubkeys) != 2 {
		t.Fatalf("len(BootstrapOwnerPubkeys) = %d, want 2", len(cfg.Auth.BootstrapOwnerPubkeys))
	}
	if cfg.Auth.BootstrapOwnerPubkeys[0] != pkALower {
		t.Fatalf("first bootstrap owner = %q, want %q", cfg.Auth.BootstrapOwnerPubkeys[0], pkALower)
	}
	if cfg.Auth.BootstrapOwnerPubkeys[1] != pkBLower {
		t.Fatalf("second bootstrap owner = %q, want %q", cfg.Auth.BootstrapOwnerPubkeys[1], pkBLower)
	}
}

func TestAuthBootstrapOwnerPubkeysValidation(t *testing.T) {
	cfg := Defaults()
	cfg.Auth.BootstrapOwnerPubkeys = []string{"not-hex"}

	err := cfg.validate()
	if err == nil || !strings.Contains(err.Error(), "auth.bootstrap_owner_pubkeys") {
		t.Fatalf("validate() error = %v, want auth.bootstrap_owner_pubkeys validation error", err)
	}
}

func TestAuthBootstrapOwnerPubkeysEmptyListIsAllowed(t *testing.T) {
	cfg := Defaults()
	cfg.Auth.BootstrapOwnerPubkeys = []string{"   "}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if len(cfg.Auth.BootstrapOwnerPubkeys) != 0 {
		t.Fatalf("BootstrapOwnerPubkeys = %#v, want empty", cfg.Auth.BootstrapOwnerPubkeys)
	}
}

func TestPrivilegedFeatureValidationRequiresAuthAndOperatorAllowlists(t *testing.T) {
	adoptionNoAuth := Defaults()
	adoptionNoAuth.Adoption.Enabled = true
	if err := adoptionNoAuth.validate(); err == nil || !strings.Contains(err.Error(), "auth.enabled=true is required when adoption.enabled=true") {
		t.Fatalf("adoption without auth error = %v", err)
	}

	adoptionNoAllowlist := Defaults()
	adoptionNoAllowlist.Auth.Enabled = true
	adoptionNoAllowlist.Adoption.Enabled = true
	if err := adoptionNoAllowlist.validate(); err == nil || !strings.Contains(err.Error(), "adoption operator allowlist is required") {
		t.Fatalf("adoption without allowlist error = %v", err)
	}

	adoptionAllowed := Defaults()
	adoptionAllowed.Nostr.PrivateKey = "test-secret-key"
	adoptionAllowed.Auth.Enabled = true
	adoptionAllowed.Adoption.Enabled = true
	adoptionAllowed.Adoption.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
	if err := adoptionAllowed.validate(); err != nil {
		t.Fatalf("adoption with auth and allowlist should validate: %v", err)
	}

	directNoAuth := Defaults()
	directNoAuth.DirectRuntime.Enabled = true
	if err := directNoAuth.validate(); err == nil || !strings.Contains(err.Error(), "auth.enabled=true is required when direct_runtime_actions.enabled=true") {
		t.Fatalf("direct runtime without auth error = %v", err)
	}

	directNoAllowlist := Defaults()
	directNoAllowlist.Auth.Enabled = true
	directNoAllowlist.DirectRuntime.Enabled = true
	if err := directNoAllowlist.validate(); err == nil || !strings.Contains(err.Error(), "direct_runtime_actions operator allowlist is required") {
		t.Fatalf("direct runtime without allowlist error = %v", err)
	}

	directAllowed := Defaults()
	directAllowed.Nostr.PrivateKey = "test-secret-key"
	directAllowed.Auth.Enabled = true
	directAllowed.DirectRuntime.Enabled = true
	directAllowed.DirectRuntime.AllowedPubkeys = []string{strings.Repeat("ab", 32)}
	if err := directAllowed.validate(); err != nil {
		t.Fatalf("direct runtime with auth and allowlist should validate: %v", err)
	}

}

func TestRuntimeEndpointValidationRequiresKnownRefsAndCompleteTLS(t *testing.T) {
	missingHost := Defaults()
	missingHost.Runtime.Endpoints["prod-docker"] = RuntimeEndpointConfig{ClientCertFile: "/cert.pem", ClientKeyFile: "/key.pem"}
	if err := missingHost.validate(); err == nil || !strings.Contains(err.Error(), `runtime endpoint "prod-docker" requires docker_host`) {
		t.Fatalf("missing docker_host error = %v", err)
	}

	missingKey := Defaults()
	missingKey.Runtime.Endpoints["prod-docker"] = RuntimeEndpointConfig{DockerHost: "tcp://docker.example:2376", ClientCertFile: "/cert.pem"}
	if err := missingKey.validate(); err == nil || !strings.Contains(err.Error(), "requires both client_cert_file and client_key_file") {
		t.Fatalf("incomplete TLS pair error = %v", err)
	}

	unknownDefaultRef := Defaults()
	unknownDefaultRef.Runtime.Default.EndpointRef = "missing"
	if err := unknownDefaultRef.validate(); err == nil || !strings.Contains(err.Error(), `runtime.default.endpoint_ref "missing" is not configured`) {
		t.Fatalf("unknown default endpoint_ref error = %v", err)
	}

	unknownEnvRef := Defaults()
	unknownEnvRef.Runtime.Environments["production"] = RuntimeTargetConfig{EndpointRef: "missing"}
	if err := unknownEnvRef.validate(); err == nil || !strings.Contains(err.Error(), `runtime.environments.production.endpoint_ref "missing" is not configured`) {
		t.Fatalf("unknown environment endpoint_ref error = %v", err)
	}

	valid := Defaults()
	valid.Runtime.Endpoints["prod-docker"] = RuntimeEndpointConfig{
		DockerHost:     "tcp://docker.example:2376",
		CACertFile:     "/ca.pem",
		ClientCertFile: "/cert.pem",
		ClientKeyFile:  "/key.pem",
	}
	valid.Runtime.Default.EndpointRef = "prod-docker"
	valid.Runtime.Environments["production"] = RuntimeTargetConfig{EndpointRef: "prod-docker"}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid endpoint refs and TLS pair should validate: %v", err)
	}
}

func TestDNSDefaults(t *testing.T) {
	cfg := Defaults()
	if cfg.DNS.Enabled {
		t.Fatal("expected DNS disabled by default")
	}
	if cfg.DNS.DefaultTTL != 300 {
		t.Fatalf("DNS DefaultTTL = %d, want 300", cfg.DNS.DefaultTTL)
	}
	if cfg.DNS.ReconcileInterval != 30*time.Second {
		t.Fatalf("DNS ReconcileInterval = %s, want 30s", cfg.DNS.ReconcileInterval)
	}
	if !cfg.DNS.Projection.Services || !cfg.DNS.Projection.LLMRoutes || !cfg.DNS.Projection.MLEndpoints || !cfg.DNS.Projection.Workers {
		t.Fatal("expected all DNS projection sources enabled by default")
	}
}

func TestDNSValidationDisabledSkipsDNSRules(t *testing.T) {
	cfg := Defaults()
	cfg.DNS.Enabled = false
	cfg.DNS.DefaultTTL = 0
	cfg.DNS.ReconcileInterval = 0
	cfg.DNS.Zones = []DNSZoneConfig{{Name: "prod.cascadia", Visibility: "invalid", Backend: "missing"}}
	if err := cfg.validate(); err != nil {
		t.Fatalf("DNS disabled should skip DNS validation, got %v", err)
	}
}

func TestDNSMasqAgentValidation(t *testing.T) {
	newConfig := func(backend DNSBackendConfig) *Config {
		cfg := Defaults()
		cfg.DNS.Enabled = true
		cfg.DNS.Backends = map[string]DNSBackendConfig{"remote": backend}
		cfg.DNS.Zones = []DNSZoneConfig{{Name: "prod.cascadia", Visibility: "internal", Backend: "remote", TTL: 300}}
		cfg.DNS.Projection.EnvironmentZones = map[string]string{"prod": "prod.cascadia"}
		cfg.DNS.Projection.WorkerZone = "prod.cascadia"
		return cfg
	}
	validPubkey := strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		backend DNSBackendConfig
		wantErr string
	}{
		{name: "valid agent config without local dnsmasq fields", backend: DNSBackendConfig{Type: "dnsmasq_agent", AgentPubkey: validPubkey, AgentRelays: []string{"wss://relay.example"}}},
		{name: "missing pubkey", backend: DNSBackendConfig{Type: "dnsmasq_agent"}, wantErr: "agent_pubkey"},
		{name: "bad hex pubkey", backend: DNSBackendConfig{Type: "dnsmasq_agent", AgentPubkey: strings.Repeat("zz", 32)}, wantErr: "64-character hex"},
		{name: "bad relay URL rejected", backend: DNSBackendConfig{Type: "dnsmasq_agent", AgentPubkey: validPubkey, AgentRelays: []string{"http://not-a-relay.example"}}, wantErr: "agent_relays"},
		{name: "negative timeout rejected", backend: DNSBackendConfig{Type: "dnsmasq_agent", AgentPubkey: validPubkey, AgentTimeout: -time.Second}, wantErr: "agent_timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newConfig(tt.backend)
			err := cfg.validate()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validation error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("valid dnsmasq agent config rejected: %v", err)
			}
			got := cfg.DNS.Backends["remote"]
			if !got.AgentEncrypted {
				t.Fatal("agent_encrypted did not default to true")
			}
			if got.AgentTimeout != 15*time.Second {
				t.Fatalf("agent_timeout = %s, want 15s", got.AgentTimeout)
			}
		})
	}
}

func TestDNSValidationEnabled(t *testing.T) {
	validDNSConfig := func() *Config {
		cfg := Defaults()
		cfg.DNS.Enabled = true
		cfg.DNS.Backends = map[string]DNSBackendConfig{
			"fs": {Type: "fips", HostsPath: "/etc/fips/hosts"},
		}
		cfg.DNS.Zones = []DNSZoneConfig{
			{Name: "prod.cascadia", Visibility: "internal", Backend: "fs", TTL: 300},
			{Name: "edge.cascadia", Visibility: "edge", Backend: "fs", TTL: 60},
		}
		cfg.DNS.Projection.EnvironmentZones = map[string]string{"prod": "prod.cascadia"}
		cfg.DNS.Projection.WorkerZone = "edge.cascadia"
		return cfg
	}

	t.Run("valid", func(t *testing.T) {
		if err := validDNSConfig().validate(); err != nil {
			t.Fatalf("valid DNS config rejected: %v", err)
		}
	})

	t.Run("host overrides accept IPs and fully qualified names", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Projection.HostOverrides = map[string]string{
			"edge-01-docker": "192.168.40.104",
			"edge-02-docker": "2001:db8::104",
			"edge-03-docker": "edge-03.sharegap.net",
		}
		if err := cfg.validate(); err != nil {
			t.Fatalf("valid host overrides rejected: %v", err)
		}
	})

	for _, tt := range []struct {
		name      string
		overrides map[string]string
	}{
		{name: "host override key must not be empty", overrides: map[string]string{" ": "192.168.40.104"}},
		{name: "host override target must not be empty", overrides: map[string]string{"edge-01-docker": ""}},
		{name: "host override target must not be a bare name", overrides: map[string]string{"edge-01-docker": "edge-01"}},
		{name: "host override target must be a valid hostname", overrides: map[string]string{"edge-01-docker": "edge_01.sharegap.net"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validDNSConfig()
			cfg.DNS.Projection.HostOverrides = tt.overrides
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "dns.projection.host_overrides") {
				t.Fatalf("expected host_overrides validation error, got %v", err)
			}
		})
	}

	t.Run("default ttl required", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.DefaultTTL = 0
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "dns.default_ttl") {
			t.Fatalf("expected dns.default_ttl error, got %v", err)
		}
	})

	t.Run("reconcile interval required", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.ReconcileInterval = 0
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "dns.reconcile_interval") {
			t.Fatalf("expected dns.reconcile_interval error, got %v", err)
		}
	})

	t.Run("duplicate zone names", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Zones[1].Name = "prod.cascadia"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "duplicated") {
			t.Fatalf("expected duplicated zone error, got %v", err)
		}
	})

	t.Run("invalid visibility", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Zones[0].Visibility = "private"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "visibility") {
			t.Fatalf("expected visibility error, got %v", err)
		}
	})

	t.Run("zone backend must exist", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Zones[0].Backend = "missing"
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("expected missing backend error, got %v", err)
		}
	})

	t.Run("filesystem backend is not deployable", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Backends["fs"] = DNSBackendConfig{Type: "filesystem", RootDir: t.TempDir()}
		err := cfg.validate()
		if err == nil || !strings.Contains(err.Error(), "no operational activator is wired") || !strings.Contains(err.Error(), "choose dnsmasq, coredns, powerdns, or fips") {
			t.Fatalf("expected actionable filesystem backend rejection, got %v", err)
		}
	})

	t.Run("unsupported backend type", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Backends["fs"] = DNSBackendConfig{Type: "magical"}
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("expected unsupported backend error, got %v", err)
		}
	})

	t.Run("fips backend defaults hosts path", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Backends["fs"] = DNSBackendConfig{Type: "fips"}
		if err := cfg.validate(); err != nil {
			t.Fatalf("valid fips DNS backend rejected: %v", err)
		}
		if got := cfg.DNS.Backends["fs"].HostsPath; got != "/etc/fips/hosts" {
			t.Fatalf("fips hosts path = %q, want /etc/fips/hosts", got)
		}
	})

	t.Run("environment zones required", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Projection.EnvironmentZones = map[string]string{}
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "environment_zones") {
			t.Fatalf("expected environment_zones error, got %v", err)
		}
	})

	t.Run("environment zones reference configured zones", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Projection.EnvironmentZones = map[string]string{"prod": "missing.cascadia"}
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "unknown zone") {
			t.Fatalf("expected unknown zone error, got %v", err)
		}
	})

	t.Run("worker zone required", func(t *testing.T) {
		cfg := validDNSConfig()
		cfg.DNS.Projection.WorkerZone = ""
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "worker_zone") {
			t.Fatalf("expected worker_zone error, got %v", err)
		}
	})
}

func TestF74aBackupAttestorPinLoadsFromReadOnlyConfig(t *testing.T) {
	pin := strings.Repeat("a", 64)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("dev_mode: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BAHIA_DB_F74A_BACKUP_ATTESTOR_PUBLIC_KEY", pin)
	cfg, err := LoadReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.F74aBackupAttestorPublicKey != pin {
		t.Fatalf("backup attestor pin was not loaded from the effective config")
	}
}
