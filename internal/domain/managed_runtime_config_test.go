package domain

import (
	"testing"

	"github.com/google/uuid"
)

func validManagedRuntimeConfig() *ManagedRuntimeConfig {
	return &ManagedRuntimeConfig{
		ServiceName:    "arcana-web",
		Ports:          []string{"8080:8080"},
		Environment:    map[string]string{"PUBLIC_MODE": "production"},
		ExtraHosts:     []string{"stage-host:host-gateway"},
		SecretRefs:     []ManagedSecretReference{{EnvVar: "API_TOKEN", SecretID: uuid.MustParse("00000000-0000-0000-0000-000000000111")}},
		Healthcheck:    &ManagedHTTPHealthcheck{Protocol: "HTTP", Method: "get", Path: "/healthz", Port: 8080, Interval: "30s", Timeout: "5s", Retries: 3},
		RestartPolicy:  "UNLESS-STOPPED",
		ResourceLimits: &RuntimeResourceLimits{CPUMillis: 500, MemoryBytes: 268435456},
	}
}

func TestManagedRuntimeConfigRejectsUnsafeExtraHost(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	config.ExtraHosts = []string{"stage-host:$(id)"}
	if err := ValidateManagedRuntimeConfig(config); err == nil {
		t.Fatal("expected unsafe extra host mapping to fail")
	}
}

func TestManagedRuntimeConfigRejectsDuplicateExtraHost(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	config.ExtraHosts = []string{"stage-host:host-gateway", "stage-host:192.0.2.10"}
	if err := ValidateManagedRuntimeConfig(config); err == nil {
		t.Fatal("expected duplicate extra host hostname to fail")
	}
}

func TestNormalizeAndValidateManagedRuntimeConfig(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	if config.SchemaVersion != ManagedRuntimeConfigSchemaVersion || config.Healthcheck.Protocol != "http" || config.Healthcheck.Method != "GET" {
		t.Fatalf("configuration was not normalized: %#v", config)
	}
	if config.PullPolicy != "always" || config.RestartPolicy != "unless-stopped" {
		t.Fatalf("defaults were not normalized: %#v", config)
	}
	if err := ValidateManagedRuntimeConfig(config); err != nil {
		t.Fatalf("ValidateManagedRuntimeConfig: %v", err)
	}
}

func TestManagedRuntimeConfigRejectsSecretLiteralCollision(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	config.Environment["API_TOKEN"] = "plaintext"
	if err := ValidateManagedRuntimeConfig(config); err == nil {
		t.Fatal("expected literal and secret reference collision to fail")
	}
}

func TestManagedRuntimeConfigRejectsDuplicateSecretID(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	config.SecretRefs = append(config.SecretRefs, ManagedSecretReference{EnvVar: "SECOND_TOKEN", SecretID: config.SecretRefs[0].SecretID})
	if err := ValidateManagedRuntimeConfig(config); err == nil {
		t.Fatal("expected one secret ID bound to multiple environment variables to fail")
	}
}

func TestManagedRuntimeConfigRejectsNonGETHealthcheck(t *testing.T) {
	config := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	config.Healthcheck.Method = "POST"
	if err := ValidateManagedRuntimeConfig(config); err == nil {
		t.Fatal("expected non-GET healthcheck to fail")
	}
}

func TestDesiredHashIncludesResourceLimitsAndSemanticHealthcheck(t *testing.T) {
	base := DesiredServiceSpec{
		SchemaVersion:     DesiredStateSchemaVersion,
		ServiceID:         uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		EnvironmentID:     uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		DeploymentUnitKey: DefaultDeploymentUnitKey,
		ArtifactID:        uuid.MustParse("00000000-0000-0000-0000-000000000003"),
		StableServiceKey:  "arcana-web",
		ImageRef:          "registry.example/arcana@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Healthcheck: &HealthcheckConfig{
			Test:     []string{"CMD", "wget", "-q", "--spider", "http://localhost:8080/healthz"},
			Protocol: "http", Method: "GET", Path: "/healthz", Port: 8080,
		},
		ResourceLimits: &RuntimeResourceLimits{CPUMillis: 500, MemoryBytes: 268435456},
	}
	first := base.ComputeDesiredHash()
	changedResources := base
	changedResources.ResourceLimits = &RuntimeResourceLimits{CPUMillis: 750, MemoryBytes: 268435456}
	if first == changedResources.ComputeDesiredHash() {
		t.Fatal("CPU limit change must change desired hash")
	}
	changedHealth := base
	health := *base.Healthcheck
	health.Path = "/ready"
	changedHealth.Healthcheck = &health
	if first == changedHealth.ComputeDesiredHash() {
		t.Fatal("healthcheck path change must change desired hash")
	}
}

func TestManagedRuntimeConfigHardeningFields(t *testing.T) {
	config := validManagedRuntimeConfig()
	config.ReadOnlyRootFS = true
	config.Tmpfs = []string{"/tmp:rw,exec,size=2g,mode=1777"}
	config.ResourceLimits = &RuntimeResourceLimits{PIDsLimit: 512}
	config = NormalizeManagedRuntimeConfig(config)
	if err := ValidateManagedRuntimeConfig(config); err != nil {
		t.Fatalf("hardened config rejected: %v", err)
	}
	if config.ResourceLimits == nil || config.ResourceLimits.PIDsLimit != 512 {
		t.Fatal("a pids-only limit must survive normalization")
	}
	for name, tmpfs := range map[string][]string{
		"relative":  {"tmp"},
		"root":      {"/"},
		"traversal": {"/tmp/../etc"},
		"shell":     {"/tmp:$(id)"},
		"duplicate": {"/tmp", "/tmp:size=1g"},
	} {
		bad := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
		bad.Tmpfs = tmpfs
		if err := ValidateManagedRuntimeConfig(bad); err == nil {
			t.Fatalf("%s tmpfs %v must be rejected", name, tmpfs)
		}
	}
	negative := NormalizeManagedRuntimeConfig(validManagedRuntimeConfig())
	negative.ResourceLimits = &RuntimeResourceLimits{CPUMillis: 500, PIDsLimit: -1}
	if err := ValidateManagedRuntimeConfig(negative); err == nil {
		t.Fatal("negative pids_limit must be rejected")
	}
}

// A spec that sets none of the hardening fields must hash exactly as it did
// before they existed (the golden hash tests pin that); setting any of them
// must change the hash so the service is rolled.
func TestDesiredHashCoversHardeningFields(t *testing.T) {
	base := DesiredServiceSpec{
		SchemaVersion:     DesiredStateSchemaVersion,
		ServiceID:         uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		EnvironmentID:     uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		DeploymentUnitKey: DefaultDeploymentUnitKey,
		ArtifactID:        uuid.MustParse("00000000-0000-0000-0000-000000000003"),
		StableServiceKey:  "worker",
		ImageRef:          "registry.example/worker@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ResourceLimits:    &RuntimeResourceLimits{CPUMillis: 2000},
	}
	first := base.ComputeDesiredHash()
	emptyTmpfs := base
	emptyTmpfs.Tmpfs = []string{}
	if first != emptyTmpfs.ComputeDesiredHash() {
		t.Fatal("an empty tmpfs list must not change the hash")
	}
	readOnly := base
	readOnly.ReadOnlyRootFS = true
	tmpfs := base
	tmpfs.Tmpfs = []string{"/tmp:size=1g"}
	pids := base
	pids.ResourceLimits = &RuntimeResourceLimits{CPUMillis: 2000, PIDsLimit: 512}
	for name, changed := range map[string]DesiredServiceSpec{"read_only_root": readOnly, "tmpfs": tmpfs, "pids_limit": pids} {
		if first == changed.ComputeDesiredHash() {
			t.Fatalf("%s must change the desired hash", name)
		}
	}
}
