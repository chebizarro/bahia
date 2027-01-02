// Package config provides configuration loading and validation for Bahia.
package config

import (
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/relayguard"
	"github.com/openagentsinc/bahia/internal/strutil"

	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

// Config is the top-level configuration for Bahia.
type Config struct {
	Mode             string                    `koanf:"mode" yaml:"mode" secret:"false"`
	DevMode          bool                      `koanf:"dev_mode" yaml:"dev_mode" secret:"false"`
	Server           ServerConfig              `koanf:"server"`
	DB               DBConfig                  `koanf:"db"`
	Harbor           HarborConfig              `koanf:"harbor"`
	Loom             LoomConfig                `koanf:"loom"`
	Nostr            NostrConfig               `koanf:"nostr"`
	Reconcile        ReconcileConfig           `koanf:"reconcile"`
	Supervision      SupervisionConfig         `koanf:"supervision" yaml:"supervision"`
	Runtime          RuntimeConfig             `koanf:"runtime"`
	Virtualization   VirtualizationConfig      `koanf:"virtualization"`
	Log              LogConfig                 `koanf:"log"`
	Auth             AuthConfig                `koanf:"auth"`
	Adoption         AdoptionConfig            `koanf:"adoption"`
	DirectRuntime    DirectRuntimeConfig       `koanf:"direct_runtime_actions"`
	CORS             CORSConfig                `koanf:"cors"`
	Blossom          BlossomConfig             `koanf:"blossom"`
	SBOM             SBOMConfig                `koanf:"sbom" yaml:"sbom"`
	OCI              OCIServerConfig           `koanf:"oci"`
	HiveCI           HiveCIConfig              `koanf:"hiveci"`
	Cashu            CashuConfig               `koanf:"cashu"`
	Qdrant           QdrantConfig              `koanf:"qdrant"`
	Telemetry        TelemetryConfig           `koanf:"telemetry"`
	WorkerPressure   WorkerPressureConfig      `koanf:"worker_pressure"`
	WorkerCleanup    WorkerCleanupConfig       `koanf:"worker_cleanup"`
	Hygiene          HygieneConfig             `koanf:"hygiene" yaml:"hygiene"`
	Notifications    NotificationsConfig       `koanf:"notifications"`
	Registry         RegistryAdapterConfig     `koanf:"registry"`
	LLM              LLMControlplaneConfig     `koanf:"llm"`
	Packages         PackageControlplaneConfig `koanf:"packages"`
	Assistant        AssistantConfig           `koanf:"assistant"`
	ConfigFabric     ConfigFabricConfig        `koanf:"config_fabric" yaml:"config_fabric"`
	IdentityRecovery IdentityRecoveryConfig    `koanf:"identity_recovery" yaml:"identity_recovery"`
	DNS              DNSConfig                 `koanf:"dns"`
	EdgeRouting      EdgeRoutingConfig         `koanf:"edge_routing" yaml:"edge_routing"`
	InternalRouting  InternalRoutingConfig     `koanf:"internal_routing" yaml:"internal_routing"`
	RouteCanaries    RouteCanaryConfig         `koanf:"route_canaries" yaml:"route_canaries"`
	FIPS             FIPSConfig                `koanf:"fips"`
	SoulFactory      SoulFactoryConfig         `koanf:"soul_factory" yaml:"soul_factory"`
	SecretStore      SecretStoreConfig         `koanf:"secret_store" yaml:"secret_store"`
	BackupRun        BackupRunConfig           `koanf:"backup_run" yaml:"backup_run"`
}

// BackupRunConfig is an explicit opt-in; canonical async admission is off by default.
type BackupRunConfig struct {
	AsyncIntakeEnabled bool `koanf:"async_intake_enabled" yaml:"async_intake_enabled" secret:"false"`
}

// SBOMConfig controls SBOM generation adapters.
type SBOMConfig struct {
	Cdxgen SBOMCdxgenConfig `koanf:"cdxgen" yaml:"cdxgen"`
}

// SBOMCdxgenConfig controls the optional external cdxgen generator.
type SBOMCdxgenConfig struct {
	Enabled    bool   `koanf:"enabled" yaml:"enabled" secret:"false"`
	BinaryPath string `koanf:"binary_path" yaml:"binary_path" secret:"false"`
}

// WorkerPressureConfig controls Bahia-owned worker pressure and dynamic admission thresholds.
// HygieneConfig controls the fleet hygiene (Swabbie) reconciler (fp-jan).
// The policy document is a versioned JSON file validated by loadHygienePolicy.
type HygieneConfig struct {
	Enabled    bool          `koanf:"enabled" yaml:"enabled" secret:"false"`
	PolicyPath string        `koanf:"policy_path" yaml:"policy_path" secret:"false"`
	Interval   time.Duration `koanf:"interval" yaml:"interval" secret:"false"`
	// Workers lists maintenance-driver worker pubkeys to reconcile when
	// the policy document does not itself target specific workers.
	Workers []string `koanf:"workers" yaml:"workers" secret:"false"`
}

type WorkerPressureConfig struct {
	MemoryWarningMinGB  int     `koanf:"memory_warning_min_gb" yaml:"memory_warning_min_gb" secret:"false"`
	MemoryWarningRatio  float64 `koanf:"memory_warning_min_ratio" yaml:"memory_warning_min_ratio" secret:"false"`
	MemoryCriticalMinGB int     `koanf:"memory_critical_min_gb" yaml:"memory_critical_min_gb" secret:"false"`
	MemoryCriticalRatio float64 `koanf:"memory_critical_min_ratio" yaml:"memory_critical_min_ratio" secret:"false"`
	DiskWarningMinGB    int     `koanf:"disk_warning_min_gb" yaml:"disk_warning_min_gb" secret:"false"`
	DiskWarningRatio    float64 `koanf:"disk_warning_min_ratio" yaml:"disk_warning_min_ratio" secret:"false"`
	DiskCriticalMinGB   int     `koanf:"disk_critical_min_gb" yaml:"disk_critical_min_gb" secret:"false"`
	DiskCriticalRatio   float64 `koanf:"disk_critical_min_ratio" yaml:"disk_critical_min_ratio" secret:"false"`
	VRAMWarningMinGB    int     `koanf:"vram_warning_min_gb" yaml:"vram_warning_min_gb" secret:"false"`
	VRAMWarningRatio    float64 `koanf:"vram_warning_min_ratio" yaml:"vram_warning_min_ratio" secret:"false"`
	VRAMCriticalMinGB   int     `koanf:"vram_critical_min_gb" yaml:"vram_critical_min_gb" secret:"false"`
	VRAMCriticalRatio   float64 `koanf:"vram_critical_min_ratio" yaml:"vram_critical_min_ratio" secret:"false"`
	ThermalWarningC     float64 `koanf:"thermal_warning_c" yaml:"thermal_warning_c" secret:"false"`
	ThermalCriticalC    float64 `koanf:"thermal_critical_c" yaml:"thermal_critical_c" secret:"false"`
	QueueWarningRatio   float64 `koanf:"queue_warning_ratio" yaml:"queue_warning_ratio" secret:"false"`
	QueueCriticalRatio  float64 `koanf:"queue_critical_ratio" yaml:"queue_critical_ratio" secret:"false"`
}

// WorkerCleanupConfig controls pressure-triggered worker cleanup orchestration.
type WorkerCleanupConfig struct {
	Mode             string        `koanf:"mode" yaml:"mode" secret:"false"`
	Cooldown         time.Duration `koanf:"cooldown" yaml:"cooldown" secret:"false"`
	TargetFreeGB     int           `koanf:"target_free_gb" yaml:"target_free_gb" secret:"false"`
	PaymentToken     string        `koanf:"payment_token" yaml:"payment_token" secret:"true"`
	RequiredSoftware []string      `koanf:"required_software" yaml:"required_software" secret:"false"`
}

// FIPSConfig controls FIPS overlay advert ingestion.
type FIPSConfig struct {
	Enabled              bool     `koanf:"enabled" secret:"false"`
	RelayURLs            []string `koanf:"relay_urls" secret:"false"`
	AppNamespace         string   `koanf:"app_namespace" secret:"false"`
	AutoRegisterWorkers  bool     `koanf:"auto_register_workers" secret:"false"`
	AllowedNpubs         []string `koanf:"allowed_npubs" secret:"false"`
	OverlayAddressPrefix string   `koanf:"overlay_address_prefix" secret:"false"`
}

// EdgeRoutingConfig controls signed public hostname provisioning through a managed provider.
type EdgeRoutingConfig struct {
	Enabled            bool                      `koanf:"enabled" yaml:"enabled" secret:"false"`
	Provider           string                    `koanf:"provider" yaml:"provider" secret:"false"`
	BackendRef         string                    `koanf:"backend_ref" yaml:"backend_ref" secret:"false"`
	APIBaseURL         string                    `koanf:"api_base_url" yaml:"api_base_url" secret:"false"`
	APITokenRef        string                    `koanf:"api_token_ref" yaml:"api_token_ref" secret:"true"`
	AccountID          string                    `koanf:"account_id" yaml:"account_id" secret:"false"`
	TunnelID           string                    `koanf:"tunnel_id" yaml:"tunnel_id" secret:"false"`
	CaddyAdminURL      string                    `koanf:"caddy_admin_url" yaml:"caddy_admin_url" secret:"false"`
	CaddyCredentialRef string                    `koanf:"caddy_credential_ref" yaml:"caddy_credential_ref" secret:"true"`
	CaddyServerID      string                    `koanf:"caddy_server_id" yaml:"caddy_server_id" secret:"false"`
	CaddyBackendRef    string                    `koanf:"caddy_backend_ref" yaml:"caddy_backend_ref" secret:"false"`
	VerifyTimeout      time.Duration             `koanf:"verify_timeout" yaml:"verify_timeout" secret:"false"`
	VerifyResolver     string                    `koanf:"verify_resolver" yaml:"verify_resolver" secret:"false"`
	Zones              []EdgeRoutingZoneConfig   `koanf:"zones" yaml:"zones"`
	Origins            []EdgeRoutingOriginConfig `koanf:"origins" yaml:"origins"`
}

type EdgeRoutingZoneConfig struct {
	Name          string   `koanf:"name" yaml:"name" secret:"false"`
	Provider      string   `koanf:"provider" yaml:"provider" secret:"false"`
	BackendRef    string   `koanf:"backend_ref" yaml:"backend_ref" secret:"false"`
	ZoneID        string   `koanf:"zone_id" yaml:"zone_id" secret:"false"`
	AllowedOrgIDs []string `koanf:"allowed_org_ids" yaml:"allowed_org_ids" secret:"false"`
	Protected     bool     `koanf:"protected" yaml:"protected" secret:"false"`
	TTL           int      `koanf:"ttl" yaml:"ttl" secret:"false"`
}

type EdgeRoutingOriginConfig struct {
	DeploymentUnitID string `koanf:"deployment_unit_id" yaml:"deployment_unit_id" secret:"false"`
	Host             string `koanf:"host" yaml:"host" secret:"false"`
	AllowedPorts     []int  `koanf:"allowed_ports" yaml:"allowed_ports" secret:"false"`
}

// InternalRoutingConfig controls an optional Bahia-owned nginx vhost for LAN
// HTTPS access to the same upstream approved by the public route plan.
type InternalRoutingConfig struct {
	Enabled       bool     `koanf:"enabled" yaml:"enabled" secret:"false"`
	Provider      string   `koanf:"provider" yaml:"provider" secret:"false"`
	IncludeDir    string   `koanf:"include_dir" yaml:"include_dir" secret:"false"`
	FilePrefix    string   `koanf:"file_prefix" yaml:"file_prefix" secret:"false"`
	TestCommand   []string `koanf:"test_command" yaml:"test_command" secret:"false"`
	ReloadCommand []string `koanf:"reload_command" yaml:"reload_command" secret:"false"`
	CommandEnv    []string `koanf:"command_env" yaml:"command_env" secret:"env_values"`
	CertFile      string   `koanf:"cert_file" yaml:"cert_file" secret:"false"`
	KeyFile       string   `koanf:"key_file" yaml:"key_file" secret:"false"`
	Zones         []string `koanf:"zones" yaml:"zones" secret:"false"`
}

// RouteCanaryConfig controls end-to-end verification of Bahia-managed routes.
//
// Converging a routing provider only proves configuration was accepted. Route
// canaries prove the route actually serves traffic, from the public edge and,
// where configured, from the LAN under split DNS.
type RouteCanaryConfig struct {
	Enabled bool `koanf:"enabled" yaml:"enabled" secret:"false"`
	// Interval is how often a managed route is re-probed, unless its override
	// sets a per-route interval.
	Interval time.Duration `koanf:"interval" yaml:"interval" secret:"false"`
	// ProbeTimeout bounds a single probe.
	ProbeTimeout time.Duration `koanf:"probe_timeout" yaml:"probe_timeout" secret:"false"`
	// GateTimeout bounds post-deploy verification, including retries while the
	// route propagates.
	GateTimeout time.Duration `koanf:"gate_timeout" yaml:"gate_timeout" secret:"false"`
	// GateRetryInterval is the delay between post-deploy verification attempts.
	GateRetryInterval time.Duration `koanf:"gate_retry_interval" yaml:"gate_retry_interval" secret:"false"`
	// GateEnabled blocks and rolls back a deployment whose route fails
	// verification. Disabling it keeps detection while removing enforcement.
	GateEnabled bool `koanf:"gate_enabled" yaml:"gate_enabled" secret:"false"`
	// FailureThreshold is how many consecutive failing observations open an
	// outage during periodic probing.
	FailureThreshold int `koanf:"failure_threshold" yaml:"failure_threshold" secret:"false"`
	// SuccessThreshold is how many consecutive healthy observations clear one.
	SuccessThreshold int `koanf:"success_threshold" yaml:"success_threshold" secret:"false"`
	// ExpectedStatusMin and ExpectedStatusMax bound an acceptable response.
	ExpectedStatusMin int `koanf:"expected_status_min" yaml:"expected_status_min" secret:"false"`
	ExpectedStatusMax int `koanf:"expected_status_max" yaml:"expected_status_max" secret:"false"`
	// ExpectedBodyContains, when set, must appear in the bounded response body.
	ExpectedBodyContains string `koanf:"expected_body_contains" yaml:"expected_body_contains" secret:"false"`
	// ExpectedBodyRegex, when set, is an RE2 pattern that must match the whole
	// bounded response body, as if written \A(?:pattern)\z. It is bounded in
	// length and compiled size and validated at startup.
	ExpectedBodyRegex string `koanf:"expected_body_regex" yaml:"expected_body_regex" secret:"false"`
	// TLSMinDaysRemaining warns when a leaf certificate expires sooner than this.
	// Zero disables the warning; chain validity is always required.
	TLSMinDaysRemaining int `koanf:"tls_min_days_remaining" yaml:"tls_min_days_remaining" secret:"false"`
	// DetectCatchAll also requests a deliberately bogus control path on each
	// probe. If the health path answers identically, the health check is
	// proving nothing and that is reported rather than passing silently.
	DetectCatchAll bool `koanf:"detect_catch_all" yaml:"detect_catch_all" secret:"false"`
	// RequireDiscriminatingHealthPath promotes a non-discriminating health path
	// from a warning to a failure, which makes it block deployments. Requires
	// detect_catch_all.
	RequireDiscriminatingHealthPath bool `koanf:"require_discriminating_health_path" yaml:"require_discriminating_health_path" secret:"false"`
	// PublicResolver is the DNS server used for public-edge checks, so an edge
	// check cannot be satisfied by split-horizon LAN DNS. "system" or empty uses
	// the host resolver.
	PublicResolver string `koanf:"public_resolver" yaml:"public_resolver" secret:"false"`
	// InternalDialAddresses maps a DNS zone to the LAN IP that serves its
	// hostnames, enabling the internal split-DNS perspective for that zone.
	InternalDialAddresses map[string]string `koanf:"internal_dial_addresses" yaml:"internal_dial_addresses" secret:"false"`
	// Overrides tunes individual managed routes, keyed by route hostname. Each
	// field set in an override replaces that fleet-wide value for that route
	// only; unset fields inherit. Overrides are control-plane policy and never
	// part of a signed route plan.
	Overrides map[string]RouteCanaryOverrideConfig `koanf:"overrides" yaml:"overrides"`
}

// RouteCanaryOverrideConfig is the repo-configured canary policy for one
// managed route. Pointer fields distinguish "inherit" (unset) from an explicit
// zero value such as an empty body marker or a disabled expiry warning.
type RouteCanaryOverrideConfig struct {
	// Interval replaces the periodic probe interval for this route.
	Interval time.Duration `koanf:"interval" yaml:"interval" secret:"false"`
	// ProbeTimeout replaces the per-probe timeout for this route.
	ProbeTimeout                    time.Duration `koanf:"probe_timeout" yaml:"probe_timeout" secret:"false"`
	GateTimeout                     time.Duration `koanf:"gate_timeout" yaml:"gate_timeout" secret:"false"`
	GateRetryInterval               time.Duration `koanf:"gate_retry_interval" yaml:"gate_retry_interval" secret:"false"`
	FailureThreshold                *int          `koanf:"failure_threshold" yaml:"failure_threshold" secret:"false"`
	SuccessThreshold                *int          `koanf:"success_threshold" yaml:"success_threshold" secret:"false"`
	DetectCatchAll                  *bool         `koanf:"detect_catch_all" yaml:"detect_catch_all" secret:"false"`
	RequireDiscriminatingHealthPath *bool         `koanf:"require_discriminating_health_path" yaml:"require_discriminating_health_path" secret:"false"`
	// ExpectedStatusMin and ExpectedStatusMax replace either bound of the
	// accepted status range for this route.
	ExpectedStatusMin *int `koanf:"expected_status_min" yaml:"expected_status_min" secret:"false"`
	ExpectedStatusMax *int `koanf:"expected_status_max" yaml:"expected_status_max" secret:"false"`
	// ExpectedBodyContains replaces the substring assertion; "" removes it.
	ExpectedBodyContains *string `koanf:"expected_body_contains" yaml:"expected_body_contains" secret:"false"`
	// ExpectedBodyRegex replaces the anchored regex assertion; "" removes it.
	ExpectedBodyRegex *string `koanf:"expected_body_regex" yaml:"expected_body_regex" secret:"false"`
	// TLSMinDaysRemaining replaces the expiry warning window; 0 disables it.
	TLSMinDaysRemaining *int `koanf:"tls_min_days_remaining" yaml:"tls_min_days_remaining" secret:"false"`
}

// DNSConfig controls DNS orchestration projection and backend settings.
type DNSConfig struct {
	Enabled           bool                        `koanf:"enabled" secret:"false"`
	DefaultTTL        int                         `koanf:"default_ttl" secret:"false"`
	ReconcileInterval time.Duration               `koanf:"reconcile_interval" secret:"false"`
	Zones             []DNSZoneConfig             `koanf:"zones"`
	Backends          map[string]DNSBackendConfig `koanf:"backends"`
	Projection        DNSProjectionConfig         `koanf:"projection"`
}

// DNSZoneConfig binds a managed DNS zone to a configured backend.
type DNSZoneConfig struct {
	Name                    string `koanf:"name" secret:"false"`
	Visibility              string `koanf:"visibility" secret:"false"`
	Backend                 string `koanf:"backend" secret:"false"`
	TTL                     int    `koanf:"ttl" secret:"false"`
	Authoritative           bool   `koanf:"authoritative" secret:"false"`
	AllowEmptyAuthoritative bool   `koanf:"allow_empty_authoritative" secret:"false"`
}

// DNSBackendConfig describes one DNS backend connector.
type DNSBackendConfig struct {
	Type                      string        `koanf:"type" secret:"false"`
	RootDir                   string        `koanf:"root_dir" secret:"false"`
	EtcdEndpoints             []string      `koanf:"etcd_endpoints" secret:"false"`
	EtcdPrefix                string        `koanf:"etcd_prefix" secret:"false"`
	EtcdDialTimeout           time.Duration `koanf:"etcd_dial_timeout" secret:"false"`
	PowerDNSAPIURL            string        `koanf:"powerdns_api_url" yaml:"powerdns_api_url" secret:"false"`
	PowerDNSAPIKey            string        `koanf:"powerdns_api_key" yaml:"powerdns_api_key" secret:"true"`
	PowerDNSServerID          string        `koanf:"powerdns_server_id" yaml:"powerdns_server_id" secret:"false"`
	PowerDNSAllowInsecureHTTP bool          `koanf:"powerdns_allow_insecure_http" yaml:"powerdns_allow_insecure_http" secret:"false"`
	DnsmasqConfigDir          string        `koanf:"dnsmasq_config_dir" yaml:"dnsmasq_config_dir" secret:"false"`
	DnsmasqReloadCommand      string        `koanf:"dnsmasq_reload_command" yaml:"dnsmasq_reload_command" secret:"false"`
	DnsmasqFilePrefix         string        `koanf:"dnsmasq_file_prefix" yaml:"dnsmasq_file_prefix" secret:"false"`
	AgentPubkey               string        `koanf:"agent_pubkey" yaml:"agent_pubkey" secret:"false"`
	AgentRelays               []string      `koanf:"agent_relays" yaml:"agent_relays" secret:"false"`
	AgentEncrypted            bool          `koanf:"agent_encrypted" yaml:"agent_encrypted" secret:"false"`
	AgentTimeout              time.Duration `koanf:"agent_timeout" yaml:"agent_timeout" secret:"false"`
	AgentRetries              *int          `koanf:"agent_retries" yaml:"agent_retries" secret:"false"`
	agentEncryptedConfigured  bool
	HostsPath                 string `koanf:"hosts_path" yaml:"hosts_path" secret:"false"`
}

// DNSProjectionConfig selects source state for DNS endpoint projection.
type DNSProjectionConfig struct {
	Services          bool              `koanf:"services" secret:"false"`
	LLMRoutes         bool              `koanf:"llm_routes" secret:"false"`
	MLEndpoints       bool              `koanf:"ml_endpoints" secret:"false"`
	Workers           bool              `koanf:"workers" secret:"false"`
	MeshEndpoints     bool              `koanf:"mesh_endpoints" secret:"false"`
	CapabilityAliases bool              `koanf:"capability_aliases" secret:"false"`
	EnvironmentZones  map[string]string `koanf:"environment_zones" secret:"false"`
	HostOverrides     map[string]string `koanf:"host_overrides" secret:"false"`
	WorkerZone        string            `koanf:"worker_zone" secret:"false"`
	MeshZone          string            `koanf:"mesh_zone" secret:"false"`
}

// SoulFactory wait bounds; they match soulfactory.DefaultRuntimeControlResultTimeout
// and soulfactory.DefaultSoulFactoryReplyTimeout.
const (
	defaultSoulFactoryRuntimeResultTimeout = 5 * time.Minute
	defaultSoulFactoryReplyTimeout         = 15 * time.Minute
)

// SoulFactoryConfig controls the Nostr-native Soul Factory provisioning reactor.
type SoulFactoryConfig struct {
	Enabled bool `koanf:"enabled" yaml:"enabled" secret:"false"`
	// ProvisioningStateDir contains durable governed-saga checkpoints and the
	// secret-free production adapter ledger.
	ProvisioningStateDir string `koanf:"provisioning_state_dir" yaml:"provisioning_state_dir" secret:"false"`
	// OrganizationID is the tenant that owns Soul Factory services,
	// environments, release bindings, and release-backed deployment intents.
	OrganizationID string `koanf:"organization_id" yaml:"organization_id" secret:"false"`
	// AgentEnvironmentID optionally pins an existing tenant environment. When
	// empty, the production adapter idempotently ensures the "agents" environment.
	AgentEnvironmentID string `koanf:"agent_environment_id" yaml:"agent_environment_id" secret:"false"`
	// AgentRuntimes is the validated list of administratively enabled
	// SoulFactory agent runtime targets (for example openclaw, metiq).
	// When unset it defaults to [openclaw] to preserve prior behavior.
	AgentRuntimes []string `koanf:"agent_runtimes" yaml:"agent_runtimes" secret:"false"`
	// RuntimePubkeys pins each enabled runtime target to the exact signing
	// identities whose kind:30317 capabilities Bahia may trust.
	RuntimePubkeys                  map[string][]string    `koanf:"runtime_pubkeys" yaml:"runtime_pubkeys" secret:"false"`
	Relays                          []string               `koanf:"relays" yaml:"relays" secret:"false"`
	AdditionalRelays                []string               `koanf:"additional_relays" yaml:"additional_relays" secret:"false"`
	NIP05Relays                     []string               `koanf:"nip05_relays" yaml:"nip05_relays" secret:"false"`
	NIP29Groups                     []NIP29Group           `koanf:"nip29_groups" yaml:"nip29_groups"`
	CommunikeysCommunities          []CommunikeysCommunity `koanf:"communikeys_communities" yaml:"communikeys_communities"`
	ConcordCommunities              []ConcordCommunity     `koanf:"concord_communities" yaml:"concord_communities"`
	AuthorizedPubkeys               []string               `koanf:"authorized_pubkeys" yaml:"authorized_pubkeys" secret:"false"`
	SoulFactoryPubkey               string                 `koanf:"soul_factory_pubkey" yaml:"soul_factory_pubkey" secret:"false"`
	SignetBunkerURI                 string                 `koanf:"signet_bunker_uri" yaml:"signet_bunker_uri" secret:"true"`
	SignetClientSecretKey           string                 `koanf:"signet_client_secret_key" yaml:"signet_client_secret_key" secret:"true"`
	StartupTimeout                  time.Duration          `koanf:"startup_timeout" yaml:"startup_timeout" secret:"false"`
	LLMBaseURL                      string                 `koanf:"llm_base_url" yaml:"llm_base_url" secret:"false"`
	LLMModel                        string                 `koanf:"llm_model" yaml:"llm_model" secret:"false"`
	LLMAPIKey                       string                 `koanf:"llm_api_key" yaml:"llm_api_key" secret:"true"`
	LLMTimeout                      time.Duration          `koanf:"llm_timeout" yaml:"llm_timeout" secret:"false"`
	WorkspaceGiteaURL               string                 `koanf:"workspace_gitea_url" yaml:"workspace_gitea_url" secret:"false"`
	WorkspaceTemplateDir            string                 `koanf:"workspace_template_dir" yaml:"workspace_template_dir" secret:"false"`
	WorkspacePrivateKeyRef          string                 `koanf:"workspace_private_key_ref" yaml:"workspace_private_key_ref" secret:"true"`
	WorkspaceAgentMemoryMCPURLRef   string                 `koanf:"workspace_agent_memory_mcp_url_ref" yaml:"workspace_agent_memory_mcp_url_ref" secret:"true"`
	AgentMemoryTaskIDFile           string                 `koanf:"agent_memory_task_id_file" yaml:"agent_memory_task_id_file" secret:"false"`
	WorkspaceGatewayPort            int                    `koanf:"workspace_gateway_port" yaml:"workspace_gateway_port" secret:"false"`
	OpenClawSignetEnabled           bool                   `koanf:"openclaw_signet_enabled" yaml:"openclaw_signet_enabled" secret:"false"`
	OpenClawSignetStateDir          string                 `koanf:"openclaw_signet_state_dir" yaml:"openclaw_signet_state_dir" secret:"false"`
	OpenClawSignetClientKeyDir      string                 `koanf:"openclaw_signet_client_key_dir" yaml:"openclaw_signet_client_key_dir" secret:"false"`
	OpenClawSignetContainer         string                 `koanf:"openclaw_signet_container" yaml:"openclaw_signet_container" secret:"false"`
	OpenClawSignetConfigPath        string                 `koanf:"openclaw_signet_config_path" yaml:"openclaw_signet_config_path" secret:"false"`
	OpenClawSignetProvisionerFile   string                 `koanf:"openclaw_signet_provisioner_file" yaml:"openclaw_signet_provisioner_file" secret:"false"`
	OpenClawSignetProvisionerPubkey string                 `koanf:"openclaw_signet_provisioner_pubkey" yaml:"openclaw_signet_provisioner_pubkey" secret:"false"`
	// RuntimeResultTimeout bounds each runtime adapter's wait for the kind:38386
	// result of a kind:38384 control request (default 5m). A wait that ends
	// first leaves the operation awaiting its terminal result: it is neither a
	// failure nor a reason to roll back, and the late result is reconciled when
	// it arrives.
	RuntimeResultTimeout time.Duration `koanf:"runtime_result_timeout" yaml:"runtime_result_timeout" secret:"false"`
	// ReplyTimeout bounds how long SoulFactory clients (the bahia souls CLI
	// commands) wait for a provisioning or soul action terminal result (default
	// 15m). The CLI reads the same key from BAHIA_SOUL_FACTORY_REPLY_TIMEOUT or
	// its --reply-timeout flag.
	ReplyTimeout time.Duration `koanf:"reply_timeout" yaml:"reply_timeout" secret:"false"`
}

// NIP29Group identifies a fleet group that newly provisioned souls join.
type NIP29Group struct {
	Relay string `koanf:"relay" yaml:"relay" secret:"false"`
	ID    string `koanf:"id" yaml:"id" secret:"false"`
}

// CommunikeysCommunity identifies one exact Communikeys V2 community branch
// and the section profile lists whose membership grants are assigned to newly
// provisioned souls. The community is addressed by its definition address, not
// by a pubkey: the community ID is an opaque identifier that grants no signing
// meaning, and the profile lists are authored by a delegated real signer.
type CommunikeysCommunity struct {
	// DefinitionAddress is the exact branch "32222:<owner-pubkey>:<community-id>".
	DefinitionAddress string `koanf:"definition_address" yaml:"definition_address" secret:"false"`
	// ListAuthor is the delegated signer that authors the section profile
	// lists; it must match the configured Signet/controller signing identity.
	ListAuthor string `koanf:"list_author" yaml:"list_author" secret:"false"`
	// Purposes are lowercase section-purpose tokens such as "general" or
	// "room-creator"; they are not display names.
	Purposes []string `koanf:"purposes" yaml:"purposes" secret:"false"`
	// Shard selects which shard of each purpose to write: 0/1 is the unsharded
	// base coordinate, >=2 appends ".<shard>" to the identifier.
	Shard int `koanf:"shard" yaml:"shard" secret:"false"`
}

// ConcordCommunity identifies CORD-05 invite material for a fleet community.
// Exactly one secret source is required; raw membership keys are never accepted inline.
// InviteBundleSealedFile is the Signet-backed custody form: the file holds only a
// NIP-44 payload sealed to the staff key, and it is the only source CORD-06
// rotation can write fresh material back to.
type ConcordCommunity struct {
	CommunityID            string `koanf:"community_id" yaml:"community_id" secret:"false"`
	InviteBundleEnv        string `koanf:"invite_bundle_env" yaml:"invite_bundle_env" secret:"false"`
	InviteBundleFile       string `koanf:"invite_bundle_file" yaml:"invite_bundle_file" secret:"false"`
	InviteBundleSealedFile string `koanf:"invite_bundle_sealed_file" yaml:"invite_bundle_sealed_file" secret:"false"`
}

// AssistantConfig controls the operator assistant backend orchestration path.
type AssistantConfig struct {
	Enabled    bool   `koanf:"enabled" yaml:"enabled" secret:"false"`
	LLMBaseURL string `koanf:"llm_base_url" yaml:"llm_base_url" secret:"false"`
	LLMModel   string `koanf:"llm_model" yaml:"llm_model" secret:"false"`
	LLMAPIKey  string `koanf:"llm_api_key" yaml:"llm_api_key" secret:"true"`
	// LLMStreaming controls whether the legacy planner uses streaming chat completions.
	// When false (the default), the legacy planner uses non-streaming chat completions;
	// some OpenAI-compatible providers do not emit delta.content for streamed
	// response_format (json_schema) outputs, so streaming is opt-in per provider.
	LLMStreaming bool `koanf:"llm_streaming" yaml:"llm_streaming" secret:"false"`
	// DefaultWorkflow selects the proposal workflow for a new session when the
	// prompt names none: "batch" or "iterative". A per-request workflow always
	// wins, then the session's persisted workflow, then this default. When
	// unset it is derived from the deprecated Agentic.Enabled flag (true ->
	// iterative, false -> batch). Both workflows run through the same executor.
	// Batch is available only when LLMModel is set; a batch default requires it.
	DefaultWorkflow      string                     `koanf:"default_workflow" yaml:"default_workflow" secret:"false"`
	SignetBunkerURI      string                     `koanf:"signet_bunker_uri" yaml:"signet_bunker_uri" secret:"true"`
	SignetAllowMock      bool                       `koanf:"signet_allow_mock" yaml:"signet_allow_mock" secret:"false"`
	SignetConnectTimeout time.Duration              `koanf:"signet_connect_timeout" yaml:"signet_connect_timeout" secret:"false"`
	Agentic              AssistantAgenticConfig     `koanf:"agentic" yaml:"agentic"`
	Permissions          AssistantPermissionsConfig `koanf:"permissions" yaml:"permissions"`
	MCP                  AssistantMCPConfig         `koanf:"mcp" yaml:"mcp"`
	// Item 10 extensibility surface. Each block points at directories of
	// markdown+frontmatter (subagents/skills/commands) or JSON (hooks) sources.
	Subagents AssistantExtensionSourceConfig `koanf:"subagents" yaml:"subagents"`
	Skills    AssistantExtensionSourceConfig `koanf:"skills" yaml:"skills"`
	Commands  AssistantExtensionSourceConfig `koanf:"commands" yaml:"commands"`
	Hooks     AssistantExtensionSourceConfig `koanf:"hooks" yaml:"hooks"`
}

// AssistantExtensionSourceConfig points the assistant at directories that hold
// one class of extension definitions (subagents, skills, commands, or hooks).
// Paths must not contain parent traversal so an operator cannot point the loader
// outside an intended tree.
type AssistantExtensionSourceConfig struct {
	Enabled bool     `koanf:"enabled" yaml:"enabled" secret:"false"`
	Paths   []string `koanf:"paths" yaml:"paths" secret:"false"`
}

const (
	AssistantAgenticToolModeNative   = "native"
	AssistantAgenticToolModePrompted = "prompted"
)

// AssistantAgenticConfig selects the provider-neutral model backend of the
// iterative proposer. OpenAI-compatible providers default to native
// chat-completions tool calls; prompted mode is available for
// instruction-tuned OpenAI-compatible endpoints that do not implement native
// function-calling.
type AssistantAgenticConfig struct {
	// Enabled is deprecated. It is only a fallback input for
	// AssistantConfig.DefaultWorkflow (true -> iterative, false -> batch); it
	// never selects an engine or gates construction of the iterative stack.
	Enabled                    bool          `koanf:"enabled" yaml:"enabled" secret:"false"`
	Provider                   string        `koanf:"provider" yaml:"provider" secret:"false"`
	ToolMode                   string        `koanf:"tool_mode" yaml:"tool_mode" secret:"false"`
	BaseURL                    string        `koanf:"base_url" yaml:"base_url" secret:"false"`
	Model                      string        `koanf:"model" yaml:"model" secret:"false"`
	APIKey                     string        `koanf:"api_key" yaml:"api_key" secret:"true"`
	MaxIterations              int           `koanf:"max_iterations" yaml:"max_iterations" secret:"false"`
	MaxConsecutiveToolFailures int           `koanf:"max_consecutive_tool_failures" yaml:"max_consecutive_tool_failures" secret:"false"`
	RequestTimeout             time.Duration `koanf:"request_timeout" yaml:"request_timeout" secret:"false"`
}

// AssistantPermissionsConfig configures the assistant permission posture. The
// engine implementation lands later; this config owns the canonical default.
type AssistantPermissionsConfig struct {
	Mode domain.AssistantPermissionMode `koanf:"mode" yaml:"mode" secret:"false"`
}

// AssistantMCPConfig holds assistant-specific MCP runtime settings.
type AssistantMCPConfig struct {
	AsyncObservation AssistantMCPAsyncObservationConfig `koanf:"async_observation" yaml:"async_observation"`
	ExternalServers  []AssistantExternalMCPServerConfig `koanf:"external_servers" yaml:"external_servers"`
}

// AssistantMCPAsyncObservationConfig bounds event-native async tool observation.
type AssistantMCPAsyncObservationConfig struct {
	MaxWait       time.Duration `koanf:"max_wait" yaml:"max_wait" secret:"false"`
	BackfillLimit int           `koanf:"backfill_limit" yaml:"backfill_limit" secret:"false"`
}

// AssistantExternalMCPServerConfig describes one opt-in external MCP server.
// Servers are disabled by default and only enabled entries are contacted.
type AssistantExternalMCPServerConfig struct {
	Enabled       bool                                   `koanf:"enabled" yaml:"enabled" secret:"false"`
	Name          string                                 `koanf:"name" yaml:"name" secret:"false"`
	URL           string                                 `koanf:"url" yaml:"url" secret:"false"`
	ToolPrefix    string                                 `koanf:"tool_prefix" yaml:"tool_prefix" secret:"false"`
	Timeout       time.Duration                          `koanf:"timeout" yaml:"timeout" secret:"false"`
	AuthHeaders   map[string]string                      `koanf:"auth_headers" yaml:"auth_headers" secret:"true"`
	DefaultEffect domain.AssistantToolEffect             `koanf:"default_effect" yaml:"default_effect" secret:"false"`
	DefaultRisk   domain.AssistantToolRisk               `koanf:"default_risk" yaml:"default_risk" secret:"false"`
	ResourceTypes []string                               `koanf:"resource_types" yaml:"resource_types" secret:"false"`
	Permissions   []AssistantExternalMCPPermissionConfig `koanf:"permissions" yaml:"permissions"`
}

// AssistantExternalMCPPermissionConfig is converted into an assistant
// permission rule scoped to the server's prefixed tool names.
type AssistantExternalMCPPermissionConfig struct {
	ID             string                              `koanf:"id" yaml:"id" secret:"false"`
	Decision       domain.AssistantPermissionDecision  `koanf:"decision" yaml:"decision" secret:"false"`
	ToolNames      []string                            `koanf:"tool_names" yaml:"tool_names" secret:"false"`
	ToolPrefixes   []string                            `koanf:"tool_prefixes" yaml:"tool_prefixes" secret:"false"`
	Effects        []domain.AssistantToolEffect        `koanf:"effects" yaml:"effects" secret:"false"`
	Risks          []domain.AssistantToolRisk          `koanf:"risks" yaml:"risks" secret:"false"`
	ExecutionModes []domain.AssistantToolExecutionMode `koanf:"execution_modes" yaml:"execution_modes" secret:"false"`
	ResourceTypes  []string                            `koanf:"resource_types" yaml:"resource_types" secret:"false"`
	Reason         string                              `koanf:"reason" yaml:"reason" secret:"false"`
}

// PackageControlplaneConfig registers package repository backends and source-fetch guardrails.
type PackageControlplaneConfig struct {
	Enabled            bool                            `koanf:"enabled" secret:"false"`
	AllowedSourceHosts []string                        `koanf:"allowed_source_hosts" secret:"false"`
	AllowHTTPSource    bool                            `koanf:"allow_http_source" secret:"false"`
	AllowFileSource    bool                            `koanf:"allow_file_source" secret:"false"`
	Backends           map[string]PackageBackendConfig `koanf:"backends"`
}

// PackageBackendConfig describes one named package backend connector.
// Secrets must be referenced by name/path and resolved by the secrets layer;
// inline passwords, tokens, or private key material are intentionally not part
// of this config shape.
type PackageBackendConfig struct {
	Type               string            `koanf:"type" secret:"false"`
	BaseURL            string            `koanf:"base_url" secret:"false"`
	RootDir            string            `koanf:"root_dir" secret:"false"`
	PublicBaseURL      string            `koanf:"public_base_url" secret:"false"`
	Timeout            time.Duration     `koanf:"timeout" secret:"false"`
	InsecureSkipVerify bool              `koanf:"insecure_skip_verify" secret:"false"`
	AuthSecretRef      string            `koanf:"auth_secret_ref" secret:"true"`
	TLSSecretRef       string            `koanf:"tls_secret_ref" secret:"true"`
	SecretRefs         map[string]string `koanf:"secret_refs" secret:"true"`

	// Nexus-specific settings forwarded to the Nexus raw-repository adapter.
	// NexusAPIVersion opts into the documented REST v1 checksum API; empty disables drift verification.
	NexusAPIVersion                         string `koanf:"nexus_api_version" yaml:"nexus_api_version" secret:"false"`
	NexusBlobStoreName                      string `koanf:"nexus_blob_store_name" yaml:"nexus_blob_store_name" secret:"false"`
	NexusDisableStrictContentTypeValidation bool   `koanf:"nexus_disable_strict_content_type_validation" yaml:"nexus_disable_strict_content_type_validation" secret:"false"`
	NexusWritePolicy                        string `koanf:"nexus_write_policy" yaml:"nexus_write_policy" secret:"false"`

	// Pulp-specific settings forwarded to the Pulp file-plugin adapter.
	// PulpAPIVersion opts into the documented REST v3 file checksum API; empty disables drift verification.
	PulpAPIVersion              string        `koanf:"pulp_api_version" yaml:"pulp_api_version" secret:"false"`
	PulpEnableCustomMutationAPI bool          `koanf:"pulp_enable_custom_mutation_api" yaml:"pulp_enable_custom_mutation_api" secret:"false"`
	PulpTaskInterval            time.Duration `koanf:"pulp_task_interval" yaml:"pulp_task_interval" secret:"false"`
	PulpConfirmationTimeout     time.Duration `koanf:"pulp_confirmation_timeout" yaml:"pulp_confirmation_timeout" secret:"false"`
}

// LLMControlplaneConfig holds DB-first LLM provisioning control-plane settings.
type LLMControlplaneConfig struct {
	Enabled              bool                                `koanf:"enabled" secret:"false"`
	DefaultGatewayRef    string                              `koanf:"default_gateway_ref" secret:"false"`
	RecoveryPollInterval time.Duration                       `koanf:"recovery_poll_interval" secret:"false"`
	StaleRunTimeout      time.Duration                       `koanf:"stale_run_timeout" secret:"false"`
	ReconcileInterval    time.Duration                       `koanf:"reconcile_interval" secret:"false"`
	Gateways             map[string]LLMGatewayEndpointConfig `koanf:"gateways"`
	OperatorAccessConfig `koanf:",squash"`
}

// LLMGatewayEndpointConfig describes one inference gateway admin endpoint.
type LLMGatewayEndpointConfig struct {
	// AdminCredential pins bahia-system/gateway-admin/<key_id> in the Signet owner.
	AdminCredential *SystemKeyConfig `koanf:"admin_credential"`
	Type            string           `koanf:"type" secret:"false"`
	BaseURL         string           `koanf:"base_url" secret:"false"`
	AuthToken       string           `koanf:"auth_token" secret:"true"`
	AuthTokenFile   string           `koanf:"auth_token_file" secret:"false"`
	Timeout         time.Duration    `koanf:"timeout" secret:"false"`
}

// RegistryAdapterConfig holds OCI registry adapter settings for multi-registry support.
// When configured, this supersedes HarborConfig for image verification.
type RegistryAdapterConfig struct {
	Type     string `koanf:"type" secret:"false"`     // ghcr, dockerhub, harbor, oci (auto-detected from URL if empty)
	URL      string `koanf:"url" secret:"false"`      // registry base URL (required for harbor/oci)
	Username string `koanf:"username" secret:"false"` // credentials (optional for public repos)
	Password string `koanf:"password" secret:"true"`  // password or PAT
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Host            string        `koanf:"host" secret:"false"`
	Port            int           `koanf:"port" secret:"false"`
	ReadTimeout     time.Duration `koanf:"read_timeout" secret:"false"`
	WriteTimeout    time.Duration `koanf:"write_timeout" secret:"false"`
	ShutdownTimeout time.Duration `koanf:"shutdown_timeout" secret:"false"`
}

// DBConfig holds PostgreSQL connection settings.
type DBConfig struct {
	Host                        string        `koanf:"host" secret:"false"`
	Port                        int           `koanf:"port" secret:"false"`
	User                        string        `koanf:"user" secret:"false"`
	Password                    string        `koanf:"password" secret:"true"`
	Name                        string        `koanf:"name" secret:"false"`
	SSLMode                     string        `koanf:"sslmode" secret:"false"`
	MaxOpenConns                int           `koanf:"max_open_conns" secret:"false"`
	MaxIdleConns                int           `koanf:"max_idle_conns" secret:"false"`
	ConnMaxLifetime             time.Duration `koanf:"conn_max_lifetime" secret:"false"`
	StartupProbeTimeout         time.Duration `koanf:"startup_probe_timeout" secret:"false"`
	F74aBackupAttestorPublicKey string        `koanf:"f74a_backup_attestor_public_key" secret:"false"`
}

// DSN returns a PostgreSQL connection string with properly escaped components.
func (c DBConfig) DSN() string {
	u := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(strings.Trim(c.Host, "[]"), strconv.Itoa(c.Port)),
		Path:   c.Name,
	}
	q := u.Query()
	q.Set("sslmode", c.SSLMode)
	u.RawQuery = q.Encode()
	return u.String()
}

// HarborConfig holds Harbor registry settings.
type HarborConfig struct {
	URL      string `koanf:"url" secret:"false"`
	Username string `koanf:"username" secret:"false"`
	Password string `koanf:"password" secret:"true"`
	Insecure bool   `koanf:"insecure" secret:"false"`
	Enabled  bool   `koanf:"enabled" secret:"false"`
}

// LoomConfig holds Loom worker integration settings.
type LoomConfig struct {
	Relays              []string                      `koanf:"relays" secret:"false"`
	JobTimeout          time.Duration                 `koanf:"job_timeout" secret:"false"`
	CanonicalProjection LoomCanonicalProjectionConfig `koanf:"canonical_projection" yaml:"canonical_projection"`
	AuthorizedPubkeys   []string                      `koanf:"authorized_pubkeys" yaml:"authorized_pubkeys" secret:"false"`
}

// LoomCanonicalProjectionConfig controls projection of Loom-native status/result
// events into canonical CAS 30900 state and 4903 audit events.
type LoomCanonicalProjectionConfig struct {
	Enabled               bool          `koanf:"enabled" yaml:"enabled" secret:"false"`
	SignetBunkerURI       string        `koanf:"signet_bunker_uri" yaml:"signet_bunker_uri" secret:"true"`
	SignetClientSecretKey string        `koanf:"signet_client_secret_key" yaml:"signet_client_secret_key" secret:"true"`
	SignetConnectTimeout  time.Duration `koanf:"signet_connect_timeout" yaml:"signet_connect_timeout" secret:"false"`
	AllowRawKeyDev        bool          `koanf:"allow_raw_key_dev" yaml:"allow_raw_key_dev" secret:"false"`
	RawPrivateKey         string        `koanf:"raw_private_key" yaml:"raw_private_key" secret:"true"`
}

const RelayAuthUnavailableExcludeAndFail = "exclude_and_fail"

// NostrConfig holds Nostr relay and identity settings.
type NostrConfig struct {
	PrivateKey string `koanf:"private_key" secret:"true"`
	// PublicKey pins Bahia's service identity (64-char hex). Required with a
	// remote nostr.signer.method; with a local key it is optional and, when
	// set, must match nostr.private_key. Startup fails if the signer reports
	// any other pubkey.
	PublicKey string `koanf:"public_key" yaml:"public_key" secret:"false"`
	// ServiceID survives service-key rotation. OperatorRootPubkey is an
	// independent FleetOps trust root; neither value is inferred from the
	// service signer. Both are required to enable trust-epoch enforcement.
	ServiceID               string `koanf:"service_id" yaml:"service_id" secret:"false"`
	OperatorRootPubkey      string `koanf:"operator_root_pubkey" yaml:"operator_root_pubkey" secret:"false"`
	TrustEpochInventoryPath string `koanf:"trust_epoch_inventory_path" yaml:"trust_epoch_inventory_path" secret:"false"`
	// Signer selects how the service identity signs and NIP-44-encrypts.
	Signer NostrSignerConfig `koanf:"signer" yaml:"signer"`

	Relays        []string `koanf:"relays" secret:"false"`
	ServiceRelays []string `koanf:"service_relays" secret:"false"`
	BrowserRelays []string `koanf:"browser_relays" secret:"false"`
	// ContextVMRelays are direct request-subscription and response-publication
	// destinations. When the sidecar is enabled, its backend/public URL is added
	// to this policy rather than replacing it. BrowserRelays remain the fallback.
	ContextVMRelays            []string                  `koanf:"contextvm_relays" secret:"false"`
	NIP34Relays                []string                  `koanf:"nip34_relays" yaml:"nip34_relays" secret:"false"`
	TrustedRelayMonitorPubkeys []string                  `koanf:"trusted_relay_monitor_pubkeys" yaml:"trusted_relay_monitor_pubkeys" secret:"false"`
	DMRelayLists               []DMRelayListConfig       `koanf:"dm_relay_lists" yaml:"dm_relay_lists"`
	RelayAdministration        RelayAdministrationConfig `koanf:"relay_administration" yaml:"relay_administration"`

	// ControlledRelays are the relays Bahia operates: the only relays that
	// may receive service-signed control-plane events (cp-state, audit,
	// status, OCK/NIP-44 payloads; relayguard.IsControlPlaneKind). The
	// sidecar's URLs are always controlled; unset means the sidecar alone. It
	// is required when the daemon publishes with a service identity and any
	// service, ContextVM or browser relay is not the sidecar. Every
	// control-plane relay, static or from the canonical relay settings, must
	// be listed here, and a well-known public relay never can be.
	ControlledRelays []string `koanf:"controlled_relays" yaml:"controlled_relays" secret:"false"`
	// AllowedPublicRelays explicitly permits well-known public relays
	// (relayguard.IsWellKnownPublic) in non-control-plane relay lists: Loom,
	// NIP-34, DM relay lists, Soul Factory, DNS agent and FIPS relays. They
	// remain invalid in every control-plane list.
	AllowedPublicRelays []string `koanf:"allowed_public_relays" yaml:"allowed_public_relays" secret:"false"`

	// RelayAuthUnavailablePolicy is fixed to exclude_and_fail: if a relay requires
	// NIP-42 AUTH and no valid signer is available for the operation, consumers
	// must exclude that relay, surface the CLOSED/OK reason in health/error
	// metadata, and fail deterministically if the remaining relays cannot satisfy
	// the operation's read/publish success rule.
	RelayAuthUnavailablePolicy string `koanf:"relay_auth_unavailable" yaml:"relay_auth_unavailable" secret:"false"`

	// PrivateRelays and PrivateBrowserRelays are internal mirrors for runtime
	// callers that have not moved to the canonical field names yet. They are not
	// loaded from config; nostr.private_relays and nostr.private_browser_relays
	// are rejected in Load.
	PrivateRelays        []string `koanf:"-" secret:"false"`
	PrivateBrowserRelays []string `koanf:"-" secret:"false"`

	AuthorizedPubkeys []string `koanf:"authorized_pubkeys" secret:"false"`
	PublishEnabled    bool     `koanf:"publish_enabled" secret:"false"`
	// PublishQuorum is the caller-facing success threshold for daemon
	// publishes: how many configured write relays must accept an event (OK
	// true or duplicate) before a publish call returns success.
	//   - 1 (the default; 0/unset means the same): at least one relay.
	//   - N > 1: at least N relays. The service write set
	//     (ServiceWriteRelays) must have at least N relays: configuration
	//     with fewer fails validation, and canonical relay settings with
	//     fewer are refused at runtime.
	//   - -1 (PublishQuorumAllRelays): every configured write relay.
	// It does not change delivery tracking: the outbox row stays pending, and
	// relays that have not accepted keep being retried, until every write
	// relay has accepted or reached a terminal state (permanent rejection or
	// the attempt budget). Only then is the row marked published (quorum
	// reached) or abandoned (quorum not reached).
	PublishQuorum int `koanf:"publish_quorum" yaml:"publish_quorum" secret:"false"`
	// ControlPlanePublishQuorum overrides the read-model outbox publisher's
	// quorum. Nil inherits PublishQuorum, capped at its own relay count with
	// a startup warning and WARN health check when that cap is necessary.
	// An explicit value must fit the control-plane relay set.
	ControlPlanePublishQuorum *int `koanf:"control_plane_publish_quorum" yaml:"control_plane_publish_quorum" secret:"false"`
	// ClosedRetryBudget is how many times in a row the relay pool reissues a
	// REQ that a relay CLOSED with a retryable reason ("error:",
	// "rate-limited:" or an unknown prefix) before it gives up on that relay
	// and filter, surfacing a terminal CLOSED. A relay's EOSE resets the
	// count. The inbound sync (nostr subscriber, process sync) applies the
	// same budget per relay and filter, where a committed catch-up resets
	// it. 0 (unset) uses the pool default of 5; at most 100.
	ClosedRetryBudget int `koanf:"closed_retry_budget" yaml:"closed_retry_budget" secret:"false"`
	// StaleRunAfter is the maximum silence allowed between Loom kind-30100
	// status events before Bahia publishes a domain-health status event.
	StaleRunAfter time.Duration `koanf:"stale_run_after" yaml:"stale_run_after" secret:"false"`
	// LegacyRelayBackfill makes `bahia-migrate nostr` also read retired Bahia
	// request kinds from an external migration relay. The hardened Bahia
	// sidecar intentionally refuses those reads, so this must remain opt-in.
	LegacyRelayBackfill bool               `koanf:"legacy_relay_backfill" yaml:"legacy_relay_backfill" secret:"false"`
	RelayQuorum         RelayQuorumConfig  `koanf:"relay_quorum" yaml:"relay_quorum"`
	Sidecar             RelaySidecarConfig `koanf:"sidecar"`

	// IntentDomainsDisabled explicitly opts domain families out of kind-30900
	// intent processing. All registered intent domains are enabled by default.
	IntentDomainsDisabled []string `koanf:"intent_domains_disabled" yaml:"intent_domains_disabled" secret:"false"`

	// BootstrapOwners maps org UUIDs to the hex pubkey of their bootstrap
	// owner. Used only when no relay membership events (O1) or Postgres
	// org_members exist for an org. See docs/architecture/intents-and-authority.md.
	BootstrapOwners map[string]string `koanf:"bootstrap_owners" yaml:"bootstrap_owners" secret:"false"`

	// LocalStore is the daemon's local event store and inbound cursors.
	LocalStore NostrLocalStoreConfig `koanf:"local_store" yaml:"local_store"`

	// Outbound bounds the process-wide outbound admission controller that
	// every Bahia publisher crosses before relay I/O (internal/nostrout;
	// docs/runbooks/nostr-outbound-admission.md).
	Outbound NostrOutboundConfig `koanf:"outbound" yaml:"outbound"`
}

type VerifiedSnapshotConfig struct {
	Path   string `koanf:"path" yaml:"path" secret:"false"`
	SHA256 string `koanf:"sha256" yaml:"sha256" secret:"false"`
}

// IdentityRecoveryConfig is operator-only; the daemon never opens its ledger or signers.
type IdentityRecoveryConfig struct {
	LedgerPath                string                   `koanf:"ledger_path" yaml:"ledger_path" secret:"false"`
	OldPubkey                 string                   `koanf:"old_pubkey" yaml:"old_pubkey" secret:"false"`
	ReasonCode                string                   `koanf:"reason_code" yaml:"reason_code" secret:"false"`
	ControlledRelays          []string                 `koanf:"controlled_relays" yaml:"controlled_relays" secret:"false"`
	CleanupRelays             []string                 `koanf:"cleanup_relays" yaml:"cleanup_relays" secret:"false"`
	ConsumerRoster            []string                 `koanf:"consumer_roster" yaml:"consumer_roster" secret:"false"`
	AcknowledgmentAuthorities map[string]string        `koanf:"acknowledgment_authorities" yaml:"acknowledgment_authorities" secret:"false"`
	AcceptedEventIDs          []string                 `koanf:"accepted_event_ids" yaml:"accepted_event_ids" secret:"false"`
	VerifiedSnapshots         []VerifiedSnapshotConfig `koanf:"verified_snapshots" yaml:"verified_snapshots"`
	PurgeEvidencePath         string                   `koanf:"purge_evidence_path" yaml:"purge_evidence_path" secret:"false"`
	Operator                  ConfigFabricConfig       `koanf:"operator" yaml:"operator"`
	NewIdentity               ConfigFabricConfig       `koanf:"new_identity" yaml:"new_identity"`
	OldSigner                 ConfigFabricConfig       `koanf:"old_signer" yaml:"old_signer"`
}

// ConfigFabricConfig pins the independent operator identity used by daemon
// config publish and rollback. Only remote signer methods are accepted.
type ConfigFabricConfig struct {
	PublicKey string            `koanf:"public_key" yaml:"public_key" secret:"false"`
	Signer    NostrSignerConfig `koanf:"signer" yaml:"signer"`
}

func (c *ConfigFabricConfig) validate() error {
	if c.PublicKey == "" && reflect.DeepEqual(c.Signer, NostrSignerConfig{}) {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(c.Signer.Method), NostrSignerLocal) || strings.TrimSpace(c.Signer.Method) == "" {
		return fmt.Errorf("config validation failed: config_fabric.signer.method must be nip46 or nip55l")
	}
	n := NostrConfig{PublicKey: c.PublicKey, Signer: c.Signer}
	if err := n.validateServiceSigner(); err != nil {
		return fmt.Errorf("config_fabric: %w", err)
	}
	c.PublicKey, c.Signer = n.PublicKey, n.Signer
	return nil
}

// Service signer methods accepted by nostr.signer.method.
const (
	// NostrSignerLocal signs with nostr.private_key held in process memory.
	NostrSignerLocal = "local"
	// NostrSignerNIP46 delegates to any NIP-46 bunker through a dedicated
	// client key.
	NostrSignerNIP46 = "nip46"
	// NostrSignerNIP55L delegates to a local NIP-55L signer over D-Bus.
	NostrSignerNIP55L = "nip55l"
	// NostrSignerFrostr uses a 2-of-3 threshold service identity.
	NostrSignerFrostr = "frostr"

	defaultNostrSignerTimeout = 30 * time.Second
	// NIP-55L approvals may wait up to 300 s for the user, so its request
	// bound must exceed that window (docs/proposals/55L.md).
	defaultNostrSignerNIP55LTimeout = 330 * time.Second
	minNostrSignerNIP55LTimeout     = 300 * time.Second
	defaultNostrSignerAppID         = "bahia"
)

// NostrSignerConfig selects the service identity's signer. Exactly one custody
// mode is active: a remote method never coexists with nostr.private_key.
type NostrSignerConfig struct {
	// Method is local, nip46, nip55l or frostr. Empty means local when
	// nostr.private_key is set and no service identity otherwise.
	Method string `koanf:"method" yaml:"method" secret:"false"`
	// BunkerURI is a bunker:// URI or NIP-05 name (nip46 only).
	BunkerURI string `koanf:"bunker_uri" yaml:"bunker_uri" secret:"true"`
	// ClientSecretKey is Bahia's dedicated NIP-46 client key (64-char hex,
	// nip46 only). It must differ from the service key. ClientSecretKeyFile
	// is the mounted-file alternative; exactly one is set.
	ClientSecretKey     string                  `koanf:"client_secret_key" yaml:"client_secret_key" secret:"true"`
	ClientSecretKeyFile string                  `koanf:"client_secret_key_file" yaml:"client_secret_key_file" secret:"false"`
	NIP55L              NostrSignerNIP55LConfig `koanf:"nip55l" yaml:"nip55l"`
	Frostr              NostrSignerFrostrConfig `koanf:"frostr" yaml:"frostr"`
	// Timeout bounds connecting to the signer and each signer request.
	// Zero uses 30s, or 330s for nip55l, whose minimum is 300s.
	Timeout time.Duration `koanf:"timeout" yaml:"timeout" secret:"false"`
}

// SidecarAckSignerConfig pins the independent sidecar acknowledgment identity.
// Only remote custody is accepted; its private key never belongs in Bahia.
type SidecarAckSignerConfig struct {
	PublicKey         string `koanf:"public_key" yaml:"public_key" secret:"false"`
	NostrSignerConfig `koanf:",squash" yaml:",inline"`
}

func (c *SidecarAckSignerConfig) validate() error {
	if c.PublicKey == "" && reflect.DeepEqual(c.NostrSignerConfig, NostrSignerConfig{}) {
		return nil
	}
	method := strings.ToLower(strings.TrimSpace(c.Method))
	if method != NostrSignerNIP46 && method != NostrSignerNIP55L {
		return fmt.Errorf("config validation failed: nostr.sidecar.ack_signer.method must be nip46 or nip55l")
	}
	n := NostrConfig{PublicKey: c.PublicKey, Signer: c.NostrSignerConfig}
	if err := n.validateServiceSigner(); err != nil {
		return fmt.Errorf("nostr.sidecar.ack_signer: %w", err)
	}
	c.PublicKey, c.NostrSignerConfig = n.PublicKey, n.Signer
	return nil
}

// NostrSignerFrostrConfig holds only public group metadata and paths to
// mounted secrets. Neither a share nor a transport identity belongs in YAML.
type NostrSignerFrostrConfig struct {
	ShareFile        string                  `koanf:"share_file" yaml:"share_file" secret:"false"`
	TransportKeyFile string                  `koanf:"transport_key_file" yaml:"transport_key_file" secret:"false"`
	Relays           []string                `koanf:"relays" yaml:"relays" secret:"false"`
	Peers            []NostrSignerFrostrPeer `koanf:"peers" yaml:"peers"`
}

type NostrSignerFrostrPeer struct {
	ID          int    `koanf:"id" yaml:"id" secret:"false"`
	Pubkey      string `koanf:"pubkey" yaml:"pubkey" secret:"false"`
	PublicShare string `koanf:"public_share" yaml:"public_share" secret:"false"`
}

// NostrSignerNIP55LConfig addresses a NIP-55L D-Bus signer (nip55l only).
type NostrSignerNIP55LConfig struct {
	// BusAddress is a D-Bus address; empty uses the session bus.
	BusAddress string `koanf:"bus_address" yaml:"bus_address" secret:"false"`
	// AppID identifies Bahia to the signer's approval policy. Empty uses bahia.
	AppID string `koanf:"app_id" yaml:"app_id" secret:"false"`
}

// ServiceSignerMethod is the effective service signer method, or "" when no
// service identity is configured.
func (n NostrConfig) ServiceSignerMethod() string {
	if method := strings.ToLower(strings.TrimSpace(n.Signer.Method)); method != "" {
		return method
	}
	if strings.TrimSpace(n.PrivateKey) != "" {
		return NostrSignerLocal
	}
	return ""
}

// HasServiceIdentity reports whether a service signer is configured.
func (n NostrConfig) HasServiceIdentity() bool { return n.ServiceSignerMethod() != "" }

func (n *NostrConfig) validateServiceSigner() error {
	signer := &n.Signer
	signer.Method = strings.ToLower(strings.TrimSpace(signer.Method))
	signer.BunkerURI = strings.TrimSpace(signer.BunkerURI)
	signer.ClientSecretKey = strings.ToLower(strings.TrimSpace(signer.ClientSecretKey))
	signer.ClientSecretKeyFile = strings.TrimSpace(signer.ClientSecretKeyFile)
	signer.NIP55L.BusAddress = strings.TrimSpace(signer.NIP55L.BusAddress)
	signer.NIP55L.AppID = strings.TrimSpace(signer.NIP55L.AppID)
	signer.Frostr.ShareFile = strings.TrimSpace(signer.Frostr.ShareFile)
	signer.Frostr.TransportKeyFile = strings.TrimSpace(signer.Frostr.TransportKeyFile)
	n.PublicKey = strings.ToLower(strings.TrimSpace(n.PublicKey))
	n.ServiceID = strings.TrimSpace(n.ServiceID)
	n.OperatorRootPubkey = strings.ToLower(strings.TrimSpace(n.OperatorRootPubkey))
	n.TrustEpochInventoryPath = strings.TrimSpace(n.TrustEpochInventoryPath)
	if (n.ServiceID == "") != (n.OperatorRootPubkey == "") {
		return fmt.Errorf("config validation failed: nostr.service_id and nostr.operator_root_pubkey must be configured together")
	}
	if n.ServiceID != "" && (strings.ContainsAny(n.ServiceID, ": \t\r\n") || !isHexKey(n.OperatorRootPubkey)) {
		return fmt.Errorf("config validation failed: invalid nostr.service_id or nostr.operator_root_pubkey")
	}
	if n.ServiceID != "" && !isHexKey(n.PublicKey) {
		return fmt.Errorf("config validation failed: trust epoch requires explicit nostr.public_key as the legacy identity")
	}
	if n.OperatorRootPubkey != "" && n.OperatorRootPubkey == n.PublicKey {
		return fmt.Errorf("config validation failed: nostr.operator_root_pubkey must be independent of nostr.public_key")
	}
	if signer.Timeout < 0 {
		return fmt.Errorf("config validation failed: nostr.signer.timeout must not be negative")
	}
	if signer.Timeout == 0 {
		signer.Timeout = defaultNostrSignerTimeout
		if signer.Method == NostrSignerNIP55L {
			signer.Timeout = defaultNostrSignerNIP55LTimeout
		}
	}
	if n.PublicKey != "" && !isHexKey(n.PublicKey) {
		return fmt.Errorf("config validation failed: nostr.public_key must be 64 hex characters")
	}
	nip46Set := signer.BunkerURI != "" || signer.ClientSecretKey != "" || signer.ClientSecretKeyFile != ""
	nip55lSet := signer.NIP55L != (NostrSignerNIP55LConfig{})
	frostrSet := signer.Frostr.ShareFile != "" || signer.Frostr.TransportKeyFile != "" || len(signer.Frostr.Relays) != 0 || len(signer.Frostr.Peers) != 0
	switch signer.Method {
	case "", NostrSignerLocal:
		if nip46Set || nip55lSet || frostrSet {
			return fmt.Errorf("config validation failed: nostr.signer remote settings require nostr.signer.method nip46, nip55l or frostr")
		}
		if signer.Method == NostrSignerLocal && strings.TrimSpace(n.PrivateKey) == "" {
			return fmt.Errorf("config validation failed: nostr.signer.method=local requires nostr.private_key")
		}
		return nil
	case NostrSignerNIP46:
		if frostrSet {
			return fmt.Errorf("config validation failed: nostr.signer.frostr settings require nostr.signer.method=frostr")
		}
		if nip55lSet {
			return fmt.Errorf("config validation failed: nostr.signer.nip55l settings require nostr.signer.method=nip55l")
		}
		if signer.BunkerURI == "" {
			return fmt.Errorf("config validation failed: nostr.signer.method=nip46 requires nostr.signer.bunker_uri")
		}
		if (signer.ClientSecretKey == "") == (signer.ClientSecretKeyFile == "") {
			return fmt.Errorf("config validation failed: nostr.signer.method=nip46 requires exactly one of nostr.signer.client_secret_key or nostr.signer.client_secret_key_file")
		}
		if signer.ClientSecretKey != "" && !isHexKey(signer.ClientSecretKey) {
			return fmt.Errorf("config validation failed: nostr.signer.client_secret_key must be 64 hex characters")
		}
		if signer.ClientSecretKeyFile != "" && !filepath.IsAbs(signer.ClientSecretKeyFile) {
			return fmt.Errorf("config validation failed: nostr.signer.client_secret_key_file must be an absolute path")
		}
	case NostrSignerNIP55L:
		if frostrSet {
			return fmt.Errorf("config validation failed: nostr.signer.frostr settings require nostr.signer.method=frostr")
		}
		if nip46Set {
			return fmt.Errorf("config validation failed: nostr.signer bunker and client key settings require nostr.signer.method=nip46")
		}
		if signer.NIP55L.AppID == "" {
			signer.NIP55L.AppID = defaultNostrSignerAppID
		}
		if signer.Timeout < minNostrSignerNIP55LTimeout {
			return fmt.Errorf("config validation failed: nostr.signer.timeout must be at least %s for nostr.signer.method=nip55l (signer approvals may take 300s)", minNostrSignerNIP55LTimeout)
		}
	case NostrSignerFrostr:
		if nip46Set || nip55lSet {
			return fmt.Errorf("config validation failed: frostr cannot use nip46 or nip55l settings")
		}
		if !filepath.IsAbs(signer.Frostr.ShareFile) || !filepath.IsAbs(signer.Frostr.TransportKeyFile) {
			return fmt.Errorf("config validation failed: nostr.signer.frostr share_file and transport_key_file must be absolute mounted-secret paths")
		}
		if len(signer.Frostr.Peers) != 2 || len(signer.Frostr.Relays) == 0 {
			return fmt.Errorf("config validation failed: nostr.signer.frostr requires two peers and at least one relay")
		}
		ids := map[int]bool{}
		pubkeys := map[string]bool{}
		for i := range signer.Frostr.Peers {
			p := &signer.Frostr.Peers[i]
			p.Pubkey = strings.ToLower(strings.TrimSpace(p.Pubkey))
			p.PublicShare = strings.ToLower(strings.TrimSpace(p.PublicShare))
			if p.ID < 1 || p.ID > 3 || ids[p.ID] || !isHexKey(p.Pubkey) || p.PublicShare == "" || pubkeys[p.Pubkey] {
				return fmt.Errorf("config validation failed: nostr.signer.frostr.peers[%d] has invalid or duplicate public identity/share", i)
			}
			ids[p.ID], pubkeys[p.Pubkey] = true, true
		}
		for _, relay := range signer.Frostr.Relays {
			if !strings.HasPrefix(relay, "wss://") {
				return fmt.Errorf("config validation failed: nostr.signer.frostr.relays must use wss")
			}
		}
	default:
		return fmt.Errorf("config validation failed: nostr.signer.method must be one of local, nip46, nip55l, frostr")
	}
	if strings.TrimSpace(n.PrivateKey) != "" {
		return fmt.Errorf("config validation failed: nostr.private_key must not be set with nostr.signer.method=%s; the remote signer holds the service key", signer.Method)
	}
	if n.PublicKey == "" {
		return fmt.Errorf("config validation failed: nostr.signer.method=%s requires nostr.public_key to pin the service identity", signer.Method)
	}
	return nil
}

func isHexKey(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// NostrOutboundConfig bounds the process-wide outbound Nostr admission
// controller: one shared instance per process gates every relay pool, the
// Signet management plane, the SoulFactory relay clients, and every NIP-46
// signer RPC. Every value is optional; a zero value keeps the controller's
// bounded default (aggregate 45 events/min burst 15; priority 10/4, state
// 10/3, general 10/3, bulk 5/1, signer 10/4; per-relay wire 40 frames/min
// burst 13 plus a reserved priority share of 15/5; breaker 2s doubling to
// 1m; duplicate receipts 4096 entries for 10m). There is no unlimited
// setting: admission is fail-closed.
type NostrOutboundConfig struct {
	// KillSwitchFile is the file-backed emergency kill switch, checked on
	// every admission: the content 1, true, stop, stopped, disable, or
	// disabled rejects every new publication (signer RPCs included) before
	// relay I/O; a missing file permits bounded traffic and an unreadable
	// configured file fails closed. Also settable through
	// BAHIA_NOSTR_OUTBOUND_KILL_SWITCH_FILE.
	KillSwitchFile string `koanf:"kill_switch_file" yaml:"kill_switch_file" secret:"false"`
	// Aggregate bounds all lanes together (events per minute).
	Aggregate NostrOutboundLaneConfig `koanf:"aggregate" yaml:"aggregate"`
	// Lanes partition the aggregate budget per purpose so state repair and
	// bulk operations can never consume the priority capacity reserved for
	// operator results and tombstones.
	Lanes NostrOutboundLaneConfigs `koanf:"lanes" yaml:"lanes"`
	// RelayWire bounds non-priority EVENT frames per relay, charged
	// immediately before every frame including NIP-42 AUTH retries.
	RelayWire NostrOutboundLaneConfig `koanf:"relay_wire" yaml:"relay_wire"`
	// RelayWirePriority is each relay's reserved wire share for priority
	// frames (tombstones, gift wraps, ContextVM results).
	RelayWirePriority NostrOutboundLaneConfig `koanf:"relay_wire_priority" yaml:"relay_wire_priority"`
	// BreakerMin/BreakerMax bound the exponential backoff of the shared
	// circuit breaker that any relay rate-limited: response opens.
	BreakerMin time.Duration `koanf:"breaker_min" yaml:"breaker_min" secret:"false"`
	BreakerMax time.Duration `koanf:"breaker_max" yaml:"breaker_max" secret:"false"`
	// DuplicateTTL/DuplicateLimit bound the per-destination receipt cache
	// that suppresses replays of an already-accepted signed event.
	DuplicateTTL   time.Duration `koanf:"duplicate_ttl" yaml:"duplicate_ttl" secret:"false"`
	DuplicateLimit int           `koanf:"duplicate_limit" yaml:"duplicate_limit" secret:"false"`
}

// NostrOutboundLaneConfig is one token-bucket budget in events (or frames)
// per minute. Zero values keep the controller's bounded default for that
// lane; negative values are rejected by validation.
type NostrOutboundLaneConfig struct {
	RatePerMinute int `koanf:"rate_per_minute" yaml:"rate_per_minute" secret:"false"`
	Burst         int `koanf:"burst" yaml:"burst" secret:"false"`
}

// NostrOutboundLaneConfigs are the per-purpose admission lanes.
type NostrOutboundLaneConfigs struct {
	// Priority carries kind 5 tombstones, kind 1059 gift wraps, and kind
	// 25910 ContextVM traffic.
	Priority NostrOutboundLaneConfig `koanf:"priority" yaml:"priority"`
	// State carries replaceable (10000-19999) and addressable
	// (30000-39999) events.
	State NostrOutboundLaneConfig `koanf:"state" yaml:"state"`
	// General carries everything else.
	General NostrOutboundLaneConfig `koanf:"general" yaml:"general"`
	// Bulk carries declared multi-event operations only (Concord rotations
	// and Direct Invite batches); its events are paced, not refused.
	Bulk NostrOutboundLaneConfig `koanf:"bulk" yaml:"bulk"`
	// Signer carries NIP-46 remote-signer requests (kind 24133).
	Signer NostrOutboundLaneConfig `koanf:"signer" yaml:"signer"`
}

const (
	DMRelayListFeatureNotifications = "notifications"
	DMRelayListIdentityService      = "service"
)

// DMRelayListConfig configures an explicit NIP-51 kind 10050 receive relay list.
// It is never inferred from browser, service, or ContextVM relay policies.
type DMRelayListConfig struct {
	Enabled  bool     `koanf:"enabled" yaml:"enabled" secret:"false"`
	Feature  string   `koanf:"feature" yaml:"feature" secret:"false"`
	Identity string   `koanf:"identity" yaml:"identity" secret:"false"`
	Relays   []string `koanf:"relays" yaml:"relays" secret:"false"`
}

// Publish quorum values for NostrConfig.PublishQuorum.
const (
	// PublishQuorumDefault succeeds once one write relay has accepted.
	PublishQuorumDefault = 1
	// PublishQuorumAllRelays succeeds only once every write relay has accepted.
	PublishQuorumAllRelays = -1
)

// Bounds for NostrConfig.ClosedRetryBudget.
const (
	// ClosedRetryBudgetDefault matches the relay pool's own default.
	ClosedRetryBudgetDefault = 5
	// ClosedRetryBudgetMax caps the budget so a misconfiguration cannot
	// bring back retry-forever.
	ClosedRetryBudgetMax = 100
)

// RelayQuorumConfig holds readiness quorum thresholds by operating mode.
type RelayQuorumConfig struct {
	FullMinHealthy      int `koanf:"full_min_healthy" yaml:"full_min_healthy" secret:"false"`
	DegradedMinHealthy  int `koanf:"degraded_min_healthy" yaml:"degraded_min_healthy" secret:"false"`
	EmergencyMinHealthy int `koanf:"emergency_min_healthy" yaml:"emergency_min_healthy" secret:"false"`
}

// RelaySidecarConfig holds the local Khatru relay sidecar settings.
type RelaySidecarConfig struct {
	Enabled              bool                   `koanf:"enabled" secret:"false"`
	ListenAddr           string                 `koanf:"listen_addr" secret:"false"`
	PublicURL            string                 `koanf:"public_url" secret:"false"`
	BackendURL           string                 `koanf:"backend_url" secret:"false"`
	DataDir              string                 `koanf:"data_dir" secret:"false"`
	MirrorExternal       bool                   `koanf:"mirror_external" secret:"false"`
	EventRetention       time.Duration          `koanf:"event_retention" secret:"false"`
	RequestRetention     time.Duration          `koanf:"request_retention" secret:"false"`
	AuthPrivateKey       string                 `koanf:"auth_private_key" secret:"true"`
	AckPrivateKeyFile    string                 `koanf:"ack_private_key_file" yaml:"ack_private_key_file" secret:"false"`
	AckSigner            SidecarAckSignerConfig `koanf:"ack_signer" yaml:"ack_signer"`
	AdministratorPubkeys []string               `koanf:"administrator_pubkeys" yaml:"administrator_pubkeys" secret:"false"`
	ConfigTrustedPubkeys []string               `koanf:"config_trusted_pubkeys" yaml:"config_trusted_pubkeys" secret:"false"`
	AdminPolicyPath      string                 `koanf:"admin_policy_path" yaml:"admin_policy_path" secret:"false"`
	ConfigProjectionPath string                 `koanf:"config_projection_path" yaml:"config_projection_path" secret:"false"`
	ServiceID            string                 `koanf:"service_id" yaml:"service_id" secret:"false"`
	Scope                string                 `koanf:"scope" yaml:"scope" secret:"false"`
	MaxQueryLimit        int                    `koanf:"max_query_limit" secret:"false"`
	// SubscriberQueueSize bounds the live events buffered per client
	// connection. A subscription that would overflow it is CLOSED so the client
	// re-subscribes from its cursor, instead of silently missing events.
	SubscriberQueueSize int `koanf:"subscriber_queue_size" yaml:"subscriber_queue_size" secret:"false"`
	// Retention is by kind class. EventRetention caps the age of stored
	// regular events that are not RequestRetentionKinds (for example 4903
	// audit facts); zero, the default, keeps them durably. RequestRetention
	// bounds RequestRetentionKinds. Replaceable and addressable events and
	// NIP-09 deletion requests are never age-swept: latest-wins bounds the
	// former and the latter must outlive what they delete. Ephemeral kinds are
	// never stored. NIP-40 expiration is honoured for every stored event.
	//
	// RequestRetentionKinds defaults to ContextVM 25910 and gift wraps
	// 1059/21059. Replaceable, addressable and kind-5 entries are rejected.
	RequestRetentionKinds []int `koanf:"request_retention_kinds" yaml:"request_retention_kinds" secret:"false"`
	// NegentropyMaxEvents bounds the set a single NIP-77 session reconciles.
	// A NEG-OPEN whose filter matches more is refused with NEG-ERR instead of
	// being silently truncated, so the client narrows the filter.
	NegentropyMaxEvents int `koanf:"negentropy_max_events" yaml:"negentropy_max_events" secret:"false"`
	// ReadAuthMode controls NIP-42 authentication for REQ and COUNT filters
	// that target non-public kinds or protected cp-state topics.
	// Values:
	//   "enforce" - CLOSED auth-required for unauthenticated protected
	//               REQs and NIP-11 advertises auth_required (default; an
	//               empty or unknown value normalises to this).
	//   "warn"    - log but allow unauthenticated reads. Explicit opt-out
	//               for migrations; protected records such as the
	//               soul-factory-runtime-policy are then readable by anyone
	//               who can connect.
	//   "off"     - no read-side auth.
	ReadAuthMode string `koanf:"read_auth_mode" yaml:"read_auth_mode" secret:"false"`
	// ReadAuthAllowedPubkeys are additional hex pubkeys allowed to read
	// protected kinds, beyond the admin allowlist, intent authors and the
	// service pubkey. Typically fleet operator keys.
	ReadAuthAllowedPubkeys []string `koanf:"read_auth_allowed_pubkeys" yaml:"read_auth_allowed_pubkeys" secret:"false"`
}

// Bounds for RelaySidecarConfig.SubscriberQueueSize. Each slot costs two words
// per connection, so the ceiling keeps a connection's queue under ~1 MiB.
const (
	DefaultRelaySidecarSubscriberQueueSize = 1024
	MaxRelaySidecarSubscriberQueueSize     = 1 << 16
)

// Relay sidecar retention and NIP-77 defaults and bounds. The minimum
// retentions reject unit-less values (a bare 168 is 168ns) that would sweep
// everything.
const (
	DefaultRelaySidecarRequestRetention    = 24 * time.Hour
	MinRelaySidecarRequestRetention        = time.Minute
	MinRelaySidecarEventRetention          = time.Hour
	DefaultRelaySidecarNegentropyMaxEvents = 1_000_000
	MaxRelaySidecarNegentropyMaxEvents     = 10_000_000
)

// Read auth mode values.
const (
	ReadAuthModeEnforce = "enforce"
	ReadAuthModeWarn    = "warn"
	ReadAuthModeOff     = "off"
)

// DefaultRelaySidecarRequestRetentionKinds are ContextVM messages (25910) and
// their persistent (1059) and ephemeral (21059) gift-wrap transports.
func DefaultRelaySidecarRequestRetentionKinds() []int {
	return []int{25910, 1059, 21059}
}

// validateRelaySidecarRetention checks the sidecar's per-kind-class retention.
func validateRelaySidecarRetention(sidecar *RelaySidecarConfig) error {
	if sidecar.EventRetention < 0 || (sidecar.EventRetention > 0 && sidecar.EventRetention < MinRelaySidecarEventRetention) {
		return fmt.Errorf("config validation failed: nostr.sidecar.event_retention must be 0 (durable) or at least %s when sidecar is enabled", MinRelaySidecarEventRetention)
	}
	if sidecar.RequestRetention < MinRelaySidecarRequestRetention {
		return fmt.Errorf("config validation failed: nostr.sidecar.request_retention must be at least %s when sidecar is enabled", MinRelaySidecarRequestRetention)
	}
	seen := make(map[int]struct{}, len(sidecar.RequestRetentionKinds))
	for _, kind := range sidecar.RequestRetentionKinds {
		switch {
		case kind < 0 || kind > 65535:
			return fmt.Errorf("config validation failed: nostr.sidecar.request_retention_kinds: kind %d is outside 0-65535", kind)
		case kind == 5:
			return fmt.Errorf("config validation failed: nostr.sidecar.request_retention_kinds: kind 5 deletion requests must outlive the events they delete")
		case kind == 0 || kind == 3 || (kind >= 10000 && kind < 20000) || (kind >= 30000 && kind < 40000):
			return fmt.Errorf("config validation failed: nostr.sidecar.request_retention_kinds: kind %d is replaceable or addressable; latest-wins bounds it and it is never age-swept", kind)
		}
		if _, dup := seen[kind]; dup {
			return fmt.Errorf("config validation failed: nostr.sidecar.request_retention_kinds: duplicate kind %d", kind)
		}
		seen[kind] = struct{}{}
	}
	if sidecar.NegentropyMaxEvents <= 0 || sidecar.NegentropyMaxEvents > MaxRelaySidecarNegentropyMaxEvents {
		return fmt.Errorf("config validation failed: nostr.sidecar.negentropy_max_events must be between 1 and %d when sidecar is enabled", MaxRelaySidecarNegentropyMaxEvents)
	}
	return nil
}

// RelayAdministrationAuthorization values declare why a NIP-86 target is in
// scope. They are operator assertions for Bahia-owned/Bahia-authorized relays;
// relay-side authorization is still enforced by the relay against the signed
// NIP-98 administrator pubkey.
const (
	RelayAdministrationBahiaOwned      = "bahia_owned"
	RelayAdministrationBahiaAuthorized = "bahia_authorized"
)

// RelayAdministrationConfig holds optional NIP-86 HTTP relay-owner management
// settings. It is disabled by default and intentionally separate from NIP-42
// websocket AUTH and ContextVM application/control-plane mutation transport.
type RelayAdministrationConfig struct {
	Enabled                    bool                        `koanf:"enabled" yaml:"enabled" secret:"false"`
	AdministratorPrivateKeyRef string                      `koanf:"administrator_private_key_ref" yaml:"administrator_private_key_ref" secret:"true"`
	Targets                    []RelayAdministrationTarget `koanf:"targets" yaml:"targets"`
}

// RelayAdministrationTarget is one explicitly allowed NIP-86 management target.
// RelayURL is the websocket relay URL used in the NIP-98 `u` tag. HTTPURL may
// be set when the relay's HTTP management endpoint differs from the ws/wss URL
// converted to http/https.
type RelayAdministrationTarget struct {
	Ref                  string   `koanf:"ref" yaml:"ref" secret:"false"`
	RelayURL             string   `koanf:"relay_url" yaml:"relay_url" secret:"false"`
	HTTPURL              string   `koanf:"http_url" yaml:"http_url" secret:"false"`
	Authorization        string   `koanf:"authorization" yaml:"authorization" secret:"false"`
	AdministratorPubkeys []string `koanf:"administrator_pubkeys" yaml:"administrator_pubkeys" secret:"false"`
}

// ReconcileConfig holds reconciliation loop settings.
type ReconcileConfig struct {
	Interval time.Duration `koanf:"interval" secret:"false"`
	Enabled  bool          `koanf:"enabled" secret:"false"`
}

// RuntimeTargetConfig holds the connection settings for one runtime target.
type RuntimeTargetConfig struct {
	Type          string `koanf:"type" secret:"false"`
	DockerHost    string `koanf:"docker_host" secret:"false"`
	PodmanHost    string `koanf:"podman_host" secret:"false"`
	EndpointRef   string `koanf:"endpoint_ref" secret:"false"`
	ComposeDir    string `koanf:"compose_dir" secret:"false"`
	BahiaOwned    *bool  `koanf:"bahia_owned" secret:"false"`
	ExecutionMode string `koanf:"execution_mode" secret:"false"`
	KubeContext   string `koanf:"kube_context" secret:"false"`
	KubeNamespace string `koanf:"kube_namespace" secret:"false"`
	KubeConfig    string `koanf:"kube_config" secret:"false"`

	// VM holds settings for the vm-firecracker and vm-qemu runtime types.
	VM RuntimeVMConfig `koanf:"vm"`

	ResolvedEndpoint RuntimeEndpointConfig `koanf:"-"`
}

// RuntimeVMConfig holds host-local VM runtime settings for the
// vm-firecracker and vm-qemu runtime types. Setting any of these fields for a
// non-VM runtime type is a configuration error (explicit-failure convention).
type RuntimeVMConfig struct {
	// StateDir is the host directory holding per-instance VM state
	// (pidfiles, API sockets, metadata.json, overlays).
	StateDir string `koanf:"state_dir" secret:"false"`
	// ImageRoot is the host directory containing VM image release channels
	// (each channel a hash-pinned release dir with manifest.json and an
	// atomic "current" symlink).
	ImageRoot string `koanf:"image_root" secret:"false"`
	// LibvirtURI is the libvirt connection URI (vm-qemu only).
	LibvirtURI string `koanf:"libvirt_uri" secret:"false"`
	// VsockGuestPort is the guest agent vsock port used for ping/metrics.
	VsockGuestPort int `koanf:"vsock_guest_port" secret:"false"`
	// VCPUs is the default vCPU count for instances without an explicit spec.
	VCPUs int `koanf:"vcpus" secret:"false"`
	// MemoryMB is the default memory size (MiB) for instances without an
	// explicit spec.
	MemoryMB int `koanf:"memory_mb" secret:"false"`
	// NetworkProfile names the host network profile applied to instances.
	NetworkProfile string `koanf:"network_profile" secret:"false"`
}

// Empty reports whether no VM runtime settings are configured.
func (c RuntimeVMConfig) Empty() bool {
	return strings.TrimSpace(c.StateDir) == "" &&
		strings.TrimSpace(c.ImageRoot) == "" &&
		strings.TrimSpace(c.LibvirtURI) == "" &&
		c.VsockGuestPort == 0 &&
		c.VCPUs == 0 &&
		c.MemoryMB == 0 &&
		strings.TrimSpace(c.NetworkProfile) == ""
}

// RuntimeEndpointConfig holds server-managed Docker endpoint transport settings.
type RuntimeEndpointConfig struct {
	Ref                string `koanf:"-" secret:"false"`
	DockerHost         string `koanf:"docker_host" secret:"false"`
	CACertFile         string `koanf:"ca_cert_file" secret:"false"`
	ClientCertFile     string `koanf:"client_cert_file" secret:"false"`
	ClientKeyFile      string `koanf:"client_key_file" secret:"false"`
	InsecureSkipVerify bool   `koanf:"insecure_skip_verify" secret:"false"`
}

// Empty reports whether no endpoint transport settings are configured.
func (c RuntimeEndpointConfig) Empty() bool {
	return strings.TrimSpace(c.DockerHost) == "" &&
		strings.TrimSpace(c.CACertFile) == "" &&
		strings.TrimSpace(c.ClientCertFile) == "" &&
		strings.TrimSpace(c.ClientKeyFile) == "" &&
		!c.InsecureSkipVerify
}

// RuntimeConfig holds runtime targeting settings.
//
// The flat fields are compatibility aliases for runtime.type,
// runtime.docker_host, and runtime.compose_dir configuration.
// Prefer runtime.default.* plus
// runtime.environments.<environment-name>.*. Environment variables for nested
// runtime settings must use double underscores, for example:
// BAHIA_RUNTIME__DEFAULT__TYPE=compose and
// BAHIA_RUNTIME__ENVIRONMENTS__production__COMPOSE_DIR=/srv/bahia/prod.
type RuntimeConfig struct {
	// Legacy flat fields.
	Type          string          `koanf:"type" secret:"false"`
	DockerHost    string          `koanf:"docker_host" secret:"false"`
	PodmanHost    string          `koanf:"podman_host" secret:"false"`
	ComposeDir    string          `koanf:"compose_dir" secret:"false"`
	BahiaOwned    *bool           `koanf:"bahia_owned" secret:"false"`
	ExecutionMode string          `koanf:"execution_mode" secret:"false"`
	KubeContext   string          `koanf:"kube_context" secret:"false"`
	KubeNamespace string          `koanf:"kube_namespace" secret:"false"`
	KubeConfig    string          `koanf:"kube_config" secret:"false"`
	VM            RuntimeVMConfig `koanf:"vm"`

	// KeepImages is how many images of a service's repository that no
	// container uses stay on the host after a successful deploy of it, as the
	// way back to an earlier release without a registry. Older unused images
	// of that repository are removed; images in use never are. A negative
	// value keeps every image.
	KeepImages int `koanf:"keep_images" secret:"false"`

	// Environment-targeted fields.
	Default      RuntimeTargetConfig              `koanf:"default"`
	Environments map[string]RuntimeTargetConfig   `koanf:"environments"`
	Endpoints    map[string]RuntimeEndpointConfig `koanf:"endpoints"`
}

// LogConfig holds logging settings.
type LogConfig struct {
	Level  string `koanf:"level" secret:"false"`
	Format string `koanf:"format" secret:"false"`
}

// AuthConfig holds authentication settings.
// When enabled, protected HTTP routes require NIP-98 Authorization headers.
type AuthConfig struct {
	Enabled               bool     `koanf:"enabled" secret:"false"`
	BootstrapOwnerPubkeys []string `koanf:"bootstrap_owner_pubkeys" secret:"false"`
}

// OperatorAccessConfig holds system-operator allowlists for privileged API routes.
type OperatorAccessConfig struct {
	AllowedSubjects []string `koanf:"allowed_subjects" secret:"false"`
	AllowedPubkeys  []string `koanf:"allowed_pubkeys" secret:"false"`
	AllowedEmails   []string `koanf:"allowed_emails" secret:"false"`
}

// Empty reports whether no operator identities are configured.
func (c OperatorAccessConfig) Empty() bool {
	return len(c.AllowedSubjects) == 0 && len(c.AllowedPubkeys) == 0 && len(c.AllowedEmails) == 0
}

// Signer-first operator methods cannot authorize subjects or email addresses.
// Reject enabled surfaces without pubkeys at load rather than locking out all
// operators at request time. Use the same key normalization as the global list.
func validateSignerFirstOperatorAllowlist(surface string, access *OperatorAccessConfig) error {
	pubkeys, err := normalizePubkeyList(access.AllowedPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: %s.allowed_pubkeys: %w", surface, err)
	}
	if len(pubkeys) == 0 {
		if len(access.AllowedSubjects) > 0 || len(access.AllowedEmails) > 0 {
			return fmt.Errorf("config validation failed: %s operator allowlist must include allowed_pubkeys when %s.enabled=true; allowed_subjects and allowed_emails do not authorize signer-first requests", surface, surface)
		}
		return fmt.Errorf("config validation failed: %s operator allowlist is required when %s.enabled=true (set %s.allowed_pubkeys)", surface, surface, surface)
	}
	access.AllowedPubkeys = pubkeys
	return nil
}

// AdoptionConfig holds privileged adoption route settings.
type AdoptionConfig struct {
	Enabled              bool `koanf:"enabled" secret:"false"`
	AllowRawDockerHosts  bool `koanf:"allow_raw_docker_hosts" secret:"false"`
	AllowComposeTakeover bool `koanf:"allow_compose_takeover" secret:"false"`
	// ComposeRoot is the directory on the daemon's own filesystem under which
	// each adopted Compose unit gets a directory for the files Bahia renders.
	// It must persist across restarts of the daemon.
	ComposeRoot          string `koanf:"compose_root" secret:"false"`
	OperatorAccessConfig `koanf:",squash"`
}

// DirectRuntimeConfig holds privileged direct runtime action route settings.
type DirectRuntimeConfig struct {
	Enabled              bool `koanf:"enabled" secret:"false"`
	OperatorAccessConfig `koanf:",squash"`
}

// CORSConfig holds CORS middleware settings.
type CORSConfig struct {
	// AllowedOrigins is the list of origins allowed to make cross-origin requests.
	// If empty, no origins are allowed (secure default).
	// Use ["*"] only for development.
	AllowedOrigins []string `koanf:"allowed_origins" secret:"false"`
}

// BlossomConfig holds Blossom media/blob storage settings.
type BlossomConfig struct {
	Enabled      bool          `koanf:"enabled" secret:"false"`
	URL          string        `koanf:"url" secret:"false"`
	Servers      []string      `koanf:"servers" secret:"false"`
	Timeout      time.Duration `koanf:"timeout" secret:"false"`
	MaxRetries   int           `koanf:"max_retries" secret:"false"`
	RetryDelay   time.Duration `koanf:"retry_delay" secret:"false"`
	PrivateKey   string        `koanf:"private_key" secret:"true"`
	StorageClass string        `koanf:"storage_class" secret:"false"`
}

// OCIServerConfig holds server-side OCI registry settings.
type OCIServerConfig struct {
	Enabled                 bool                      `koanf:"enabled" secret:"false"`
	PublicHost              string                    `koanf:"public_host" secret:"false"`
	SpoolDir                string                    `koanf:"spool_dir" secret:"false"`
	UploadExpiry            time.Duration             `koanf:"upload_expiry" secret:"false"`
	AllowAnonymousPullCIDRs []string                  `koanf:"allow_anonymous_pull_cidrs" secret:"false"`
	TrustedProxyCIDRs       []string                  `koanf:"trusted_proxy_cidrs" secret:"false"`
	AuthorizedPushPubkeys   []string                  `koanf:"authorized_push_pubkeys" secret:"false"`
	ServiceAccounts         []OCIServiceAccountConfig `koanf:"service_accounts"`
}

// OCIServiceAccountConfig defines a basic-auth service account for OCI token/auth flows.
type OCIServiceAccountConfig struct {
	Username     string   `koanf:"username" secret:"false"`
	PasswordHash string   `koanf:"password_hash" secret:"true"`
	Permissions  []string `koanf:"permissions" secret:"false"`   // pull, push
	RepoPrefixes []string `koanf:"repo_prefixes" secret:"false"` // e.g. cascadia/
}

// HiveCIDispatchPolicyConfig authorizes build-dependency dispatch from configured
// repositories. Canonical pipeline policies are separate operator-signed intents.
type HiveCIDispatchPolicyConfig struct {
	RepoCoordinate    string                        `koanf:"repo_coordinate" yaml:"repo_coordinate" secret:"false"`
	WorkflowPath      string                        `koanf:"workflow_path" yaml:"workflow_path" secret:"false"`
	ServiceName       string                        `koanf:"service_name" yaml:"service_name" secret:"false"`
	Enabled           *bool                         `koanf:"enabled" yaml:"enabled" secret:"false"`
	BuildDependencies []HiveCIBuildDependencyConfig `koanf:"build_dependencies" yaml:"build_dependencies"`
}

// HiveCIBuildDependencyConfig declares one fleet-authorized build context.
// The repository's default-branch head is resolved to an immutable commit at
// dispatch time; repository-controlled workflow input never selects dependencies.
type HiveCIBuildDependencyConfig struct {
	Name     string `koanf:"name" yaml:"name" secret:"false"`
	CloneURL string `koanf:"clone_url" yaml:"clone_url" secret:"false"`
}

// HiveCIDependencyGiteaConfig configures read-only fleet Gitea access for
// resolving authorized build dependencies. When omitted, the existing private
// mirror initiator endpoint is reused.
type HiveCIDependencyGiteaConfig struct {
	BaseURL string `koanf:"base_url" yaml:"base_url" secret:"false"`
	Token   string `koanf:"token" yaml:"token" secret:"true"`
}

// HiveCIInitiatorConfig configures the fleet Gitea private-mirror and Hive-CI
// build initiation adapter. The source credential is never configured here —
// it is resolved per request from an opaque server-side secret reference.
type HiveCIInitiatorConfig struct {
	Enabled bool `koanf:"enabled" secret:"false"`
	// GiteaBaseURL is the fleet Gitea API base URL, e.g. https://git.fleet.internal
	GiteaBaseURL string `koanf:"gitea_base_url" secret:"false"`
	// GiteaToken is the fleet Gitea admin token used for mirror provisioning.
	GiteaToken string `koanf:"gitea_token" secret:"true"`
	// MirrorOwner is the Gitea org/user that owns private mirrors.
	MirrorOwner string `koanf:"mirror_owner" secret:"false"`
	// WorkflowPath is the Hive-CI workflow file invoked for builds.
	WorkflowPath string `koanf:"workflow_path" secret:"false"`
	// SourceProvider explicitly selects github or gitea; it is never inferred.
	SourceProvider string `koanf:"source_provider" secret:"false"`
	// SourceCloneURL optionally overrides GitHub and is required for Gitea.
	SourceCloneURL string `koanf:"source_clone_url" secret:"false"`
	// SourceAuthUsername is the non-secret username for Gitea password/token auth.
	SourceAuthUsername string `koanf:"source_auth_username" secret:"false"`
	// MirrorReadUsername is a dedicated read-only fleet Gitea clone identity.
	MirrorReadUsername string `koanf:"mirror_read_username" secret:"false"`
	// MirrorReadCredentialRef is its opaque service-secret UUID.
	MirrorReadCredentialRef string `koanf:"mirror_read_credential_ref" secret:"true"`
	// RepoAnnouncementAddr carries the NIP-34 30617 address of the mirror.
	RepoAnnouncementAddr string `koanf:"repo_announcement_addr" secret:"false"`
	// RelayHint is attached to published run-request/evidence events.
	RelayHint string `koanf:"relay_hint" secret:"false"`
}

// HiveCIReleaseAttestorConfig configures the release attestor: the part of
// this service that signs a release attestation (kind 4903) for a successful
// build result that carries a tested image, its SBOM and its provenance. It
// signs through Signet as its own identity, never as the service key, and
// that identity's public key must be listed in hiveci.trusted_release_attestors.
//
// Each Signet credential is given either as text or, with the _ref form, as
// the id of a secret in Bahia's secret store; the daemon then reads it from
// the store each time it connects, so the text is in no configuration file
// or environment.
type HiveCIReleaseAttestorConfig struct {
	Enabled                  bool          `koanf:"enabled" yaml:"enabled" secret:"false"`
	SignetBunkerURI          string        `koanf:"signet_bunker_uri" yaml:"signet_bunker_uri" secret:"true"`
	SignetBunkerURIRef       string        `koanf:"signet_bunker_uri_ref" yaml:"signet_bunker_uri_ref" secret:"true"`
	SignetClientSecretKey    string        `koanf:"signet_client_secret_key" yaml:"signet_client_secret_key" secret:"true"`
	SignetClientSecretKeyRef string        `koanf:"signet_client_secret_key_ref" yaml:"signet_client_secret_key_ref" secret:"true"`
	SignetConnectTimeout     time.Duration `koanf:"signet_connect_timeout" yaml:"signet_connect_timeout" secret:"false"`
}

// HiveCIConfig holds Hive-CI integration settings.
type HiveCIConfig struct {
	Enabled                  bool     `koanf:"enabled" secret:"false"`
	TrustedCIPubkeys         []string `koanf:"trusted_ci_pubkeys" secret:"false"`
	TrustedLoomWorkerPubkeys []string `koanf:"trusted_loom_worker_pubkeys" secret:"false"`
	TrustedReleaseAttestors  []string `koanf:"trusted_release_attestors" secret:"false"`
	// ReleaseAttestor makes this service attest the releases that trusted
	// builds produce, signing as an identity of its own.
	ReleaseAttestor                 HiveCIReleaseAttestorConfig `koanf:"release_attestor" yaml:"release_attestor"`
	AutoRegisterBuilds              bool                        `koanf:"auto_register_builds" secret:"false"`
	AllowManualArtifactRegistration bool                        `koanf:"allow_manual_artifact_registration" secret:"false"`
	// AllowLiveArtifactImport permits authorized operators to import an
	// already-running, observation-verified image as governed build/artifact
	// lineage. It exists so bridging live reality never requires direct
	// database mutation; CI-attested registration remains the norm.
	AllowLiveArtifactImport bool                         `koanf:"allow_live_artifact_import" secret:"false"`
	RetryInterval           time.Duration                `koanf:"retry_interval" secret:"false"`
	MaxRetries              int                          `koanf:"max_retries" secret:"false"`
	Policies                []HiveCIDispatchPolicyConfig `koanf:"policies" yaml:"policies"`
	DependencyGitea         HiveCIDependencyGiteaConfig  `koanf:"dependency_gitea" yaml:"dependency_gitea"`
	Initiator               HiveCIInitiatorConfig        `koanf:"initiator" yaml:"initiator"`
}

var hiveCIDependencyNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// DependencyGiteaEndpoint returns the dedicated dependency resolver endpoint,
// falling back to the existing private-mirror endpoint when it is configured.
func (c HiveCIConfig) DependencyGiteaEndpoint() (string, string) {
	baseURL := strings.TrimSpace(c.DependencyGitea.BaseURL)
	token := strings.TrimSpace(c.DependencyGitea.Token)
	if baseURL != "" || token != "" {
		return baseURL, token
	}
	return strings.TrimSpace(c.Initiator.GiteaBaseURL), strings.TrimSpace(c.Initiator.GiteaToken)
}

func (c *Config) validateHiveCIBuildDependencies() error {
	hasDependencies := false
	for _, policy := range c.HiveCI.Policies {
		if (policy.Enabled == nil || *policy.Enabled) && len(policy.BuildDependencies) > 0 {
			hasDependencies = true
			break
		}
	}
	if !hasDependencies {
		return nil
	}
	baseURL, token := c.HiveCI.DependencyGiteaEndpoint()
	if baseURL == "" || token == "" {
		return fmt.Errorf("config validation failed: hiveci dependency Gitea base_url and token are required when build_dependencies are configured")
	}
	baseOrigin, err := hiveCIDependencyOrigin(baseURL)
	if err != nil {
		return fmt.Errorf("config validation failed: hiveci dependency Gitea base_url must be a credential-free https URL")
	}
	seenServices := make(map[string]string)
	for policyIndex := range c.HiveCI.Policies {
		policy := &c.HiveCI.Policies[policyIndex]
		if policy.Enabled != nil && !*policy.Enabled {
			continue
		}
		serviceName := strings.TrimSpace(policy.ServiceName)
		if serviceName == "" {
			return fmt.Errorf("config validation failed: hiveci dependency policies require a service_name")
		}
		seenNames := make(map[string]struct{}, len(policy.BuildDependencies))
		canonical := make([]string, 0, len(policy.BuildDependencies))
		for dependencyIndex := range policy.BuildDependencies {
			dependency := &policy.BuildDependencies[dependencyIndex]
			dependency.Name = strings.TrimSpace(dependency.Name)
			dependency.CloneURL = strings.TrimSpace(dependency.CloneURL)
			if !hiveCIDependencyNamePattern.MatchString(dependency.Name) {
				return fmt.Errorf("config validation failed: hiveci policy %d build dependency %d has an invalid name", policyIndex, dependencyIndex)
			}
			if _, duplicate := seenNames[dependency.Name]; duplicate {
				return fmt.Errorf("config validation failed: hiveci policy %d has duplicate build dependency name %q", policyIndex, dependency.Name)
			}
			seenNames[dependency.Name] = struct{}{}
			origin, err := hiveCIDependencyCloneOrigin(dependency.CloneURL)
			if err != nil || origin != baseOrigin {
				return fmt.Errorf("config validation failed: hiveci policy %d build dependency %d clone_url must be a credential-free https URL on the configured fleet Gitea origin", policyIndex, dependencyIndex)
			}
			canonical = append(canonical, dependency.Name+"\x00"+dependency.CloneURL)
		}
		sort.Strings(canonical)
		signature := strings.Join(canonical, "\x01")
		if prior, duplicate := seenServices[serviceName]; duplicate && prior != signature {
			return fmt.Errorf("config validation failed: hiveci policies for one service must authorize the same build dependencies")
		}
		seenServices[serviceName] = signature
	}
	return nil
}

func hiveCIDependencyOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("invalid URL")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return "", fmt.Errorf("invalid URL")
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host), nil
}

func hiveCIDependencyCloneOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", fmt.Errorf("invalid URL")
	}
	if strings.ContainsAny(raw, "\r\n\t ") || strings.Contains(parsed.EscapedPath(), "%") {
		return "", fmt.Errorf("invalid URL")
	}
	path := strings.TrimSuffix(strings.TrimPrefix(parsed.Path, "/"), ".git")
	pathParts := strings.Split(path, "/")
	if len(pathParts) != 2 || pathParts[0] == "" || pathParts[1] == "" || pathParts[0] == "." || pathParts[0] == ".." || pathParts[1] == "." || pathParts[1] == ".." {
		return "", fmt.Errorf("invalid URL")
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host), nil
}

// CashuConfig holds Cashu ecash payment integration settings.
type CashuConfig struct {
	Enabled  bool   `koanf:"enabled" secret:"false"`
	MintURL  string `koanf:"mint_url" secret:"false"`
	WalletDB string `koanf:"wallet_db" secret:"false"` // path to wallet database
}

// QdrantConfig holds vector database settings.
type QdrantConfig struct {
	URL                       string        `koanf:"url" secret:"false"`
	Timeout                   time.Duration `koanf:"timeout" secret:"false"`
	APIKey                    string        `koanf:"api_key" secret:"true"`
	AuthHeaderName            string        `koanf:"auth_header_name" secret:"false"`
	AllowUnauthenticatedLocal bool          `koanf:"allow_unauthenticated_local" secret:"false"`
}

// TelemetryConfig holds observability / metrics settings.
type TelemetryConfig struct {
	Enabled      bool   `koanf:"enabled" secret:"false"`
	ServiceName  string `koanf:"service_name" secret:"false"`
	OTLPEndpoint string `koanf:"otlp_endpoint" secret:"false"` // OpenTelemetry collector endpoint
	OTLPProtocol string `koanf:"otlp_protocol" secret:"false"` // "grpc" (default) or "http"
}

// NotificationsConfig holds notification dispatcher settings.
type NotificationsConfig struct {
	Enabled    bool     `koanf:"enabled" secret:"false"`
	WebhookURL string   `koanf:"webhook_url" secret:"url"`
	NostrDM    bool     `koanf:"nostr_dm" secret:"false"` // send DMs to subscribed pubkeys
	Kinds      []string `koanf:"kinds" secret:"false"`    // event kinds to notify on (e.g. "deployment.completed")
}

func defaultWorkerPressureConfig() WorkerPressureConfig {
	return WorkerPressureConfig{
		MemoryWarningMinGB:  4,
		MemoryWarningRatio:  0.20,
		MemoryCriticalMinGB: 2,
		MemoryCriticalRatio: 0.10,
		DiskWarningMinGB:    40,
		DiskWarningRatio:    0.15,
		DiskCriticalMinGB:   20,
		DiskCriticalRatio:   0.08,
		VRAMWarningMinGB:    4,
		VRAMWarningRatio:    0.20,
		VRAMCriticalMinGB:   2,
		VRAMCriticalRatio:   0.10,
		ThermalWarningC:     85,
		ThermalCriticalC:    92,
		QueueWarningRatio:   0.80,
		QueueCriticalRatio:  1.0,
	}
}

// SupervisionConfig controls local managed-instance health checks and recovery.
type SupervisionConfig struct {
	Enabled            bool                        `koanf:"enabled" yaml:"enabled" secret:"false"`
	ObserveOnly        bool                        `koanf:"observe_only" yaml:"observe_only" secret:"false"`
	Interval           time.Duration               `koanf:"interval" yaml:"interval" secret:"false"`
	ObservationTimeout time.Duration               `koanf:"observation_timeout" yaml:"observation_timeout" secret:"false"`
	MemoryThreshold    float64                     `koanf:"memory_threshold" yaml:"memory_threshold" secret:"false"`
	Instances          []SupervisionInstanceConfig `koanf:"instances" yaml:"instances"`
}

// SupervisionInstanceConfig identifies one explicitly configured managed instance.
type SupervisionInstanceConfig struct {
	ServiceID          string        `koanf:"service_id" yaml:"service_id" secret:"false"`
	EnvironmentID      string        `koanf:"environment_id" yaml:"environment_id" secret:"false"`
	DeploymentUnitID   string        `koanf:"deployment_unit_id" yaml:"deployment_unit_id" secret:"false"`
	RuntimeTargetName  string        `koanf:"runtime_target_name" yaml:"runtime_target_name" secret:"false"`
	Host               string        `koanf:"host" yaml:"host" secret:"false"`
	SupervisorType     string        `koanf:"supervisor_type" yaml:"supervisor_type" secret:"false"`
	DesiredRunning     bool          `koanf:"desired_running" yaml:"desired_running" secret:"false"`
	DockerHost         string        `koanf:"docker_host" yaml:"docker_host" secret:"false"`
	ComposeDir         string        `koanf:"compose_dir" yaml:"compose_dir" secret:"false"`
	ProbeURL           string        `koanf:"probe_url" yaml:"probe_url" secret:"false"`
	ProbeTimeout       time.Duration `koanf:"probe_timeout" yaml:"probe_timeout" secret:"false"`
	RestartMaxAttempts int           `koanf:"restart_max_attempts" yaml:"restart_max_attempts" secret:"false"`
	RestartWindow      time.Duration `koanf:"restart_window" yaml:"restart_window" secret:"false"`
	BackoffBase        time.Duration `koanf:"backoff_base" yaml:"backoff_base" secret:"false"`
	BackoffCap         time.Duration `koanf:"backoff_cap" yaml:"backoff_cap" secret:"false"`
	WarningMinInterval time.Duration `koanf:"warning_min_interval" yaml:"warning_min_interval" secret:"false"`
}

// Defaults returns a Config with sensible default values.
func Defaults() *Config {
	return &Config{
		Mode: "full",
		Server: ServerConfig{
			Host:            "127.0.0.1",
			Port:            8080,
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    30 * time.Second,
			ShutdownTimeout: 15 * time.Second,
		},
		DB: DBConfig{
			Host:                "localhost",
			Port:                5432,
			User:                "bahia",
			Password:            "",
			Name:                "bahia",
			SSLMode:             "require",
			MaxOpenConns:        25,
			MaxIdleConns:        5,
			ConnMaxLifetime:     5 * time.Minute,
			StartupProbeTimeout: 2 * time.Second,
		},
		Harbor: HarborConfig{
			URL:      "https://harbor.example.com",
			Insecure: false,
			Enabled:  false,
		},
		Loom: LoomConfig{
			JobTimeout: 30 * time.Minute,
		},
		Nostr: NostrConfig{
			ContextVMRelays:            []string{},
			PublishEnabled:             true,
			PublishQuorum:              PublishQuorumDefault,
			ClosedRetryBudget:          ClosedRetryBudgetDefault,
			StaleRunAfter:              5 * time.Minute,
			RelayAuthUnavailablePolicy: RelayAuthUnavailableExcludeAndFail,
			RelayQuorum: RelayQuorumConfig{
				FullMinHealthy:      2,
				DegradedMinHealthy:  1,
				EmergencyMinHealthy: 1,
			},
			Sidecar: RelaySidecarConfig{
				Enabled:               false,
				ListenAddr:            "127.0.0.1:3334",
				PublicURL:             "ws://127.0.0.1:3334",
				BackendURL:            "ws://127.0.0.1:3334",
				DataDir:               "./data/relay-sidecar",
				MirrorExternal:        false,
				EventRetention:        0, // durable; see RelaySidecarConfig
				RequestRetention:      DefaultRelaySidecarRequestRetention,
				ServiceID:             "bahia-relay-sidecar",
				Scope:                 "prod",
				MaxQueryLimit:         2000,
				SubscriberQueueSize:   DefaultRelaySidecarSubscriberQueueSize,
				RequestRetentionKinds: DefaultRelaySidecarRequestRetentionKinds(),
				NegentropyMaxEvents:   DefaultRelaySidecarNegentropyMaxEvents,
				ReadAuthMode:          ReadAuthModeEnforce,
			},
			LocalStore: DefaultNostrLocalStoreConfig(),
		},
		Reconcile: ReconcileConfig{
			Interval: 60 * time.Second,
			Enabled:  true,
		},
		Supervision: SupervisionConfig{
			Enabled:            false,
			ObserveOnly:        true,
			Interval:           30 * time.Second,
			ObservationTimeout: 30 * time.Second,
			MemoryThreshold:    0.90,
			Instances:          []SupervisionInstanceConfig{},
		},
		Runtime: RuntimeConfig{
			Type:         "docker",
			DockerHost:   "unix:///var/run/docker.sock",
			KeepImages:   3,
			Environments: map[string]RuntimeTargetConfig{},
			Endpoints:    map[string]RuntimeEndpointConfig{},
		},
		LLM: LLMControlplaneConfig{
			Enabled:              false,
			RecoveryPollInterval: 30 * time.Second,
			StaleRunTimeout:      15 * time.Minute,
			ReconcileInterval:    60 * time.Second,
			Gateways:             map[string]LLMGatewayEndpointConfig{},
		},
		Assistant: AssistantConfig{
			Enabled:    false,
			LLMBaseURL: "https://api.openai.com",
			Agentic: AssistantAgenticConfig{
				Enabled:                    true,
				Provider:                   "openai_compatible",
				ToolMode:                   AssistantAgenticToolModeNative,
				BaseURL:                    "https://api.openai.com",
				MaxIterations:              12,
				MaxConsecutiveToolFailures: 3,
				RequestTimeout:             110 * time.Second,
			},
			Permissions: AssistantPermissionsConfig{
				Mode: domain.AssistantPermissionModeAudited,
			},
			MCP: AssistantMCPConfig{
				AsyncObservation: AssistantMCPAsyncObservationConfig{
					MaxWait:       30 * time.Minute,
					BackfillLimit: 50,
				},
			},
		},
		DNS: DNSConfig{
			Enabled:           false,
			DefaultTTL:        300,
			ReconcileInterval: 30 * time.Second,
			Zones:             []DNSZoneConfig{},
			Backends:          map[string]DNSBackendConfig{},
			Projection: DNSProjectionConfig{
				Services:         true,
				LLMRoutes:        true,
				MLEndpoints:      true,
				Workers:          true,
				EnvironmentZones: map[string]string{},
			},
		},
		FIPS: FIPSConfig{
			Enabled:              false,
			RelayURLs:            []string{},
			AppNamespace:         "fips-overlay-v1",
			AutoRegisterWorkers:  false,
			AllowedNpubs:         []string{},
			OverlayAddressPrefix: "fd00",
		},
		SoulFactory: SoulFactoryConfig{
			Enabled:              false,
			Relays:               []string{},
			AdditionalRelays:     []string{},
			NIP05Relays:          []string{},
			StartupTimeout:       15 * time.Second,
			LLMTimeout:           120 * time.Second,
			RuntimeResultTimeout: defaultSoulFactoryRuntimeResultTimeout,
			ReplyTimeout:         defaultSoulFactoryReplyTimeout,
		},
		Packages: PackageControlplaneConfig{
			Enabled:            false,
			AllowedSourceHosts: []string{},
			Backends:           map[string]PackageBackendConfig{},
		},
		Log: LogConfig{
			Level:  "info",
			Format: "json",
		},
		Auth: AuthConfig{
			Enabled: false,
		},
		Adoption: AdoptionConfig{
			Enabled:     false,
			ComposeRoot: "./data/managed",
		},
		DirectRuntime: DirectRuntimeConfig{
			Enabled: false,
		},
		CORS: CORSConfig{
			AllowedOrigins: []string{}, // secure default: no cross-origin requests
		},
		Blossom: BlossomConfig{
			Enabled:    false,
			Timeout:    30 * time.Second,
			MaxRetries: 3,
			RetryDelay: 1 * time.Second,
		},
		SBOM: SBOMConfig{
			Cdxgen: SBOMCdxgenConfig{
				Enabled:    false,
				BinaryPath: "cdxgen",
			},
		},
		OCI: OCIServerConfig{
			Enabled:                 false,
			SpoolDir:                "/tmp/bahia-oci-spool",
			UploadExpiry:            24 * time.Hour,
			AllowAnonymousPullCIDRs: []string{},
			ServiceAccounts:         []OCIServiceAccountConfig{},
		},
		HiveCI: HiveCIConfig{
			Enabled:                         false,
			AutoRegisterBuilds:              true,
			AllowManualArtifactRegistration: false,
			AllowLiveArtifactImport:         false,
			RetryInterval:                   30 * time.Second,
			MaxRetries:                      10,
		},
		Cashu: CashuConfig{
			Enabled: false,
		},
		Qdrant: QdrantConfig{
			Timeout: 30 * time.Second,
		},
		Telemetry: TelemetryConfig{
			Enabled:     false,
			ServiceName: "bahia",
		},
		WorkerPressure: defaultWorkerPressureConfig(),
		WorkerCleanup: WorkerCleanupConfig{
			Mode:             "recommend_only",
			Cooldown:         30 * time.Minute,
			TargetFreeGB:     40,
			RequiredSoftware: []string{"bash", "docker"},
		},
		Notifications: NotificationsConfig{
			Enabled: false,
		},
	}
}

// Load reads configuration from an optional YAML file and environment variables.
// Environment variables are prefixed with BAHIA_ and use _ as the section separator
// (e.g. BAHIA_DB_HOST → db.host). Double underscore (__) is accepted as an
// explicit nested separator and is required for nested runtime maps such as
// BAHIA_RUNTIME__DEFAULT__TYPE or
// BAHIA_RUNTIME__ENVIRONMENTS__production__COMPOSE_DIR.
func Load(configPath string) (*Config, error) {
	return load(configPath, true)
}

// LoadReadOnly validates the effective config without persisting mutable-policy
// environment seeds. It fails when those seeds would rewrite the YAML.
func LoadReadOnly(configPath string) (*Config, error) {
	return load(configPath, false)
}

func load(configPath string, persistBootstrap bool) (*Config, error) {
	k := koanf.New(".")
	cfg := Defaults()
	var protectedMutableEnv map[string]struct{}
	var err error
	if persistBootstrap {
		protectedMutableEnv, err = seedMutablePolicy(configPath)
	} else {
		protectedMutableEnv, err = inspectMutablePolicySeeds(configPath)
	}
	if err != nil {
		return nil, err
	}

	// Load from YAML file if provided.
	if configPath != "" {
		if err := k.Load(file.Provider(configPath), yaml.Parser()); err != nil {
			return nil, fmt.Errorf("loading config file %s: %w", configPath, err)
		}
	}

	// Load from environment variables with BAHIA_ prefix.
	// Convention: BAHIA_<SECTION>_<FIELD> maps to section.field in koanf.
	// All config sections are single words (server, db, harbor, etc.),
	// so only the first underscore separates section from field name.
	// Field names may contain underscores (e.g., read_timeout, max_open_conns).
	// Double-underscore (__) is also accepted as an explicit level separator.
	if err := k.Load(env.Provider("BAHIA_", ".", func(s string) string {
		if _, protected := protectedMutableEnv[s]; protected {
			return "bootstrap_ignored." + strings.ToLower(strings.TrimPrefix(s, "BAHIA_"))
		}
		key := strings.ToLower(strings.TrimPrefix(s, "BAHIA_"))
		// First, honour explicit double-underscore separators.
		key = strings.ReplaceAll(key, "__", ".")
		if strings.HasPrefix(key, "worker_pressure_") {
			return "worker_pressure." + strings.TrimPrefix(key, "worker_pressure_")
		}
		if strings.HasPrefix(key, "nostr_outbound_") {
			return "nostr.outbound." + strings.TrimPrefix(key, "nostr_outbound_")
		}
		if strings.HasPrefix(key, "nostr_signer_nip55l_") {
			return "nostr.signer.nip55l." + strings.TrimPrefix(key, "nostr_signer_nip55l_")
		}
		if strings.HasPrefix(key, "nostr_signer_") {
			return "nostr.signer." + strings.TrimPrefix(key, "nostr_signer_")
		}
		if strings.HasPrefix(key, "soul_factory_") {
			return "soul_factory." + strings.TrimPrefix(key, "soul_factory_")
		}
		if strings.HasPrefix(key, "secret_store_signet_") {
			return "secret_store.signet." + strings.TrimPrefix(key, "secret_store_signet_")
		}
		if strings.HasPrefix(key, "secret_store_") {
			return "secret_store." + strings.TrimPrefix(key, "secret_store_")
		}
		if strings.HasPrefix(key, "loom_canonical_projection_") {
			return "loom.canonical_projection." + strings.TrimPrefix(key, "loom_canonical_projection_")
		}
		if strings.HasPrefix(key, "sbom_cdxgen_") {
			return "sbom.cdxgen." + strings.TrimPrefix(key, "sbom_cdxgen_")
		}
		if strings.HasPrefix(key, "assistant_agentic_") {
			return "assistant.agentic." + strings.TrimPrefix(key, "assistant_agentic_")
		}
		if strings.HasPrefix(key, "assistant_permissions_") {
			return "assistant.permissions." + strings.TrimPrefix(key, "assistant_permissions_")
		}
		if strings.HasPrefix(key, "assistant_mcp_async_observation_") {
			return "assistant.mcp.async_observation." + strings.TrimPrefix(key, "assistant_mcp_async_observation_")
		}
		switch key {
		case "dev_mode":
			return "dev_mode"
		case "assistant_enabled", "assistant_llm_base_url", "assistant_llm_model", "assistant_llm_api_key", "assistant_llm_streaming", "assistant_default_workflow":
			return key
		}
		// If no explicit separator was found, split on the first underscore.
		if !strings.Contains(key, ".") {
			if i := strings.Index(key, "_"); i >= 0 {
				key = key[:i] + "." + key[i+1:]
			}
		}
		return key
	}), nil); err != nil {
		return nil, fmt.Errorf("loading environment config: %w", err)
	}

	if err := rejectRemovedAuthKeys(k); err != nil {
		return nil, err
	}
	if err := rejectRemovedEncryptedRequestKeys(k); err != nil {
		return nil, err
	}
	if err := rejectRemovedAssistantWrappedKeys(k); err != nil {
		return nil, err
	}
	if err := rejectUnknownInternalRoutingKeys(k); err != nil {
		return nil, err
	}
	if err := rejectUnknownRouteCanaryOverrideKeys(k); err != nil {
		return nil, err
	}
	if k.Exists("llm.allow_operational_rest") {
		return nil, fmt.Errorf("config validation failed: llm.allow_operational_rest was removed with operational REST; use signed intents for mutations and relay subscriptions for reads")
	}
	if err := rejectHiveCIDispatchPolicySeedFields(k); err != nil {
		return nil, err
	}
	if err := k.Unmarshal("", cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling config: %w", err)
	}
	for ref, backend := range cfg.DNS.Backends {
		backend.agentEncryptedConfigured = k.Exists("dns.backends." + ref + ".agent_encrypted")
		cfg.DNS.Backends[ref] = backend
	}
	applyAssistantFlatCompat(k, cfg)
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func rejectHiveCIDispatchPolicySeedFields(k *koanf.Koanf) error {
	hiveci, _ := k.Raw()["hiveci"].(map[string]any)
	policies, _ := hiveci["policies"].([]any)
	allowed := map[string]bool{
		"repo_coordinate": true, "workflow_path": true, "service_name": true,
		"enabled": true, "build_dependencies": true,
	}
	for _, key := range k.Keys() {
		parts := strings.Split(key, ".")
		if len(parts) >= 4 && parts[0] == "hiveci" && parts[1] == "policies" && !allowed[parts[3]] {
			return fmt.Errorf("config validation failed: hiveci.policies[%s].%s is not a build-dispatch field; configure canonical pipeline policy content with operator-signed hiveci-policy intents", parts[2], parts[3])
		}
	}
	for i, item := range policies {
		policy, _ := item.(map[string]any)
		fields := make([]string, 0, len(policy))
		for field := range policy {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		for _, field := range fields {
			if !allowed[field] {
				return fmt.Errorf("config validation failed: hiveci.policies[%d].%s is not a build-dispatch field; configure canonical pipeline policy content with operator-signed hiveci-policy intents", i, field)
			}
		}
	}
	return nil
}

func rejectUnknownInternalRoutingKeys(k *koanf.Koanf) error {
	known := map[string]struct{}{
		"enabled": {}, "provider": {}, "include_dir": {}, "file_prefix": {},
		"test_command": {}, "reload_command": {}, "command_env": {},
		"cert_file": {}, "key_file": {}, "zones": {},
	}
	for _, key := range k.Keys() {
		if !strings.HasPrefix(key, "internal_routing.") {
			continue
		}
		field := strings.TrimPrefix(key, "internal_routing.")
		if _, ok := known[field]; ok {
			continue
		}
		hint := "enabled"
		if field == "check_command" {
			hint = "test_command"
		} else {
			bestDistance := -1
			for candidate := range known {
				distance := strutil.LevenshteinDistance(field, candidate)
				if bestDistance == -1 || distance < bestDistance || distance == bestDistance && candidate < hint {
					bestDistance = distance
					hint = candidate
				}
			}
		}
		return fmt.Errorf("unknown internal_routing key %q (did you mean %q?)", field, hint)
	}
	return nil
}

func applyAssistantFlatCompat(k *koanf.Koanf, cfg *Config) {
	if k.Exists("assistant_enabled") {
		cfg.Assistant.Enabled = k.Bool("assistant_enabled")
	}
	if k.Exists("assistant_llm_base_url") {
		cfg.Assistant.LLMBaseURL = k.String("assistant_llm_base_url")
	}
	if k.Exists("assistant_llm_model") {
		cfg.Assistant.LLMModel = k.String("assistant_llm_model")
	}
	if k.Exists("assistant_llm_api_key") {
		cfg.Assistant.LLMAPIKey = k.String("assistant_llm_api_key")
	}
	if k.Exists("assistant_llm_streaming") {
		cfg.Assistant.LLMStreaming = k.Bool("assistant_llm_streaming")
	}
	if k.Exists("assistant_default_workflow") {
		cfg.Assistant.DefaultWorkflow = k.String("assistant_default_workflow")
	}
}

// Assistant workflow names accepted by assistant.default_workflow.
const (
	AssistantWorkflowBatch     = "batch"
	AssistantWorkflowIterative = "iterative"
)

// BatchWorkflowAvailable reports whether the batch proposer can be built: it
// needs assistant.llm_model. The iterative proposer needs no such check here:
// validation requires agentic.model, which falls back to llm_model.
func (a AssistantConfig) BatchWorkflowAvailable() bool {
	return strings.TrimSpace(a.LLMModel) != ""
}

// AvailableWorkflows lists the workflows this deployment can start new turns
// in. Iterative is always constructed when the assistant is enabled; batch only
// when BatchWorkflowAvailable. The list is empty when the assistant is off.
func (a AssistantConfig) AvailableWorkflows() []string {
	if !a.Enabled {
		return []string{}
	}
	if a.BatchWorkflowAvailable() {
		return []string{AssistantWorkflowBatch, AssistantWorkflowIterative}
	}
	return []string{AssistantWorkflowIterative}
}

// ResolvedDefaultWorkflow returns the configured default workflow, mapping the
// deprecated agentic.enabled flag when default_workflow is unset.
func (a AssistantConfig) ResolvedDefaultWorkflow() string {
	if workflow := strings.ToLower(strings.TrimSpace(a.DefaultWorkflow)); workflow != "" {
		return workflow
	}
	if a.Agentic.Enabled {
		return AssistantWorkflowIterative
	}
	return AssistantWorkflowBatch
}

func rejectRemovedAuthKeys(k *koanf.Koanf) error {
	for _, key := range []string{"auth.jwt_secret", "auth.nip98_enabled"} {
		if k.Exists(key) {
			return fmt.Errorf("config validation failed: %s has been removed; auth.enabled=true now requires NIP-98-only HTTP auth", key)
		}
	}
	return nil
}

func rejectRemovedEncryptedRequestKeys(k *koanf.Koanf) error {
	removed := []struct {
		key      string
		guidance string
	}{
		{"nostr.private_relays", "use nostr.relays"},
		{"nostr.private_browser_relays", "use nostr.browser_relays"},
		{"nostr.encrypted_request_relays", "encrypted request/result traffic now uses the standard Bahia relay set; use nostr.relays"},
		{"nostr.browser_encrypted_request_relays", "encrypted browser traffic now uses the standard Bahia browser relay set; use nostr.browser_relays"},
		{"features.private_nostr_transport", "use the encrypted_nostr_requests discovery feature; configure nostr.private_key and Bahia browser relay discovery to enable it"},
	}
	for _, item := range removed {
		if k.Exists(item.key) {
			return fmt.Errorf("config validation failed: %s has been removed; %s", item.key, item.guidance)
		}
	}
	return nil
}

// rejectRemovedAssistantWrappedKeys refuses the service-key-wrapped
// transcript key manifest, so a stale deployment cannot believe it still
// selects a transcript key source.
func rejectRemovedAssistantWrappedKeys(k *koanf.Koanf) error {
	// k.Keys lists leaves only; an empty or null block is a key of the raw
	// assistant map.
	assistant, _ := k.Raw()["assistant"].(map[string]any)
	if _, present := assistant["wrapped_keys"]; present {
		return fmt.Errorf("config validation failed: assistant.wrapped_keys has been removed; the transcript key is a Signet system key (secret_store.system_keys.assistant_transcript)")
	}
	return nil
}

func (c *Config) validate() error {
	if c.DB.StartupProbeTimeout < 0 || c.DB.StartupProbeTimeout > 5*time.Second {
		return fmt.Errorf("config validation failed: db.startup_probe_timeout must be between 0 and 5s")
	}
	if err := c.Virtualization.Validate(); err != nil {
		return err
	}
	if err := c.validateSupervision(); err != nil {
		return err
	}
	if err := c.SecretStore.validate(); err != nil {
		return err
	}
	mode := strings.ToLower(strings.TrimSpace(c.Mode))
	switch mode {
	case "full", "degraded", "emergency":
		c.Mode = mode
	default:
		return fmt.Errorf("config validation failed: mode must be one of full, degraded, emergency")
	}
	if err := c.validateProductionSecurity(); err != nil {
		return err
	}

	c.Adoption.ComposeRoot = strings.TrimSpace(c.Adoption.ComposeRoot)
	if c.Adoption.Enabled {
		if c.Adoption.ComposeRoot == "" {
			return fmt.Errorf("config validation failed: adoption.compose_root must not be empty when adoption.enabled=true")
		}
		if !c.Auth.Enabled {
			return fmt.Errorf("config validation failed: auth.enabled=true is required when adoption.enabled=true")
		}
		if err := validateSignerFirstOperatorAllowlist("adoption", &c.Adoption.OperatorAccessConfig); err != nil {
			return err
		}
	}
	for name, endpoint := range c.Runtime.Endpoints {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("config validation failed: runtime endpoint names must not be empty")
		}
		if strings.TrimSpace(endpoint.DockerHost) == "" {
			return fmt.Errorf("config validation failed: runtime endpoint %q requires docker_host", name)
		}
		if (strings.TrimSpace(endpoint.ClientCertFile) == "") != (strings.TrimSpace(endpoint.ClientKeyFile) == "") {
			return fmt.Errorf("config validation failed: runtime endpoint %q requires both client_cert_file and client_key_file", name)
		}
	}
	if err := c.validateRuntimeEndpointRefs(); err != nil {
		return err
	}
	if c.DirectRuntime.Enabled {
		if !c.Auth.Enabled {
			return fmt.Errorf("config validation failed: auth.enabled=true is required when direct_runtime_actions.enabled=true")
		}
		if err := validateSignerFirstOperatorAllowlist("direct_runtime_actions", &c.DirectRuntime.OperatorAccessConfig); err != nil {
			return err
		}
	}
	if c.OCI.Enabled {
		if strings.TrimSpace(c.OCI.PublicHost) == "" {
			return fmt.Errorf("config validation failed: oci.public_host is required when oci.enabled=true")
		}
		if strings.TrimSpace(c.OCI.SpoolDir) == "" {
			return fmt.Errorf("config validation failed: oci.spool_dir is required when oci.enabled=true")
		}
		if c.OCI.UploadExpiry <= 0 {
			return fmt.Errorf("config validation failed: oci.upload_expiry must be > 0 when oci.enabled=true")
		}
	}
	if c.HiveCI.Enabled {
		trustedCI, err := normalizePubkeyList(c.HiveCI.TrustedCIPubkeys)
		if err != nil {
			return fmt.Errorf("config validation failed: hiveci.trusted_ci_pubkeys: %w", err)
		}
		c.HiveCI.TrustedCIPubkeys = trustedCI
		trustedWorkers, err := normalizePubkeyList(c.HiveCI.TrustedLoomWorkerPubkeys)
		if err != nil {
			return fmt.Errorf("config validation failed: hiveci.trusted_loom_worker_pubkeys: %w", err)
		}
		c.HiveCI.TrustedLoomWorkerPubkeys = trustedWorkers
		trustedAttestors, err := normalizePubkeyList(c.HiveCI.TrustedReleaseAttestors)
		if err != nil {
			return fmt.Errorf("config validation failed: hiveci.trusted_release_attestors: %w", err)
		}
		c.HiveCI.TrustedReleaseAttestors = trustedAttestors
		attestor := &c.HiveCI.ReleaseAttestor
		attestor.SignetBunkerURI = strings.TrimSpace(attestor.SignetBunkerURI)
		attestor.SignetClientSecretKey = strings.TrimSpace(attestor.SignetClientSecretKey)
		if attestor.SignetConnectTimeout == 0 {
			attestor.SignetConnectTimeout = 15 * time.Second
		}
		if attestor.Enabled {
			if len(trustedAttestors) == 0 {
				return fmt.Errorf("config validation failed: hiveci.release_attestor.enabled requires the attestor's public key in hiveci.trusted_release_attestors")
			}
			for _, credential := range []struct {
				name      string
				text, ref *string
			}{
				{"signet_bunker_uri", &attestor.SignetBunkerURI, &attestor.SignetBunkerURIRef},
				{"signet_client_secret_key", &attestor.SignetClientSecretKey, &attestor.SignetClientSecretKeyRef},
			} {
				*credential.ref = strings.TrimSpace(*credential.ref)
				if *credential.ref == "" {
					continue
				}
				if *credential.text != "" {
					return fmt.Errorf("config validation failed: set only one of hiveci.release_attestor.%s and hiveci.release_attestor.%s_ref", credential.name, credential.name)
				}
				secretID, err := uuid.Parse(*credential.ref)
				if err != nil || secretID == uuid.Nil {
					return fmt.Errorf("config validation failed: hiveci.release_attestor.%s_ref must be a non-zero secret UUID", credential.name)
				}
				*credential.ref = secretID.String()
			}
			if attestor.SignetBunkerURI == "" && attestor.SignetBunkerURIRef == "" && !c.DevMode {
				return fmt.Errorf("config validation failed: hiveci.release_attestor.signet_bunker_uri or signet_bunker_uri_ref is required when hiveci.release_attestor.enabled=true outside dev_mode")
			}
			if attestor.SignetConnectTimeout <= 0 {
				return fmt.Errorf("config validation failed: hiveci.release_attestor.signet_connect_timeout must be > 0 when enabled")
			}
		}
		if len(c.HiveCI.TrustedCIPubkeys) == 0 {
			return fmt.Errorf("config validation failed: hiveci.trusted_ci_pubkeys is required when hiveci.enabled=true")
		}
	}
	if c.HiveCI.Enabled || c.HiveCI.Initiator.Enabled {
		if err := c.validateHiveCIBuildDependencies(); err != nil {
			return err
		}
	}
	if c.HiveCI.RetryInterval <= 0 {
		return fmt.Errorf("config validation failed: hiveci.retry_interval must be > 0")
	}
	if c.HiveCI.MaxRetries <= 0 {
		return fmt.Errorf("config validation failed: hiveci.max_retries must be > 0")
	}
	if c.HiveCI.Initiator.Enabled {
		if strings.TrimSpace(c.HiveCI.Initiator.GiteaBaseURL) == "" {
			return fmt.Errorf("config validation failed: hiveci.initiator.gitea_base_url is required when hiveci.initiator.enabled=true")
		}
		if strings.TrimSpace(c.HiveCI.Initiator.GiteaToken) == "" {
			return fmt.Errorf("config validation failed: hiveci.initiator.gitea_token is required when hiveci.initiator.enabled=true")
		}
		if strings.TrimSpace(c.HiveCI.Initiator.MirrorOwner) == "" {
			return fmt.Errorf("config validation failed: hiveci.initiator.mirror_owner is required when hiveci.initiator.enabled=true")
		}
		if strings.TrimSpace(c.HiveCI.Initiator.WorkflowPath) == "" {
			return fmt.Errorf("config validation failed: hiveci.initiator.workflow_path is required when hiveci.initiator.enabled=true")
		}
		provider := strings.ToLower(strings.TrimSpace(c.HiveCI.Initiator.SourceProvider))
		switch provider {
		case "github":
			if strings.TrimSpace(c.HiveCI.Initiator.SourceAuthUsername) != "" {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_auth_username is only valid when source_provider=gitea")
			}
		case "gitea":
			if strings.TrimSpace(c.HiveCI.Initiator.SourceCloneURL) == "" {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_clone_url is required when source_provider=gitea")
			}
			if strings.TrimSpace(c.HiveCI.Initiator.SourceAuthUsername) == "" {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_auth_username is required when source_provider=gitea")
			}
		default:
			return fmt.Errorf("config validation failed: hiveci.initiator.source_provider must be explicitly set to github or gitea")
		}
		c.HiveCI.Initiator.SourceProvider = provider
		if cloneURL := strings.TrimSpace(c.HiveCI.Initiator.SourceCloneURL); cloneURL != "" {
			parsed, err := url.Parse(cloneURL)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_clone_url must be an absolute https URL")
			}
			if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_clone_url must not contain credentials, query parameters, or fragments")
			}
			if provider == "github" && (!strings.EqualFold(parsed.Hostname(), "github.com") || parsed.Port() != "") {
				return fmt.Errorf("config validation failed: hiveci.initiator.source_clone_url must use github.com when source_provider=github")
			}
		}
		mirrorReadUsername := strings.TrimSpace(c.HiveCI.Initiator.MirrorReadUsername)
		if mirrorReadUsername == "" || strings.ContainsAny(mirrorReadUsername, "\x00\r\n") {
			return fmt.Errorf("config validation failed: hiveci.initiator.mirror_read_username is required and must not contain control characters when hiveci.initiator.enabled=true")
		}
		mirrorReadCredentialRef := strings.TrimSpace(c.HiveCI.Initiator.MirrorReadCredentialRef)
		mirrorReadSecretID, err := uuid.Parse(mirrorReadCredentialRef)
		if err != nil || mirrorReadSecretID == uuid.Nil {
			return fmt.Errorf("config validation failed: hiveci.initiator.mirror_read_credential_ref must be a non-zero secret UUID")
		}
		c.HiveCI.Initiator.MirrorReadUsername = mirrorReadUsername
		c.HiveCI.Initiator.MirrorReadCredentialRef = mirrorReadSecretID.String()
		if strings.TrimSpace(c.HiveCI.Initiator.RepoAnnouncementAddr) == "" {
			return fmt.Errorf("config validation failed: hiveci.initiator.repo_announcement_addr is required when hiveci.initiator.enabled=true")
		}
		if !validNIP34RepositoryAddress(c.HiveCI.Initiator.RepoAnnouncementAddr) {
			return fmt.Errorf("config validation failed: hiveci.initiator.repo_announcement_addr must be 30617:<64-hex-pubkey>:<repo-id>")
		}
	}
	if c.Cashu.Enabled {
		return fmt.Errorf("config validation failed: cashu.enabled=true is unsupported because mint-backed token flows are not implemented; disable cashu.enabled")
	}
	if err := c.validateLoom(); err != nil {
		return err
	}
	if err := c.validateQdrant(); err != nil {
		return err
	}
	if err := c.validateLLM(); err != nil {
		return err
	}
	if err := c.validateAssistant(); err != nil {
		return err
	}
	if err := c.validatePackages(); err != nil {
		return err
	}
	if err := c.validateDNS(); err != nil {
		return err
	}
	if err := c.validateEdgeRouting(); err != nil {
		return err
	}
	if err := c.validateRouteCanaries(); err != nil {
		return err
	}
	if err := c.validateInternalRouting(); err != nil {
		return err
	}
	if err := c.validateFIPS(); err != nil {
		return err
	}
	if err := c.validateSoulFactory(); err != nil {
		return err
	}
	if err := c.validateWorkerPressure(); err != nil {
		return err
	}
	if err := c.validateRelaySidecar(); err != nil {
		return err
	}
	if err := c.validateRelayAdministration(); err != nil {
		return err
	}
	if err := c.Nostr.validateServiceSigner(); err != nil {
		return err
	}
	if err := c.ConfigFabric.validate(); err != nil {
		return err
	}
	c.normalizeNostrRelays()
	if err := c.validateDMRelayLists(); err != nil {
		return err
	}
	if err := c.validateNostrRelayPolicy(); err != nil {
		return err
	}
	if err := c.validateNostrLocalStore(); err != nil {
		return err
	}
	if c.Nostr.ClosedRetryBudget < 0 || c.Nostr.ClosedRetryBudget > ClosedRetryBudgetMax {
		return fmt.Errorf("config validation failed: nostr.closed_retry_budget must be between 0 (default) and %d", ClosedRetryBudgetMax)
	}
	if err := c.Nostr.Outbound.validate(); err != nil {
		return err
	}

	nostrAuthorized, err := normalizePubkeyList(c.Nostr.AuthorizedPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: nostr.authorized_pubkeys: %w", err)
	}
	c.Nostr.AuthorizedPubkeys = nostrAuthorized

	trustedRelayMonitors, err := normalizePubkeyList(c.Nostr.TrustedRelayMonitorPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: nostr.trusted_relay_monitor_pubkeys: %w", err)
	}
	c.Nostr.TrustedRelayMonitorPubkeys = trustedRelayMonitors

	bootstrapOwners, err := normalizePubkeyList(c.Auth.BootstrapOwnerPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: auth.bootstrap_owner_pubkeys: %w", err)
	}
	c.Auth.BootstrapOwnerPubkeys = bootstrapOwners

	return nil
}

func validNIP34RepositoryAddress(raw string) bool {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 3)
	if len(parts) != 3 || parts[0] != "30617" || strings.TrimSpace(parts[2]) == "" || strings.ContainsAny(parts[2], "\x00\r\n\t") {
		return false
	}
	pubkey, err := hex.DecodeString(parts[1])
	return err == nil && len(pubkey) == 32
}

const bundledOCIServiceAccountHash = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"

// validate rejects negative outbound admission budgets. Zero values are not
// an error: they keep the controller's bounded defaults, and there is no
// value that disables admission.
func (c NostrOutboundConfig) validate() error {
	lanes := map[string]NostrOutboundLaneConfig{
		"aggregate":           c.Aggregate,
		"lanes.priority":      c.Lanes.Priority,
		"lanes.state":         c.Lanes.State,
		"lanes.general":       c.Lanes.General,
		"lanes.bulk":          c.Lanes.Bulk,
		"lanes.signer":        c.Lanes.Signer,
		"relay_wire":          c.RelayWire,
		"relay_wire_priority": c.RelayWirePriority,
	}
	for name, lane := range lanes {
		if lane.RatePerMinute < 0 || lane.Burst < 0 {
			return fmt.Errorf("config validation failed: nostr.outbound.%s rate_per_minute and burst must be >= 0 (0 keeps the bounded default)", name)
		}
	}
	if c.BreakerMin < 0 || c.BreakerMax < 0 {
		return fmt.Errorf("config validation failed: nostr.outbound.breaker_min and breaker_max must be >= 0")
	}
	if c.DuplicateTTL < 0 || c.DuplicateLimit < 0 {
		return fmt.Errorf("config validation failed: nostr.outbound.duplicate_ttl and duplicate_limit must be >= 0")
	}
	return nil
}

func (c *Config) validateSupervision() error {
	if !c.Supervision.Enabled {
		return nil
	}
	if c.Supervision.Interval <= 0 {
		return fmt.Errorf("config validation failed: supervision.interval must be > 0")
	}
	if c.Supervision.ObservationTimeout <= 0 {
		return fmt.Errorf("config validation failed: supervision.observation_timeout must be > 0")
	}
	if c.Supervision.MemoryThreshold <= 0 || c.Supervision.MemoryThreshold > 1 {
		return fmt.Errorf("config validation failed: supervision.memory_threshold must be > 0 and <= 1")
	}
	for i := range c.Supervision.Instances {
		spec := &c.Supervision.Instances[i]
		if _, err := uuid.Parse(strings.TrimSpace(spec.ServiceID)); err != nil {
			return fmt.Errorf("config validation failed: supervision.instances[%d].service_id must be a UUID", i)
		}
		if _, err := uuid.Parse(strings.TrimSpace(spec.EnvironmentID)); err != nil {
			return fmt.Errorf("config validation failed: supervision.instances[%d].environment_id must be a UUID", i)
		}
		if _, err := uuid.Parse(strings.TrimSpace(spec.DeploymentUnitID)); err != nil {
			return fmt.Errorf("config validation failed: supervision.instances[%d].deployment_unit_id must be a UUID", i)
		}
		if strings.TrimSpace(spec.RuntimeTargetName) == "" {
			return fmt.Errorf("config validation failed: supervision.instances[%d].runtime_target_name is required", i)
		}
		switch domain.InstanceSupervisorType(strings.TrimSpace(spec.SupervisorType)) {
		case domain.InstanceSupervisorDocker, domain.InstanceSupervisorCompose, domain.InstanceSupervisorSystemd, domain.InstanceSupervisorUserSystemd:
		default:
			return fmt.Errorf("config validation failed: supervision.instances[%d].supervisor_type is invalid", i)
		}
		if spec.RestartMaxAttempts <= 0 || spec.RestartMaxAttempts > 500 || spec.RestartWindow <= 0 || spec.BackoffBase <= 0 || spec.BackoffCap < spec.BackoffBase {
			return fmt.Errorf("config validation failed: supervision.instances[%d] recovery budget/backoff is invalid", i)
		}
		if spec.ProbeURL != "" && spec.ProbeTimeout <= 0 {
			return fmt.Errorf("config validation failed: supervision.instances[%d].probe_timeout must be > 0", i)
		}
	}
	return nil
}

func (c *Config) validateProductionSecurity() error {
	c.Server.Host = strings.TrimSpace(c.Server.Host)
	c.DB.SSLMode = strings.ToLower(strings.TrimSpace(c.DB.SSLMode))
	for i, account := range c.OCI.ServiceAccounts {
		if strings.TrimSpace(account.PasswordHash) == bundledOCIServiceAccountHash {
			return fmt.Errorf("config validation failed: oci.service_accounts[%d] uses the bundled password hash; configure an operator-generated credential", i)
		}
	}
	if c.DevMode {
		return nil
	}
	if isWildcardHost(c.Server.Host) {
		return fmt.Errorf("config validation failed: server.host must not be a wildcard outside dev_mode; configure an explicit interface address")
	}
	if !isLoopbackHost(c.Server.Host) && !c.Auth.Enabled {
		return fmt.Errorf("config validation failed: auth.enabled=true is required for a non-loopback server.host outside dev_mode")
	}
	if strings.TrimSpace(c.DB.Password) == "bahia" {
		return fmt.Errorf("config validation failed: db.password must not use the bundled default outside dev_mode")
	}
	switch c.DB.SSLMode {
	case "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("config validation failed: db.sslmode must require TLS outside dev_mode (require, verify-ca, or verify-full)")
	}
	return nil
}

func (c *Config) validateLoom() error {
	projection := &c.Loom.CanonicalProjection
	projection.SignetBunkerURI = strings.TrimSpace(projection.SignetBunkerURI)
	projection.SignetClientSecretKey = strings.TrimSpace(projection.SignetClientSecretKey)
	projection.RawPrivateKey = strings.TrimSpace(projection.RawPrivateKey)
	if projection.SignetConnectTimeout == 0 {
		projection.SignetConnectTimeout = 15 * time.Second
	}

	authorized, err := normalizePubkeyList(c.Loom.AuthorizedPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: loom.authorized_pubkeys: %w", err)
	}
	c.Loom.AuthorizedPubkeys = authorized

	if projection.AllowRawKeyDev {
		return fmt.Errorf("config validation failed: loom.canonical_projection.allow_raw_key_dev is unavailable in validated runtime configuration; use Signet/NIP-46 projection signing")
	}
	if projection.RawPrivateKey != "" {
		return fmt.Errorf("config validation failed: loom.canonical_projection.raw_private_key is unavailable in validated runtime configuration; use Signet/NIP-46 projection signing")
	}
	if !projection.Enabled {
		return nil
	}
	if projection.SignetBunkerURI == "" && !c.DevMode {
		return fmt.Errorf("config validation failed: loom.canonical_projection.signet_bunker_uri is required when loom.canonical_projection.enabled=true outside dev_mode")
	}
	if projection.SignetConnectTimeout <= 0 {
		return fmt.Errorf("config validation failed: loom.canonical_projection.signet_connect_timeout must be > 0 when enabled")
	}
	return nil
}

func (c *Config) validateQdrant() error {
	c.Qdrant.URL = strings.TrimRight(strings.TrimSpace(c.Qdrant.URL), "/")
	c.Qdrant.APIKey = strings.TrimSpace(c.Qdrant.APIKey)
	c.Qdrant.AuthHeaderName = strings.TrimSpace(c.Qdrant.AuthHeaderName)
	if c.Qdrant.URL == "" {
		return nil
	}
	parsed, err := url.Parse(c.Qdrant.URL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("config validation failed: qdrant.url must be a valid URL")
	}
	if c.Qdrant.Timeout < 0 {
		return fmt.Errorf("config validation failed: qdrant.timeout must not be negative")
	}
	if c.Qdrant.APIKey == "" && !c.Qdrant.AllowUnauthenticatedLocal {
		return fmt.Errorf("config validation failed: qdrant.api_key is required when qdrant.url is configured unless qdrant.allow_unauthenticated_local=true")
	}
	if c.Qdrant.APIKey == "" && c.Qdrant.AllowUnauthenticatedLocal && !isLocalQdrantURL(parsed) {
		return fmt.Errorf("config validation failed: qdrant.allow_unauthenticated_local=true is only allowed for localhost or loopback qdrant.url")
	}
	return nil
}

func isLocalQdrantURL(parsed *url.URL) bool {
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (c *Config) normalizeNostrRelays() {
	c.Nostr.Relays = normalizeRelayList(c.Nostr.Relays)
	c.Nostr.ServiceRelays = normalizeRelayList(c.Nostr.ServiceRelays)
	if len(c.Nostr.ServiceRelays) == 0 {
		c.Nostr.ServiceRelays = cloneStrings(c.Nostr.Relays)
	} else {
		c.Nostr.Relays = cloneStrings(c.Nostr.ServiceRelays)
	}
	c.Nostr.BrowserRelays = normalizeRelayList(c.Nostr.BrowserRelays)
	c.Nostr.ContextVMRelays = normalizeRelayList(c.Nostr.ContextVMRelays)
	if pubkeys, err := normalizePubkeyList(c.Nostr.TrustedRelayMonitorPubkeys); err == nil {
		c.Nostr.TrustedRelayMonitorPubkeys = pubkeys
	}
	for i := range c.Nostr.DMRelayLists {
		c.Nostr.DMRelayLists[i].Feature = strings.ToLower(strings.TrimSpace(c.Nostr.DMRelayLists[i].Feature))
		c.Nostr.DMRelayLists[i].Identity = strings.ToLower(strings.TrimSpace(c.Nostr.DMRelayLists[i].Identity))
		c.Nostr.DMRelayLists[i].Relays = normalizeRelayList(c.Nostr.DMRelayLists[i].Relays)
	}
	c.Nostr.ControlledRelays = normalizeRelayList(c.Nostr.ControlledRelays)
	c.Nostr.AllowedPublicRelays = normalizeRelayList(c.Nostr.AllowedPublicRelays)
	c.Nostr.PrivateRelays = cloneStrings(c.Nostr.ServiceRelays)
	c.Nostr.PrivateBrowserRelays = cloneStrings(c.Nostr.BrowserRelays)
	c.Nostr.RelayAuthUnavailablePolicy = strings.ToLower(strings.TrimSpace(c.Nostr.RelayAuthUnavailablePolicy))
	if c.Nostr.RelayAuthUnavailablePolicy == "" {
		c.Nostr.RelayAuthUnavailablePolicy = RelayAuthUnavailableExcludeAndFail
	}
}

func (c NostrConfig) ServiceRelayPolicyRelays() []string {
	if len(c.ServiceRelays) > 0 {
		return cloneStrings(c.ServiceRelays)
	}
	return cloneStrings(c.Relays)
}

// ServiceWriteRelays is the relay set the daemon's service publisher writes
// to and counts nostr.publish_quorum against, for the given service relay
// policy. With the sidecar enabled the sidecar is always a write relay,
// addressed by its backend URL; its public URL in the policy names the same
// relay and is not counted twice. With mirror_external the sidecar is the
// only write relay.
func (c NostrConfig) ServiceWriteRelays(serviceRelays []string) []string {
	var relays []string
	if c.Sidecar.Enabled {
		sidecar := relayguard.Normalize(c.Sidecar.BackendURL)
		relays = appendUniqueRelayURL(relays, sidecar)
		if c.Sidecar.MirrorExternal {
			return relays
		}
		public := relayguard.Normalize(c.Sidecar.PublicURL)
		for _, relay := range serviceRelays {
			if normalized := relayguard.Normalize(relay); normalized != public {
				relays = appendUniqueRelayURL(relays, normalized)
			}
		}
		return relays
	}
	for _, relay := range serviceRelays {
		relays = appendUniqueRelayURL(relays, relayguard.Normalize(relay))
	}
	return relays
}

// MirrorExternalRelays is the sidecar's external replication set. Every
// destination must be explicitly controlled; the sidecar's own public and
// backend URLs are excluded so it can never publish back to itself.
func (c NostrConfig) MirrorExternalRelays() ([]string, error) {
	return c.mirrorExternalRelaysFrom(c.ServiceRelayPolicyRelays())
}

func (c NostrConfig) mirrorExternalRelaysFrom(serviceRelays []string) ([]string, error) {
	if !c.Sidecar.Enabled {
		return nil, fmt.Errorf("nostr.sidecar.mirror_external requires nostr.sidecar.enabled")
	}
	self := make(map[string]struct{}, 2)
	for _, relay := range c.sidecarRelayURLs() {
		self[relay] = struct{}{}
	}
	controlled := make(map[string]struct{}, len(c.ControlledRelays))
	for _, relay := range c.ControlledRelays {
		url := relayguard.Normalize(relay)
		if relayguard.IsWellKnownPublic(url) {
			return nil, fmt.Errorf("nostr.controlled_relays lists public relay %s", url)
		}
		controlled[url] = struct{}{}
	}
	var targets []string
	for _, relay := range serviceRelays {
		url := relayguard.Normalize(relay)
		if _, local := self[url]; local || url == "" {
			continue
		}
		if relayguard.IsWellKnownPublic(url) {
			return nil, fmt.Errorf("nostr.sidecar.mirror_external refuses public service relay %s", url)
		}
		if _, allowed := controlled[url]; !allowed {
			return nil, fmt.Errorf("nostr.sidecar.mirror_external target %s is not in nostr.controlled_relays", url)
		}
		targets = appendUniqueRelayURL(targets, url)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("nostr.sidecar.mirror_external requires at least one external nostr.service_relays target")
	}
	return targets, nil
}

// ControlPlaneWriteRelays is the read-model publisher's relay set for the
// effective control-plane policy. The sidecar is its sole direct destination
// when enabled; otherwise ContextVM relays fall back to browser relays.
func (c NostrConfig) ControlPlaneWriteRelays(lists ControlPlaneRelays) []string {
	if c.Sidecar.Enabled {
		if c.Sidecar.BackendURL != "" {
			return appendUniqueRelayURL(nil, relayguard.Normalize(c.Sidecar.BackendURL))
		}
		return appendUniqueRelayURL(nil, relayguard.Normalize(c.Sidecar.PublicURL))
	}
	relays := lists.ContextVM
	if len(relays) == 0 {
		relays = lists.Browser
	}
	var result []string
	for _, relay := range relays {
		result = appendUniqueRelayURL(result, relayguard.Normalize(relay))
	}
	return result
}

// ResolveControlPlanePublishQuorum reports the requested and effective
// acceptances for the current control-plane pool. Only an inherited default
// can be capped; explicit values are validated at config/policy admission.
func (c NostrConfig) ResolveControlPlanePublishQuorum(poolSize int) (requested, effective int, cappedDefault bool) {
	requested = c.PublishQuorum
	if c.ControlPlanePublishQuorum != nil {
		requested = *c.ControlPlanePublishQuorum
	}
	switch {
	case requested == PublishQuorumAllRelays:
		requested = poolSize
	case requested <= 0:
		requested = PublishQuorumDefault
	}
	effective = min(requested, poolSize)
	return requested, effective, c.ControlPlanePublishQuorum == nil && requested > poolSize
}

// ControlledRelaySet is nostr.controlled_relays plus the sidecar's backend
// and public URLs; with controlled_relays unset, the sidecar alone. Relays
// are normalized as the relay pool normalizes them.
func (c NostrConfig) ControlledRelaySet() []string {
	relays := c.sidecarRelayURLs()
	for _, relay := range c.ControlledRelays {
		relays = appendUniqueRelayURL(relays, relayguard.Normalize(relay))
	}
	return relays
}

func (c NostrConfig) sidecarRelayURLs() []string {
	var relays []string
	if c.Sidecar.Enabled {
		relays = appendUniqueRelayURL(relays, relayguard.Normalize(c.Sidecar.BackendURL))
		relays = appendUniqueRelayURL(relays, relayguard.Normalize(c.Sidecar.PublicURL))
	}
	return relays
}

// SignsControlPlane reports whether the daemon publishes service-signed
// control-plane events: publishing is enabled and a service identity
// (nostr.private_key or a remote nostr.signer) is configured.
func (c NostrConfig) SignsControlPlane() bool {
	return c.PublishEnabled && (strings.TrimSpace(c.PrivateKey) != "" || strings.TrimSpace(c.Signer.Method) != "")
}

// ControlledRelaysUnset reports that nostr.controlled_relays is empty while
// the daemon signs control-plane events, so only the sidecar is controlled.
func (c NostrConfig) ControlledRelaysUnset() bool {
	return len(c.ControlledRelays) == 0 && c.SignsControlPlane()
}

// requiresControlledRelays: the daemon signs control-plane events and its
// static control-plane relays name a relay other than the sidecar, so the
// operator must say which relays Bahia controls.
func (c NostrConfig) requiresControlledRelays() bool {
	if len(c.ControlledRelays) > 0 || !c.SignsControlPlane() {
		return false
	}
	sidecar := make(map[string]struct{})
	for _, relay := range c.sidecarRelayURLs() {
		sidecar[relay] = struct{}{}
	}
	for _, list := range [][]string{c.ServiceRelayPolicyRelays(), c.ContextVMRelayPolicyRelays(), c.BrowserRelayPolicyRelays()} {
		for _, relay := range list {
			if _, ok := sidecar[relayguard.Normalize(relay)]; !ok {
				return true
			}
		}
	}
	return false
}

// ControlPlaneRelays are the relay lists that carry Bahia's control plane:
// service publication, ContextVM requests and responses, and browser reads.
type ControlPlaneRelays struct {
	Service   []string
	ContextVM []string
	Browser   []string
}

// ValidateControlPlaneRelays checks control-plane relay lists against the
// controlled relay set and the publish quorum. source names where the lists
// come from in errors ("nostr" for this file, "canonical relay settings" at
// runtime). No relay may be a well-known public relay; when the controlled
// set is authoritative (controlled_relays is set, or the daemon signs
// control-plane events) every relay must be controlled; a publish_quorum
// above 1 needs at least that many service write relays.
func (c NostrConfig) ValidateControlPlaneRelays(source string, lists ControlPlaneRelays) error {
	var controlled map[string]struct{}
	if len(c.ControlledRelays) > 0 || c.SignsControlPlane() {
		controlled = make(map[string]struct{})
		for _, relay := range c.ControlledRelaySet() {
			controlled[relay] = struct{}{}
		}
	}
	for _, list := range []struct {
		name   string
		relays []string
	}{{"service_relays", lists.Service}, {"contextvm_relays", lists.ContextVM}, {"browser_relays", lists.Browser}} {
		for _, relay := range list.relays {
			normalized := relayguard.Normalize(relay)
			if relayguard.IsWellKnownPublic(normalized) {
				return fmt.Errorf("%s %s lists public relay %s: Bahia's control plane is never published to public relays", source, list.name, normalized)
			}
			if _, ok := controlled[normalized]; controlled != nil && !ok {
				return fmt.Errorf("%s %s lists %s, which is not in nostr.controlled_relays", source, list.name, normalized)
			}
		}
	}
	if c.Sidecar.MirrorExternal {
		configured, err := c.MirrorExternalRelays()
		if err != nil {
			return fmt.Errorf("%s %w", source, err)
		}
		effective, err := c.mirrorExternalRelaysFrom(lists.Service)
		if err != nil {
			return fmt.Errorf("%s %w", source, err)
		}
		if len(configured) != len(effective) {
			return fmt.Errorf("%s service_relays change the fixed sidecar mirror targets; reload the sidecar and daemon configuration first", source)
		}
		set := make(map[string]struct{}, len(configured))
		for _, relay := range configured {
			set[relay] = struct{}{}
		}
		for _, relay := range effective {
			if _, ok := set[relay]; !ok {
				return fmt.Errorf("%s service_relays change the fixed sidecar mirror targets; reload the sidecar and daemon configuration first", source)
			}
		}
	}
	if c.ControlPlanePublishQuorum != nil {
		quorum := *c.ControlPlanePublishQuorum
		if quorum == 0 || quorum < PublishQuorumAllRelays {
			return fmt.Errorf("%s nostr.control_plane_publish_quorum must be >= 1 or -1 for every control-plane relay", source)
		}
		if count := len(c.ControlPlaneWriteRelays(lists)); count == 0 || quorum > count {
			return fmt.Errorf("%s control-plane relays give %d write relays, fewer than nostr.control_plane_publish_quorum %d", source, count, quorum)
		}
	}
	if quorum := c.PublishQuorum; quorum > 1 {
		if write := c.ServiceWriteRelays(lists.Service); len(write) < quorum {
			return fmt.Errorf("%s service_relays give %d service write relays %v, fewer than nostr.publish_quorum %d", source, len(write), write, quorum)
		}
	}
	return nil
}

func appendUniqueRelayURL(relays []string, relay string) []string {
	if relay == "" {
		return relays
	}
	for _, existing := range relays {
		if existing == relay {
			return relays
		}
	}
	return append(relays, relay)
}

func (c NostrConfig) BrowserRelayPolicyRelays() []string {
	return cloneStrings(c.BrowserRelays)
}

func (c NostrConfig) ContextVMRelayPolicyRelays() []string {
	if len(c.ContextVMRelays) > 0 {
		return cloneStrings(c.ContextVMRelays)
	}
	return cloneStrings(c.BrowserRelays)
}

func (c NostrConfig) NIP34RelayPolicyRelays() []string {
	return cloneStrings(c.NIP34Relays)
}

func (c NostrConfig) EnabledDMRelayLists() []DMRelayListConfig {
	out := make([]DMRelayListConfig, 0, len(c.DMRelayLists))
	for _, list := range c.DMRelayLists {
		if !list.Enabled {
			continue
		}
		list.Relays = cloneStrings(list.Relays)
		out = append(out, list)
	}
	return out
}

func (c NostrConfig) RelayAuthUnavailableSemantics() string {
	policy := strings.ToLower(strings.TrimSpace(c.RelayAuthUnavailablePolicy))
	if policy == "" {
		return RelayAuthUnavailableExcludeAndFail
	}
	return policy
}

// NormalizedReadAuthMode returns the effective read auth mode for the sidecar.
// Unset and unrecognised values fall back to enforce: a typo must not silently
// open protected topics.
func (c RelaySidecarConfig) NormalizedReadAuthMode() string {
	mode := strings.ToLower(strings.TrimSpace(c.ReadAuthMode))
	switch mode {
	case ReadAuthModeEnforce, ReadAuthModeWarn, ReadAuthModeOff:
		return mode
	default:
		return ReadAuthModeEnforce
	}
}

func normalizeRelayList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			value := strings.TrimSpace(part)
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			normalized = append(normalized, value)
		}
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func cloneStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return append([]string(nil), values...)
}

func normalizeStringList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, raw := range values {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

// agentRuntimeIDPattern constrains SoulFactory agent runtime target IDs to
// stable lowercase protocol identifiers suitable for Nostr tag values.
var agentRuntimeIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// communikeysHex64Pattern validates canonical lowercase 64-character hex for
// Communikeys V2 owner pubkeys, opaque community IDs, and list authors.
var communikeysHex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// communikeysPurposeTokenPattern validates Communikeys V2 section-purpose
// tokens (lowercase letters, digits, and single hyphens).
var communikeysPurposeTokenPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// DefaultAgentRuntimes preserves the historical single-runtime behavior when
// soul_factory.agent_runtimes is not configured.
var DefaultAgentRuntimes = []string{"openclaw"}

// normalizeAgentRuntimeList validates the administratively enabled SoulFactory
// agent runtime list. An unset list defaults to DefaultAgentRuntimes; an
// explicitly configured list rejects empty, malformed, and duplicate targets.
func normalizeAgentRuntimeList(values []string) ([]string, error) {
	if len(values) == 0 {
		return append([]string(nil), DefaultAgentRuntimes...), nil
	}
	if len(values) > 16 {
		return nil, fmt.Errorf("at most 16 agent runtimes may be enabled, got %d", len(values))
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for i, raw := range values {
		target := strings.ToLower(strings.TrimSpace(raw))
		if target == "" {
			return nil, fmt.Errorf("entry %d must not be empty", i)
		}
		if !agentRuntimeIDPattern.MatchString(target) {
			return nil, fmt.Errorf("entry %d %q is not a valid runtime target id (expected %s)", i, raw, agentRuntimeIDPattern.String())
		}
		if _, ok := seen[target]; ok {
			return nil, fmt.Errorf("entry %d duplicates runtime target %q", i, target)
		}
		seen[target] = struct{}{}
		normalized = append(normalized, target)
	}
	return normalized, nil
}

func normalizePubkeyList(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, raw := range values {
		pk := strings.ToLower(strings.TrimSpace(raw))
		if pk == "" {
			continue
		}
		if len(pk) != 64 {
			return nil, fmt.Errorf("pubkey %q must be 64 hex characters", raw)
		}
		if _, err := hex.DecodeString(pk); err != nil {
			return nil, fmt.Errorf("pubkey %q must be valid hex", raw)
		}
		if _, ok := seen[pk]; ok {
			continue
		}
		seen[pk] = struct{}{}
		normalized = append(normalized, pk)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

func (c *Config) validateLLM() error {
	if c.LLM.Enabled && c.LLM.RecoveryPollInterval <= 0 {
		return fmt.Errorf("config validation failed: llm.recovery_poll_interval must be > 0 when llm.enabled=true")
	}
	if c.LLM.Enabled && c.LLM.StaleRunTimeout <= 0 {
		return fmt.Errorf("config validation failed: llm.stale_run_timeout must be > 0 when llm.enabled=true")
	}
	if c.LLM.Enabled && c.LLM.ReconcileInterval <= 0 {
		return fmt.Errorf("config validation failed: llm.reconcile_interval must be > 0 when llm.enabled=true")
	}
	for name, gateway := range c.LLM.Gateways {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("config validation failed: llm gateway names must not be empty")
		}
		if typ := strings.TrimSpace(gateway.Type); typ != "" && typ != "http" {
			return fmt.Errorf("config validation failed: llm.gateways.%s.type %q is unsupported", name, gateway.Type)
		}
		if strings.TrimSpace(gateway.BaseURL) == "" {
			return fmt.Errorf("config validation failed: llm.gateways.%s.base_url is required", name)
		}
		if gateway.Timeout < 0 {
			return fmt.Errorf("config validation failed: llm gateway timeout must not be negative")
		}
		if err := gateway.ValidateAdminCredential(c.SecretStore.Backend); err != nil {
			return fmt.Errorf("config validation failed: llm.gateways.%s: %w", name, err)
		}
		if strings.TrimSpace(gateway.AuthToken) != "" && strings.TrimSpace(gateway.AuthTokenFile) != "" {
			return fmt.Errorf("config validation failed: llm.gateways.%s must set only one of auth_token or auth_token_file", name)
		}
		if file := strings.TrimSpace(gateway.AuthTokenFile); file != "" && !filepath.IsAbs(file) {
			return fmt.Errorf("config validation failed: llm.gateways.%s.auth_token_file must be an absolute path", name)
		}
		parsed, err := url.Parse(gateway.BaseURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("config validation failed: llm.gateways.%s.base_url must be an HTTP(S) URL without userinfo, query or fragment", name)
		}
	}
	c.LLM.DefaultGatewayRef = strings.TrimSpace(c.LLM.DefaultGatewayRef)
	if ref := c.LLM.DefaultGatewayRef; ref != "" {
		if _, ok := c.LLM.Gateways[ref]; !ok {
			return fmt.Errorf("config validation failed: llm.default_gateway_ref %q is not configured", ref)
		}
	}
	return nil
}

func (c *Config) validateAssistant() error {
	assistant := &c.Assistant
	assistant.LLMBaseURL = strings.TrimRight(strings.TrimSpace(assistant.LLMBaseURL), "/")
	assistant.LLMModel = strings.TrimSpace(assistant.LLMModel)
	assistant.LLMAPIKey = strings.TrimSpace(assistant.LLMAPIKey)
	assistant.SignetBunkerURI = strings.TrimSpace(assistant.SignetBunkerURI)
	if assistant.SignetConnectTimeout == 0 {
		assistant.SignetConnectTimeout = 15 * time.Second
	}
	if assistant.SignetConnectTimeout < 0 {
		return fmt.Errorf("config validation failed: assistant.signet_connect_timeout must not be negative")
	}
	if assistant.LLMBaseURL == "" {
		assistant.LLMBaseURL = "https://api.openai.com"
	}

	agentic := &assistant.Agentic
	agentic.Provider = normalizeAssistantProvider(agentic.Provider)
	if agentic.Provider == "" {
		agentic.Provider = "openai_compatible"
	}
	agentic.ToolMode = strings.ToLower(strings.TrimSpace(agentic.ToolMode))
	if agentic.ToolMode == "" {
		agentic.ToolMode = AssistantAgenticToolModeNative
	}
	switch agentic.ToolMode {
	case AssistantAgenticToolModeNative, AssistantAgenticToolModePrompted:
	default:
		return fmt.Errorf("config validation failed: assistant.agentic.tool_mode must be one of native, prompted")
	}
	if agentic.ToolMode == AssistantAgenticToolModePrompted && agentic.Provider != "openai_compatible" {
		return fmt.Errorf("config validation failed: assistant.agentic.tool_mode=prompted requires assistant.agentic.provider=openai_compatible")
	}
	agentic.BaseURL = strings.TrimRight(strings.TrimSpace(agentic.BaseURL), "/")
	agenticBaseURLWasUnsetOrDefault := agentic.BaseURL == "" || agentic.BaseURL == "https://api.openai.com"
	if agenticBaseURLWasUnsetOrDefault {
		agentic.BaseURL = assistant.LLMBaseURL
	}
	if agentic.Provider == "anthropic" && agenticBaseURLWasUnsetOrDefault && assistant.LLMBaseURL == "https://api.openai.com" {
		agentic.BaseURL = "https://api.anthropic.com"
	}
	agentic.Model = strings.TrimSpace(agentic.Model)
	if agentic.Model == "" {
		agentic.Model = assistant.LLMModel
	}
	agentic.APIKey = strings.TrimSpace(agentic.APIKey)
	if agentic.APIKey == "" {
		agentic.APIKey = assistant.LLMAPIKey
	}
	if agentic.MaxIterations == 0 {
		agentic.MaxIterations = 12
	}
	if agentic.MaxConsecutiveToolFailures == 0 {
		agentic.MaxConsecutiveToolFailures = 3
	}
	if agentic.RequestTimeout == 0 {
		agentic.RequestTimeout = 110 * time.Second
	}

	permissions := &assistant.Permissions
	permissions.Mode = domain.AssistantPermissionMode(strings.ToLower(strings.TrimSpace(string(permissions.Mode))))
	if permissions.Mode == "" {
		permissions.Mode = domain.AssistantPermissionModeAudited
	}
	switch permissions.Mode {
	case domain.AssistantPermissionModeReview, domain.AssistantPermissionModeAudited, domain.AssistantPermissionModeReadonly, domain.AssistantPermissionModeEmergency:
	default:
		return fmt.Errorf("config validation failed: assistant.permissions.mode must be one of review, audited, readonly, emergency")
	}

	for _, block := range []struct {
		name string
		cfg  *AssistantExtensionSourceConfig
	}{
		{"subagents", &assistant.Subagents},
		{"skills", &assistant.Skills},
		{"commands", &assistant.Commands},
		{"hooks", &assistant.Hooks},
	} {
		if err := validateAssistantExtensionPaths(block.name, block.cfg); err != nil {
			return err
		}
	}

	asyncObservation := &assistant.MCP.AsyncObservation
	if asyncObservation.MaxWait == 0 {
		asyncObservation.MaxWait = 30 * time.Minute
	}
	if asyncObservation.BackfillLimit == 0 {
		asyncObservation.BackfillLimit = 50
	}
	if asyncObservation.MaxWait < 0 {
		return fmt.Errorf("config validation failed: assistant.mcp.async_observation.max_wait must not be negative")
	}
	if asyncObservation.BackfillLimit < 0 {
		return fmt.Errorf("config validation failed: assistant.mcp.async_observation.backfill_limit must not be negative")
	}
	if err := validateAssistantExternalMCPServers(assistant.MCP.ExternalServers); err != nil {
		return err
	}
	assistant.DefaultWorkflow = assistant.ResolvedDefaultWorkflow()
	switch assistant.DefaultWorkflow {
	case AssistantWorkflowBatch, AssistantWorkflowIterative:
	default:
		return fmt.Errorf("config validation failed: assistant.default_workflow must be one of batch, iterative")
	}

	if !assistant.Enabled {
		return nil
	}
	// assistant.llm_model is the batch proposer's model. It is required only
	// when batch is the default workflow (explicitly, or via the deprecated
	// agentic.enabled=false), exactly as before the unified executor. With an
	// iterative default and no llm_model the batch workflow is unavailable:
	// startup succeeds and batch requests are refused, never downgraded.
	if assistant.LLMModel == "" && assistant.DefaultWorkflow == AssistantWorkflowBatch {
		return fmt.Errorf("config validation failed: assistant.llm_model (batch proposer) is required when assistant.enabled=true and the default workflow is batch (assistant.default_workflow=batch, or assistant.agentic.enabled=false with default_workflow unset)")
	}
	parsed, err := url.Parse(assistant.LLMBaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("config validation failed: assistant.llm_base_url must be a valid URL")
	}
	if !c.Nostr.HasServiceIdentity() {
		return fmt.Errorf("config validation failed: a service signer (nostr.private_key or nostr.signer) is required when assistant.enabled=true")
	}
	if agentic.Provider != "openai_compatible" && agentic.Provider != "anthropic" {
		return fmt.Errorf("config validation failed: assistant.agentic.provider must be one of openai_compatible, anthropic")
	}
	if agentic.Model == "" {
		return fmt.Errorf("config validation failed: assistant.agentic.model or assistant.llm_model (iterative proposer) is required when assistant.enabled=true")
	}
	parsedAgentic, err := url.Parse(agentic.BaseURL)
	if err != nil || parsedAgentic.Scheme == "" || parsedAgentic.Host == "" {
		return fmt.Errorf("config validation failed: assistant.agentic.base_url must be a valid URL")
	}
	if agentic.MaxIterations <= 0 {
		return fmt.Errorf("config validation failed: assistant.agentic.max_iterations must be > 0 when assistant.enabled=true")
	}
	if agentic.MaxConsecutiveToolFailures <= 0 {
		return fmt.Errorf("config validation failed: assistant.agentic.max_consecutive_tool_failures must be > 0 when assistant.enabled=true")
	}
	if agentic.RequestTimeout <= 0 {
		return fmt.Errorf("config validation failed: assistant.agentic.request_timeout must be > 0 when assistant.enabled=true")
	}
	if len(c.SecretStore.SystemKeys.AssistantTranscript) == 0 {
		return fmt.Errorf("config validation failed: secret_store.system_keys.assistant_transcript is required when assistant.enabled=true (the transcript and checkpoint data key is a Signet system key)")
	}
	return nil
}

func validateAssistantExternalMCPServers(servers []AssistantExternalMCPServerConfig) error {
	seenNames := map[string]struct{}{}
	seenPrefixes := map[string]struct{}{}
	for i := range servers {
		server := &servers[i]
		field := fmt.Sprintf("assistant.mcp.external_servers[%d]", i)
		server.Name = strings.TrimSpace(server.Name)
		server.URL = strings.TrimRight(strings.TrimSpace(server.URL), "/")
		server.ToolPrefix = strings.TrimSpace(server.ToolPrefix)
		server.ResourceTypes = normalizeStringList(server.ResourceTypes)
		if server.AuthHeaders == nil {
			server.AuthHeaders = map[string]string{}
		} else {
			headers := make(map[string]string, len(server.AuthHeaders))
			for key, value := range server.AuthHeaders {
				key = strings.TrimSpace(key)
				if key == "" {
					return fmt.Errorf("config validation failed: %s.auth_headers contains an empty header name", field)
				}
				headers[key] = strings.TrimSpace(value)
			}
			server.AuthHeaders = headers
		}
		server.DefaultEffect = domain.AssistantToolEffect(strings.ToLower(strings.TrimSpace(string(server.DefaultEffect))))
		if server.DefaultEffect == "" {
			server.DefaultEffect = domain.AssistantToolEffectMutation
		}
		if server.DefaultEffect != domain.AssistantToolEffectRead && server.DefaultEffect != domain.AssistantToolEffectMutation {
			return fmt.Errorf("config validation failed: %s.default_effect must be one of read, mutation", field)
		}
		server.DefaultRisk = domain.AssistantToolRisk(strings.ToLower(strings.TrimSpace(string(server.DefaultRisk))))
		if server.DefaultRisk == "" {
			server.DefaultRisk = domain.AssistantToolRiskHigh
		}
		switch server.DefaultRisk {
		case domain.AssistantToolRiskLow, domain.AssistantToolRiskMedium, domain.AssistantToolRiskHigh, domain.AssistantToolRiskDestructive:
		default:
			return fmt.Errorf("config validation failed: %s.default_risk must be one of low, medium, high, destructive", field)
		}
		if !server.Enabled {
			continue
		}
		if server.Name == "" {
			return fmt.Errorf("config validation failed: %s.name is required when enabled=true", field)
		}
		if _, ok := seenNames[server.Name]; ok {
			return fmt.Errorf("config validation failed: %s.name %q is duplicated", field, server.Name)
		}
		seenNames[server.Name] = struct{}{}
		if server.URL == "" {
			return fmt.Errorf("config validation failed: %s.url is required when enabled=true", field)
		}
		parsed, err := url.Parse(server.URL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fmt.Errorf("config validation failed: %s.url must be a valid http(s) URL", field)
		}
		if server.ToolPrefix == "" {
			return fmt.Errorf("config validation failed: %s.tool_prefix is required when enabled=true", field)
		}
		if !isAssistantToolNameToken(server.ToolPrefix) {
			return fmt.Errorf("config validation failed: %s.tool_prefix may only contain letters, numbers, underscores, or dashes", field)
		}
		if _, ok := seenPrefixes[server.ToolPrefix]; ok {
			return fmt.Errorf("config validation failed: %s.tool_prefix %q is duplicated", field, server.ToolPrefix)
		}
		seenPrefixes[server.ToolPrefix] = struct{}{}
		if server.Timeout == 0 {
			server.Timeout = 30 * time.Second
		}
		if server.Timeout < 0 {
			return fmt.Errorf("config validation failed: %s.timeout must not be negative", field)
		}
		if len(server.Permissions) == 0 {
			return fmt.Errorf("config validation failed: %s.permissions must contain at least one explicit rule when enabled=true", field)
		}
		for j := range server.Permissions {
			perm := &server.Permissions[j]
			perm.ID = strings.TrimSpace(perm.ID)
			perm.Decision = domain.AssistantPermissionDecision(strings.ToLower(strings.TrimSpace(string(perm.Decision))))
			switch perm.Decision {
			case domain.AssistantPermissionDecisionAllow, domain.AssistantPermissionDecisionAsk, domain.AssistantPermissionDecisionDeny:
			default:
				return fmt.Errorf("config validation failed: %s.permissions[%d].decision must be one of allow, ask, deny", field, j)
			}
			perm.ToolNames = normalizeStringList(perm.ToolNames)
			perm.ToolPrefixes = normalizeStringList(perm.ToolPrefixes)
			for k := range perm.Effects {
				perm.Effects[k] = domain.AssistantToolEffect(strings.ToLower(strings.TrimSpace(string(perm.Effects[k]))))
				switch perm.Effects[k] {
				case domain.AssistantToolEffectRead, domain.AssistantToolEffectMutation:
				default:
					return fmt.Errorf("config validation failed: %s.permissions[%d].effects contains unsupported effect %q", field, j, perm.Effects[k])
				}
			}
			for k := range perm.Risks {
				perm.Risks[k] = domain.AssistantToolRisk(strings.ToLower(strings.TrimSpace(string(perm.Risks[k]))))
				switch perm.Risks[k] {
				case domain.AssistantToolRiskLow, domain.AssistantToolRiskMedium, domain.AssistantToolRiskHigh, domain.AssistantToolRiskDestructive:
				default:
					return fmt.Errorf("config validation failed: %s.permissions[%d].risks contains unsupported risk %q", field, j, perm.Risks[k])
				}
			}
			for k := range perm.ExecutionModes {
				perm.ExecutionModes[k] = domain.AssistantToolExecutionMode(strings.ToLower(strings.TrimSpace(string(perm.ExecutionModes[k]))))
				switch perm.ExecutionModes[k] {
				case domain.AssistantToolExecutionModeSync, domain.AssistantToolExecutionModeAsync:
				default:
					return fmt.Errorf("config validation failed: %s.permissions[%d].execution_modes contains unsupported mode %q", field, j, perm.ExecutionModes[k])
				}
			}
			perm.ResourceTypes = normalizeStringList(perm.ResourceTypes)
			perm.Reason = strings.TrimSpace(perm.Reason)
		}
	}
	return nil
}

func isAssistantToolNameToken(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// validateAssistantExtensionPaths normalizes and containment-checks one
// extensibility source block. Entries with parent traversal are rejected, and a
// path list is required when the block is enabled.
func validateAssistantExtensionPaths(field string, cfg *AssistantExtensionSourceConfig) error {
	cleaned := make([]string, 0, len(cfg.Paths))
	for _, raw := range cfg.Paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		for _, segment := range strings.Split(filepath.ToSlash(path), "/") {
			if segment == ".." {
				return fmt.Errorf("config validation failed: assistant.%s.paths entry %q must not contain parent traversal", field, raw)
			}
		}
		cleaned = append(cleaned, filepath.Clean(path))
	}
	cfg.Paths = cleaned
	if cfg.Enabled && len(cleaned) == 0 {
		return fmt.Errorf("config validation failed: assistant.%s.paths is required when assistant.%s.enabled=true", field, field)
	}
	return nil
}

func normalizeAssistantProvider(provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	provider = strings.ReplaceAll(provider, "-", "_")
	return provider
}

func (c *Config) validatePackages() error {
	if c.Packages.Backends == nil {
		c.Packages.Backends = map[string]PackageBackendConfig{}
	}
	if len(c.Packages.AllowedSourceHosts) > 0 {
		seenHosts := make(map[string]struct{}, len(c.Packages.AllowedSourceHosts))
		normalizedHosts := make([]string, 0, len(c.Packages.AllowedSourceHosts))
		for _, raw := range c.Packages.AllowedSourceHosts {
			host := strings.ToLower(strings.TrimSpace(raw))
			if host == "" {
				continue
			}
			if strings.Contains(host, "://") {
				return fmt.Errorf("config validation failed: packages.allowed_source_hosts entries must be hostnames, not URLs: %q", raw)
			}
			if _, ok := seenHosts[host]; ok {
				continue
			}
			seenHosts[host] = struct{}{}
			normalizedHosts = append(normalizedHosts, host)
		}
		c.Packages.AllowedSourceHosts = normalizedHosts
	}

	if c.Packages.Enabled && len(c.Packages.Backends) == 0 {
		return fmt.Errorf("config validation failed: packages.backends requires at least one backend when packages.enabled=true")
	}

	for ref, backend := range c.Packages.Backends {
		name := strings.TrimSpace(ref)
		if name == "" {
			return fmt.Errorf("config validation failed: packages backend names must not be empty")
		}
		backendType := strings.TrimSpace(backend.Type)
		switch backendType {
		case "nexus", "pulp", "filesystem_mock":
		default:
			return fmt.Errorf("config validation failed: packages.backends.%s.type %q is unsupported", name, backend.Type)
		}
		if backend.Timeout < 0 {
			return fmt.Errorf("config validation failed: packages.backends.%s.timeout must not be negative", name)
		}
		if backend.Timeout == 0 {
			backend.Timeout = 30 * time.Second
		}
		if strings.TrimSpace(backend.PublicBaseURL) != "" {
			parsed, err := url.Parse(backend.PublicBaseURL)
			if err != nil || parsed.Scheme == "" || parsed.Host == "" {
				return fmt.Errorf("config validation failed: packages.backends.%s.public_base_url must be a valid URL", name)
			}
		}
		for key, value := range backend.SecretRefs {
			if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
				return fmt.Errorf("config validation failed: packages.backends.%s.secret_refs must have non-empty keys and values", name)
			}
		}
		switch backendType {
		case "nexus", "pulp":
			parsed, err := url.Parse(backend.BaseURL)
			if err != nil || parsed.Scheme == "" || parsed.Host == "" {
				return fmt.Errorf("config validation failed: packages.backends.%s.base_url is required and must be a valid URL", name)
			}
			if parsed.Scheme != "https" && parsed.Scheme != "http" {
				return fmt.Errorf("config validation failed: packages.backends.%s.base_url must use http or https", name)
			}
		case "filesystem_mock":
			if strings.TrimSpace(backend.RootDir) == "" {
				return fmt.Errorf("config validation failed: packages.backends.%s.root_dir is required for filesystem_mock", name)
			}
		}
		c.Packages.Backends[ref] = backend
	}
	return nil
}

func (c *Config) validateDNS() error {
	if c.DNS.Backends == nil {
		c.DNS.Backends = map[string]DNSBackendConfig{}
	}
	if c.DNS.Projection.EnvironmentZones == nil {
		c.DNS.Projection.EnvironmentZones = map[string]string{}
	}
	if c.DNS.Projection.HostOverrides == nil {
		c.DNS.Projection.HostOverrides = map[string]string{}
	}
	for rawHost, rawTarget := range c.DNS.Projection.HostOverrides {
		host := strings.TrimSpace(rawHost)
		target := strings.TrimSpace(rawTarget)
		if host == "" {
			return fmt.Errorf("config validation failed: dns.projection.host_overrides keys must not be empty")
		}
		if net.ParseIP(target) == nil {
			if _, err := domain.NormalizePublicHostname(target); err != nil {
				return fmt.Errorf("config validation failed: dns.projection.host_overrides.%s must be an IP address or fully qualified DNS name", host)
			}
		}
	}
	if !c.DNS.Enabled {
		return nil
	}
	if c.DNS.DefaultTTL <= 0 {
		return fmt.Errorf("config validation failed: dns.default_ttl must be > 0 when dns.enabled=true")
	}
	if c.DNS.ReconcileInterval <= 0 {
		return fmt.Errorf("config validation failed: dns.reconcile_interval must be > 0 when dns.enabled=true")
	}
	zoneNames := make(map[string]struct{}, len(c.DNS.Zones))
	for i, zone := range c.DNS.Zones {
		name := strings.TrimSpace(zone.Name)
		if name == "" {
			return fmt.Errorf("config validation failed: dns.zones[%d].name is required when dns.enabled=true", i)
		}
		if _, exists := zoneNames[name]; exists {
			return fmt.Errorf("config validation failed: dns.zones[%d].name %q is duplicated", i, name)
		}
		zoneNames[name] = struct{}{}
		visibility := strings.TrimSpace(zone.Visibility)
		switch visibility {
		case "internal", "external", "edge", "mesh":
		default:
			return fmt.Errorf("config validation failed: dns.zones[%d].visibility %q is unsupported", i, zone.Visibility)
		}
		backend := strings.TrimSpace(zone.Backend)
		if backend == "" {
			return fmt.Errorf("config validation failed: dns.zones[%d].backend is required when dns.enabled=true", i)
		}
		if _, ok := c.DNS.Backends[backend]; !ok {
			return fmt.Errorf("config validation failed: dns.zones[%d].backend %q is not configured", i, backend)
		}
		if zone.TTL < 0 {
			return fmt.Errorf("config validation failed: dns.zones[%d].ttl must not be negative", i)
		}
	}
	for ref, backend := range c.DNS.Backends {
		name := strings.TrimSpace(ref)
		if name == "" {
			return fmt.Errorf("config validation failed: dns backend names must not be empty")
		}
		backend.Type = strings.TrimSpace(backend.Type)
		backend.RootDir = strings.TrimSpace(backend.RootDir)
		backend.EtcdPrefix = strings.TrimSpace(backend.EtcdPrefix)
		backend.PowerDNSAPIURL = strings.TrimRight(strings.TrimSpace(backend.PowerDNSAPIURL), "/")
		backend.PowerDNSAPIKey = strings.TrimSpace(backend.PowerDNSAPIKey)
		backend.PowerDNSServerID = strings.TrimSpace(backend.PowerDNSServerID)
		backend.DnsmasqConfigDir = strings.TrimSpace(backend.DnsmasqConfigDir)
		backend.DnsmasqReloadCommand = strings.TrimSpace(backend.DnsmasqReloadCommand)
		backend.DnsmasqFilePrefix = strings.TrimSpace(backend.DnsmasqFilePrefix)
		backend.AgentPubkey = strings.TrimSpace(backend.AgentPubkey)
		backend.AgentRelays = normalizeRelayList(backend.AgentRelays)
		backend.HostsPath = strings.TrimSpace(backend.HostsPath)
		switch backend.Type {
		case "filesystem":
			return fmt.Errorf("config validation failed: dns.backends.%s.type %q is not deployable because no operational activator is wired; choose dnsmasq, coredns, powerdns, or fips", name, backend.Type)
		case "coredns":
			normalizedEndpoints := normalizeStringList(backend.EtcdEndpoints)
			if len(normalizedEndpoints) == 0 {
				return fmt.Errorf("config validation failed: dns.backends.%s.etcd_endpoints is required for coredns", name)
			}
			backend.EtcdEndpoints = normalizedEndpoints
			if backend.EtcdPrefix == "" {
				backend.EtcdPrefix = "/skydns"
			}
			if backend.EtcdDialTimeout < 0 {
				return fmt.Errorf("config validation failed: dns.backends.%s.etcd_dial_timeout must not be negative", name)
			}
			if backend.EtcdDialTimeout == 0 {
				backend.EtcdDialTimeout = 5 * time.Second
			}
		case "powerdns":
			if backend.PowerDNSAPIURL == "" {
				return fmt.Errorf("config validation failed: dns.backends.%s.powerdns_api_url is required for powerdns", name)
			}
			parsed, err := url.Parse(backend.PowerDNSAPIURL)
			if err != nil || parsed.Scheme == "" || parsed.Host == "" {
				return fmt.Errorf("config validation failed: dns.backends.%s.powerdns_api_url must be a valid URL", name)
			}
			switch strings.ToLower(parsed.Scheme) {
			case "https":
			case "http":
				if !backend.PowerDNSAllowInsecureHTTP {
					return fmt.Errorf("config validation failed: dns.backends.%s.powerdns_api_url must use HTTPS unless powerdns_allow_insecure_http is explicitly enabled", name)
				}
			default:
				return fmt.Errorf("config validation failed: dns.backends.%s.powerdns_api_url must use HTTP or HTTPS", name)
			}
			if backend.PowerDNSAPIKey == "" {
				return fmt.Errorf("config validation failed: dns.backends.%s.powerdns_api_key is required for powerdns", name)
			}
			if backend.PowerDNSServerID == "" {
				backend.PowerDNSServerID = "localhost"
			}
		case "dnsmasq":
			if backend.DnsmasqConfigDir == "" {
				return fmt.Errorf("config validation failed: dns.backends.%s.dnsmasq_config_dir is required for dnsmasq", name)
			}
			if backend.DnsmasqReloadCommand == "" {
				return fmt.Errorf("config validation failed: dns.backends.%s.dnsmasq_reload_command is required for dnsmasq", name)
			}
			if backend.DnsmasqFilePrefix == "" {
				backend.DnsmasqFilePrefix = "bahia-"
			}
		case "dnsmasq_agent":
			decodedPubkey, err := hex.DecodeString(backend.AgentPubkey)
			if err != nil || len(decodedPubkey) != 32 {
				return fmt.Errorf("config validation failed: dns.backends.%s.agent_pubkey must be a 64-character hex pubkey", name)
			}
			for i, relay := range backend.AgentRelays {
				if err := validateWebsocketRelayURL(relay); err != nil {
					return fmt.Errorf("config validation failed: dns.backends.%s.agent_relays[%d]: %w", name, i, err)
				}
			}
			if backend.AgentTimeout < 0 {
				return fmt.Errorf("config validation failed: dns.backends.%s.agent_timeout must not be negative", name)
			}
			if backend.AgentTimeout == 0 {
				backend.AgentTimeout = 15 * time.Second
			}
			if backend.AgentRetries != nil && *backend.AgentRetries < 0 {
				return fmt.Errorf("config validation failed: dns.backends.%s.agent_retries cannot be negative", name)
			}
			// Remote DNS agent requests are encrypted unless the operator explicitly
			// configures agent_encrypted=false in the loaded configuration.
			if !backend.agentEncryptedConfigured {
				backend.AgentEncrypted = true
			}
		case "fips":
			if backend.HostsPath == "" {
				backend.HostsPath = "/etc/fips/hosts"
			}
		default:
			return fmt.Errorf("config validation failed: dns.backends.%s.type %q is unsupported", name, backend.Type)
		}
		c.DNS.Backends[ref] = backend
	}
	if c.DNS.Projection.Services || c.DNS.Projection.LLMRoutes || c.DNS.Projection.MLEndpoints {
		if len(c.DNS.Projection.EnvironmentZones) == 0 {
			return fmt.Errorf("config validation failed: dns.projection.environment_zones is required when environment projection sources are enabled")
		}
	}
	for env, zone := range c.DNS.Projection.EnvironmentZones {
		envName := strings.TrimSpace(env)
		zoneName := strings.TrimSpace(zone)
		if envName == "" || zoneName == "" {
			return fmt.Errorf("config validation failed: dns.projection.environment_zones must have non-empty environment and zone names")
		}
		if _, ok := zoneNames[zoneName]; !ok {
			return fmt.Errorf("config validation failed: dns.projection.environment_zones.%s references unknown zone %q", envName, zoneName)
		}
	}
	if c.DNS.Projection.Workers {
		workerZone := strings.TrimSpace(c.DNS.Projection.WorkerZone)
		if workerZone == "" {
			return fmt.Errorf("config validation failed: dns.projection.worker_zone is required when dns.projection.workers=true")
		}
		if _, ok := zoneNames[workerZone]; !ok {
			return fmt.Errorf("config validation failed: dns.projection.worker_zone %q references unknown zone", workerZone)
		}
	}
	if c.DNS.Projection.MeshEndpoints {
		meshZone := strings.TrimSpace(c.DNS.Projection.MeshZone)
		if meshZone == "" {
			return fmt.Errorf("config validation failed: dns.projection.mesh_zone is required when dns.projection.mesh_endpoints=true")
		}
		if _, ok := zoneNames[meshZone]; !ok {
			return fmt.Errorf("config validation failed: dns.projection.mesh_zone %q references unknown zone", meshZone)
		}
	}
	return nil
}

func (c *Config) validateEdgeRouting() error {
	r := &c.EdgeRouting
	if !r.Enabled {
		return nil
	}
	if !c.DirectRuntime.Enabled {
		return fmt.Errorf("config validation failed: direct_runtime_actions.enabled=true is required when edge_routing.enabled=true")
	}
	r.Provider = strings.ToLower(strings.TrimSpace(r.Provider))
	r.BackendRef = strings.TrimSpace(r.BackendRef)
	r.APIBaseURL = strings.TrimRight(strings.TrimSpace(r.APIBaseURL), "/")
	r.APITokenRef = strings.TrimSpace(r.APITokenRef)
	r.AccountID = strings.TrimSpace(r.AccountID)
	r.TunnelID = strings.TrimSpace(r.TunnelID)
	r.CaddyAdminURL = strings.TrimRight(strings.TrimSpace(r.CaddyAdminURL), "/")
	r.CaddyCredentialRef = strings.TrimSpace(r.CaddyCredentialRef)
	r.CaddyServerID = strings.TrimSpace(r.CaddyServerID)
	r.CaddyBackendRef = strings.TrimSpace(r.CaddyBackendRef)
	r.VerifyResolver = strings.TrimSpace(r.VerifyResolver)
	if r.VerifyResolver == "" {
		r.VerifyResolver = "1.1.1.1:53"
	} else if strings.EqualFold(r.VerifyResolver, "system") {
		r.VerifyResolver = "system"
	} else {
		host, port, err := net.SplitHostPort(r.VerifyResolver)
		if err != nil || strings.TrimSpace(host) == "" {
			return fmt.Errorf("config validation failed: edge_routing.verify_resolver must be system or host:port with a numeric port")
		}
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return fmt.Errorf("config validation failed: edge_routing.verify_resolver must be system or host:port with a numeric port")
		}
	}
	if r.Provider != "cloudflare_tunnel" && r.Provider != "caddy" {
		return fmt.Errorf("config validation failed: edge_routing.provider must be cloudflare_tunnel or caddy")
	}
	if r.APIBaseURL != "" {
		parsed, err := url.Parse(r.APIBaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && (!c.DevMode || parsed.Scheme != "http")) {
			return fmt.Errorf("config validation failed: edge_routing.api_base_url must use HTTPS (HTTP is allowed only in dev_mode)")
		}
	}
	if r.VerifyTimeout <= 0 {
		r.VerifyTimeout = 30 * time.Second
	}
	if len(r.Zones) == 0 || len(r.Origins) == 0 {
		return fmt.Errorf("config validation failed: edge_routing zones and origins are required")
	}
	seenZones := map[string]struct{}{}
	selected := map[string]bool{}
	for i := range r.Zones {
		z := &r.Zones[i]
		var err error
		z.Name, err = domain.NormalizePublicHostname(z.Name)
		if err != nil {
			return fmt.Errorf("config validation failed: edge_routing.zones[%d].name: %w", i, err)
		}
		z.ZoneID = strings.TrimSpace(z.ZoneID)
		z.Provider = strings.ToLower(strings.TrimSpace(z.Provider))
		if z.Provider == "" {
			z.Provider = r.Provider
		}
		if z.Provider != "cloudflare_tunnel" && z.Provider != "caddy" {
			return fmt.Errorf("config validation failed: edge_routing.zones[%d] has unknown provider", i)
		}
		selected[z.Provider] = true
		z.BackendRef = strings.TrimSpace(z.BackendRef)
		if z.BackendRef == "" {
			if z.Provider == "caddy" {
				z.BackendRef = r.CaddyBackendRef
			} else {
				z.BackendRef = r.BackendRef
			}
		}
		if z.BackendRef == "" || len(z.AllowedOrgIDs) == 0 || (z.Provider == "cloudflare_tunnel" && z.ZoneID == "") {
			return fmt.Errorf("config validation failed: edge_routing.zones[%d] requires backend_ref, allowed_org_ids, and Cloudflare zone_id when selected", i)
		}
		if (z.Provider == "caddy" && z.BackendRef != r.CaddyBackendRef) || (z.Provider == "cloudflare_tunnel" && z.BackendRef != r.BackendRef) {
			return fmt.Errorf("config validation failed: edge_routing.zones[%d].backend_ref does not match its provider", i)
		}
		if z.Provider == "caddy" && z.ZoneID != "" {
			return fmt.Errorf("config validation failed: edge_routing.zones[%d].zone_id is Cloudflare-only", i)
		}
		if _, exists := seenZones[z.Name]; exists {
			return fmt.Errorf("config validation failed: duplicate edge routing zone %s", z.Name)
		}
		seenZones[z.Name] = struct{}{}
		for _, raw := range z.AllowedOrgIDs {
			if _, err := uuid.Parse(strings.TrimSpace(raw)); err != nil {
				return fmt.Errorf("config validation failed: edge_routing.zones[%d] has invalid organization ID", i)
			}
		}
		if z.TTL <= 0 {
			z.TTL = 1
		}
	}
	if !selected[r.Provider] {
		return fmt.Errorf("config validation failed: edge_routing.provider must be selected by a managed zone")
	}
	if selected["cloudflare_tunnel"] {
		if r.BackendRef == "" || r.APITokenRef == "" || r.AccountID == "" || r.TunnelID == "" {
			return fmt.Errorf("config validation failed: edge_routing backend_ref, api_token_ref, account_id, and tunnel_id are required for Cloudflare")
		}
		if _, err := uuid.Parse(r.APITokenRef); err != nil {
			return fmt.Errorf("config validation failed: edge_routing.api_token_ref must be an opaque secret UUID")
		}
	}
	if selected["caddy"] {
		if r.CaddyBackendRef == "" || r.CaddyAdminURL == "" || r.CaddyServerID == "" {
			return fmt.Errorf("config validation failed: edge_routing caddy_backend_ref, caddy_admin_url, and caddy_server_id are required")
		}
		parsed, err := url.Parse(r.CaddyAdminURL)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			return fmt.Errorf("config validation failed: edge_routing.caddy_admin_url requires HTTPS or loopback HTTP")
		}
		loopback := parsed.Hostname() == "localhost"
		if ip := net.ParseIP(parsed.Hostname()); ip != nil && ip.IsLoopback() {
			loopback = true
		}
		switch parsed.Scheme {
		case "https":
		case "http":
			if !loopback {
				return fmt.Errorf("config validation failed: edge_routing.caddy_admin_url requires HTTPS or loopback HTTP")
			}
		default:
			return fmt.Errorf("config validation failed: edge_routing.caddy_admin_url requires HTTPS or loopback HTTP")
		}
		if r.CaddyServerID == "." || r.CaddyServerID == ".." || strings.IndexFunc(r.CaddyServerID, func(ch rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.", ch)
		}) >= 0 {
			return fmt.Errorf("config validation failed: edge_routing.caddy_server_id must be one safe path segment")
		}
		if r.CaddyCredentialRef != "" {
			if _, err := uuid.Parse(r.CaddyCredentialRef); err != nil {
				return fmt.Errorf("config validation failed: edge_routing.caddy_credential_ref must be an opaque secret UUID")
			}
		}
		if selected["cloudflare_tunnel"] && r.CaddyBackendRef == r.BackendRef {
			return fmt.Errorf("config validation failed: Caddy and Cloudflare backend refs must differ")
		}
	}
	seenUnits := map[string]struct{}{}
	for i := range r.Origins {
		o := &r.Origins[i]
		id, err := uuid.Parse(strings.TrimSpace(o.DeploymentUnitID))
		if err != nil {
			return fmt.Errorf("config validation failed: edge_routing.origins[%d].deployment_unit_id is invalid", i)
		}
		o.DeploymentUnitID = id.String()
		o.Host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(o.Host)), ".")
		if o.Host == "" || len(o.AllowedPorts) == 0 {
			return fmt.Errorf("config validation failed: edge_routing.origins[%d] requires host and allowed_ports", i)
		}
		if net.ParseIP(o.Host) == nil {
			if normalized, err := domain.NormalizePublicHostname(o.Host); err != nil || normalized != o.Host {
				return fmt.Errorf("config validation failed: edge_routing.origins[%d].host must be an IP address or fully qualified DNS name", i)
			}
		}
		if _, exists := seenUnits[o.DeploymentUnitID]; exists {
			return fmt.Errorf("config validation failed: duplicate edge routing origin for deployment unit %s", o.DeploymentUnitID)
		}
		seenUnits[o.DeploymentUnitID] = struct{}{}
		for _, port := range o.AllowedPorts {
			if port < 1 || port > 65535 {
				return fmt.Errorf("config validation failed: edge_routing.origins[%d] has invalid port", i)
			}
		}
	}
	return nil
}

func (c *Config) validateInternalRouting() error {
	r := &c.InternalRouting
	if !r.Enabled {
		return nil
	}
	for i, entry := range r.CommandEnv {
		if strings.IndexByte(entry, 0) >= 0 {
			return fmt.Errorf("config validation failed: internal_routing.command_env[%d] must be KEY=VALUE", i)
		}
		key, _, ok := strings.Cut(entry, "=")
		if !ok || !strutil.ValidEnvironmentKey(key) {
			return fmt.Errorf("config validation failed: internal_routing.command_env[%d] must be KEY=VALUE with a non-empty valid key", i)
		}
	}
	if !c.EdgeRouting.Enabled {
		return fmt.Errorf("config validation failed: edge_routing.enabled=true is required when internal_routing.enabled=true")
	}
	r.Provider = strings.ToLower(strings.TrimSpace(r.Provider))
	if r.Provider != "nginx" {
		return fmt.Errorf("config validation failed: internal_routing.provider must be nginx")
	}
	r.IncludeDir = filepath.Clean(strings.TrimSpace(r.IncludeDir))
	r.CertFile = filepath.Clean(strings.TrimSpace(r.CertFile))
	r.KeyFile = filepath.Clean(strings.TrimSpace(r.KeyFile))
	if !filepath.IsAbs(r.IncludeDir) {
		return fmt.Errorf("config validation failed: internal_routing.include_dir must be an absolute path")
	}
	if !filepath.IsAbs(r.CertFile) || !filepath.IsAbs(r.KeyFile) {
		return fmt.Errorf("config validation failed: internal_routing.cert_file and key_file must be absolute paths")
	}
	r.FilePrefix = strings.TrimSpace(r.FilePrefix)
	if r.FilePrefix == "" {
		r.FilePrefix = "bahia-"
	}
	if filepath.Base(r.FilePrefix) != r.FilePrefix || strings.ContainsAny(r.FilePrefix, `/\\`) {
		return fmt.Errorf("config validation failed: internal_routing.file_prefix must be a filename prefix")
	}
	if len(r.TestCommand) == 0 {
		r.TestCommand = []string{"nginx", "-t"}
	}
	if len(r.ReloadCommand) == 0 {
		r.ReloadCommand = []string{"nginx", "-s", "reload"}
	}
	for _, entry := range []struct {
		label   string
		command []string
	}{
		{label: "test_command", command: r.TestCommand},
		{label: "reload_command", command: r.ReloadCommand},
	} {
		for i := range entry.command {
			entry.command[i] = strings.TrimSpace(entry.command[i])
			if entry.command[i] == "" {
				return fmt.Errorf("config validation failed: internal_routing.%s argv entries must not be empty", entry.label)
			}
		}
	}
	if len(r.Zones) == 0 {
		return fmt.Errorf("config validation failed: internal_routing.zones requires at least one zone")
	}
	seen := make(map[string]struct{}, len(r.Zones))
	for i := range r.Zones {
		zone, err := domain.NormalizePublicHostname(r.Zones[i])
		if err != nil {
			return fmt.Errorf("config validation failed: internal_routing.zones[%d]: %w", i, err)
		}
		if _, exists := seen[zone]; exists {
			return fmt.Errorf("config validation failed: duplicate internal routing zone %s", zone)
		}
		seen[zone] = struct{}{}
		r.Zones[i] = zone
	}
	return nil
}

func (c *Config) validateFIPS() error {
	c.FIPS.AppNamespace = strings.TrimSpace(c.FIPS.AppNamespace)
	if c.FIPS.AppNamespace == "" {
		c.FIPS.AppNamespace = "fips-overlay-v1"
	}
	c.FIPS.OverlayAddressPrefix = strings.ToLower(strings.TrimSpace(c.FIPS.OverlayAddressPrefix))
	if c.FIPS.OverlayAddressPrefix == "" {
		c.FIPS.OverlayAddressPrefix = "fd00"
	}
	if c.FIPS.OverlayAddressPrefix != "fd00" {
		return fmt.Errorf("config validation failed: fips.overlay_address_prefix %q is unsupported; expected fd00", c.FIPS.OverlayAddressPrefix)
	}
	c.FIPS.RelayURLs = normalizeRelayList(c.FIPS.RelayURLs)
	c.FIPS.AllowedNpubs = normalizeStringList(c.FIPS.AllowedNpubs)
	if c.FIPS.Enabled && len(c.FIPS.RelayURLs) == 0 {
		return fmt.Errorf("config validation failed: fips.relay_urls requires at least one relay when fips.enabled=true")
	}
	return nil
}

func (c *Config) validateSoulFactory() error {
	sf := &c.SoulFactory
	sf.Relays = normalizeRelayList(sf.Relays)
	sf.AdditionalRelays = normalizeRelayList(sf.AdditionalRelays)
	sf.NIP05Relays = normalizeRelayList(sf.NIP05Relays)
	for i, relay := range sf.NIP05Relays {
		if err := validateWebsocketRelayURL(relay); err != nil {
			return fmt.Errorf("config validation failed: soul_factory.nip05_relays[%d]: %w", i, err)
		}
	}
	seenGroups := make(map[string]struct{}, len(sf.NIP29Groups))
	normalizedGroups := make([]NIP29Group, 0, len(sf.NIP29Groups))
	for i, group := range sf.NIP29Groups {
		group.Relay = strings.TrimRight(strings.TrimSpace(group.Relay), "/")
		group.ID = strings.TrimSpace(group.ID)
		if err := validateWebsocketRelayURL(group.Relay); err != nil {
			return fmt.Errorf("config validation failed: soul_factory.nip29_groups[%d].relay: %w", i, err)
		}
		if group.ID == "" {
			return fmt.Errorf("config validation failed: soul_factory.nip29_groups[%d].id is required", i)
		}
		key := group.Relay + "\x00" + group.ID
		if _, exists := seenGroups[key]; exists {
			continue
		}
		seenGroups[key] = struct{}{}
		normalizedGroups = append(normalizedGroups, group)
	}
	sf.NIP29Groups = normalizedGroups

	communityIndexes := make(map[string]int, len(sf.CommunikeysCommunities))
	communityPurposes := make(map[string]map[string]struct{}, len(sf.CommunikeysCommunities))
	normalizedCommunities := make([]CommunikeysCommunity, 0, len(sf.CommunikeysCommunities))
	for i, community := range sf.CommunikeysCommunities {
		address := strings.ToLower(strings.TrimSpace(community.DefinitionAddress))
		parts := strings.Split(address, ":")
		if len(parts) != 3 || parts[0] != "32222" ||
			!communikeysHex64Pattern.MatchString(parts[1]) ||
			!communikeysHex64Pattern.MatchString(parts[2]) {
			return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d].definition_address must have the form 32222:<owner-pubkey>:<community-id> with 64-hex components", i)
		}
		communityID := parts[2]
		listAuthor := strings.ToLower(strings.TrimSpace(community.ListAuthor))
		if !communikeysHex64Pattern.MatchString(listAuthor) {
			return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d].list_author must be 64 hex characters", i)
		}
		shard := community.Shard
		if shard == 0 {
			shard = 1
		}
		if shard < 0 {
			return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d].shard must be 0/1 (unsharded) or >= 2", i)
		}
		purposes := normalizeStringList(community.Purposes)
		if len(purposes) == 0 {
			return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d].purposes requires at least one section purpose", i)
		}
		for _, purpose := range purposes {
			if !communikeysPurposeTokenPattern.MatchString(purpose) {
				return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d].purposes entry %q must be a lowercase token of letters, digits, and single hyphens", i, purpose)
			}
			identifier := communityID + "-" + purpose
			if shard >= 2 {
				identifier += "." + strconv.Itoa(shard)
			}
			if len(identifier) > 200 {
				return fmt.Errorf("config validation failed: soul_factory.communikeys_communities[%d] section identifier %q exceeds 200 UTF-8 bytes", i, identifier)
			}
		}
		key := address + "\x00" + listAuthor + "\x00" + strconv.Itoa(shard)
		index, exists := communityIndexes[key]
		if !exists {
			index = len(normalizedCommunities)
			communityIndexes[key] = index
			communityPurposes[key] = make(map[string]struct{}, len(purposes))
			normalizedCommunities = append(normalizedCommunities, CommunikeysCommunity{DefinitionAddress: address, ListAuthor: listAuthor, Shard: shard})
		}
		for _, purpose := range purposes {
			if _, duplicate := communityPurposes[key][purpose]; duplicate {
				continue
			}
			communityPurposes[key][purpose] = struct{}{}
			normalizedCommunities[index].Purposes = append(normalizedCommunities[index].Purposes, purpose)
		}
	}
	sf.CommunikeysCommunities = normalizedCommunities

	seenConcord := make(map[string]struct{}, len(sf.ConcordCommunities))
	normalizedConcord := make([]ConcordCommunity, 0, len(sf.ConcordCommunities))
	for i, community := range sf.ConcordCommunities {
		community.CommunityID = strings.ToLower(strings.TrimSpace(community.CommunityID))
		community.InviteBundleEnv = strings.TrimSpace(community.InviteBundleEnv)
		community.InviteBundleFile = strings.TrimSpace(community.InviteBundleFile)
		community.InviteBundleSealedFile = strings.TrimSpace(community.InviteBundleSealedFile)
		decoded, err := hex.DecodeString(community.CommunityID)
		if err != nil || len(decoded) != 32 || len(community.CommunityID) != 64 {
			return fmt.Errorf("config validation failed: soul_factory.concord_communities[%d].community_id must be 64 lowercase hex characters", i)
		}
		sources := 0
		if community.InviteBundleEnv != "" {
			sources++
		}
		if community.InviteBundleFile != "" {
			sources++
			if !filepath.IsAbs(community.InviteBundleFile) {
				return fmt.Errorf("config validation failed: soul_factory.concord_communities[%d].invite_bundle_file must be an absolute secret path", i)
			}
		}
		if community.InviteBundleSealedFile != "" {
			sources++
			if !filepath.IsAbs(community.InviteBundleSealedFile) {
				return fmt.Errorf("config validation failed: soul_factory.concord_communities[%d].invite_bundle_sealed_file must be an absolute secret path", i)
			}
		}
		if sources != 1 {
			return fmt.Errorf("config validation failed: soul_factory.concord_communities[%d] requires exactly one of invite_bundle_env, invite_bundle_file, or invite_bundle_sealed_file", i)
		}
		if _, duplicate := seenConcord[community.CommunityID]; duplicate {
			continue
		}
		seenConcord[community.CommunityID] = struct{}{}
		normalizedConcord = append(normalizedConcord, community)
	}
	sf.ConcordCommunities = normalizedConcord
	sf.SoulFactoryPubkey = strings.ToLower(strings.TrimSpace(sf.SoulFactoryPubkey))
	sf.ProvisioningStateDir = strings.TrimSpace(sf.ProvisioningStateDir)
	if sf.ProvisioningStateDir == "" {
		sf.ProvisioningStateDir = "./data/soulfactory/provisioning"
	}
	sf.OrganizationID = strings.TrimSpace(sf.OrganizationID)
	sf.AgentEnvironmentID = strings.TrimSpace(sf.AgentEnvironmentID)
	for name, value := range map[string]string{"organization_id": sf.OrganizationID, "agent_environment_id": sf.AgentEnvironmentID} {
		if value == "" {
			continue
		}
		if _, err := uuid.Parse(value); err != nil {
			return fmt.Errorf("config validation failed: soul_factory.%s must be a UUID", name)
		}
	}
	sf.SignetBunkerURI = strings.TrimSpace(sf.SignetBunkerURI)
	sf.SignetClientSecretKey = strings.TrimSpace(sf.SignetClientSecretKey)
	sf.LLMBaseURL = strings.TrimRight(strings.TrimSpace(sf.LLMBaseURL), "/")
	sf.LLMModel = strings.TrimSpace(sf.LLMModel)
	sf.LLMAPIKey = strings.TrimSpace(sf.LLMAPIKey)
	sf.WorkspaceGiteaURL = strings.TrimRight(strings.TrimSpace(sf.WorkspaceGiteaURL), "/")
	sf.WorkspaceTemplateDir = strings.TrimSpace(sf.WorkspaceTemplateDir)
	sf.WorkspacePrivateKeyRef = strings.TrimSpace(sf.WorkspacePrivateKeyRef)
	sf.WorkspaceAgentMemoryMCPURLRef = strings.TrimSpace(sf.WorkspaceAgentMemoryMCPURLRef)
	sf.AgentMemoryTaskIDFile = strings.TrimSpace(sf.AgentMemoryTaskIDFile)
	sf.OpenClawSignetStateDir = strings.TrimSpace(sf.OpenClawSignetStateDir)
	sf.OpenClawSignetClientKeyDir = strings.TrimSpace(sf.OpenClawSignetClientKeyDir)
	sf.OpenClawSignetContainer = strings.TrimSpace(sf.OpenClawSignetContainer)
	sf.OpenClawSignetConfigPath = strings.TrimSpace(sf.OpenClawSignetConfigPath)
	sf.OpenClawSignetProvisionerFile = strings.TrimSpace(sf.OpenClawSignetProvisionerFile)
	sf.OpenClawSignetProvisionerPubkey = strings.ToLower(strings.TrimSpace(sf.OpenClawSignetProvisionerPubkey))
	if sf.StartupTimeout == 0 {
		sf.StartupTimeout = 15 * time.Second
	}
	if sf.LLMTimeout == 0 {
		sf.LLMTimeout = 120 * time.Second
	}
	if sf.RuntimeResultTimeout < 0 {
		return fmt.Errorf("config validation failed: soul_factory.runtime_result_timeout must be >= 0 (0 uses the %s default)", defaultSoulFactoryRuntimeResultTimeout)
	}
	if sf.RuntimeResultTimeout == 0 {
		sf.RuntimeResultTimeout = defaultSoulFactoryRuntimeResultTimeout
	}
	if sf.ReplyTimeout < 0 {
		return fmt.Errorf("config validation failed: soul_factory.reply_timeout must be >= 0 (0 uses the %s default)", defaultSoulFactoryReplyTimeout)
	}
	if sf.ReplyTimeout == 0 {
		sf.ReplyTimeout = defaultSoulFactoryReplyTimeout
	}
	if !sf.Enabled {
		return nil
	}
	runtimes, err := normalizeAgentRuntimeList(sf.AgentRuntimes)
	if err != nil {
		return fmt.Errorf("config validation failed: soul_factory.agent_runtimes: %w", err)
	}
	sf.AgentRuntimes = runtimes
	enabledRuntimes := make(map[string]struct{}, len(runtimes))
	for _, runtime := range runtimes {
		enabledRuntimes[runtime] = struct{}{}
	}
	normalizedRuntimePubkeys := make(map[string][]string, len(sf.RuntimePubkeys))
	for rawTarget, rawPubkeys := range sf.RuntimePubkeys {
		target := strings.ToLower(strings.TrimSpace(rawTarget))
		if target == "" || !agentRuntimeIDPattern.MatchString(target) || target != rawTarget {
			return fmt.Errorf("config validation failed: soul_factory.runtime_pubkeys key %q must be a normalized runtime target id", rawTarget)
		}
		if _, enabled := enabledRuntimes[target]; !enabled {
			return fmt.Errorf("config validation failed: soul_factory.runtime_pubkeys target %q is not enabled in agent_runtimes", target)
		}
		pubkeys, err := normalizePubkeyList(rawPubkeys)
		if err != nil || len(pubkeys) == 0 {
			return fmt.Errorf("config validation failed: soul_factory.runtime_pubkeys.%s requires at least one 64-character hex pubkey", target)
		}
		normalizedRuntimePubkeys[target] = pubkeys
	}
	if len(normalizedRuntimePubkeys) == 0 {
		sf.RuntimePubkeys = nil
	} else {
		sf.RuntimePubkeys = normalizedRuntimePubkeys
	}
	if len(sf.Relays) == 0 {
		return fmt.Errorf("config validation failed: soul_factory.relays requires at least one relay when soul_factory.enabled=true")
	}
	if sf.SignetBunkerURI == "" && !c.DevMode {
		return fmt.Errorf("config validation failed: soul_factory.signet_bunker_uri is required when soul_factory.enabled=true outside dev_mode")
	}
	authorized, err := normalizePubkeyList(sf.AuthorizedPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: soul_factory.authorized_pubkeys: %w", err)
	}
	if len(authorized) == 0 {
		return fmt.Errorf("config validation failed: soul_factory.authorized_pubkeys requires at least one pubkey when soul_factory.enabled=true")
	}
	sf.AuthorizedPubkeys = authorized
	if sf.SoulFactoryPubkey != "" {
		normalized, err := normalizePubkeyList([]string{sf.SoulFactoryPubkey})
		if err != nil {
			return fmt.Errorf("config validation failed: soul_factory.soul_factory_pubkey: %w", err)
		}
		sf.SoulFactoryPubkey = normalized[0]
	}
	if sf.StartupTimeout <= 0 {
		return fmt.Errorf("config validation failed: soul_factory.startup_timeout must be > 0 when soul_factory.enabled=true")
	}
	if sf.OpenClawSignetEnabled {
		for name, path := range map[string]string{
			"openclaw_signet_state_dir":        sf.OpenClawSignetStateDir,
			"openclaw_signet_client_key_dir":   sf.OpenClawSignetClientKeyDir,
			"openclaw_signet_provisioner_file": sf.OpenClawSignetProvisionerFile,
		} {
			if !filepath.IsAbs(path) {
				return fmt.Errorf("config validation failed: soul_factory.%s must be an absolute path when OpenClaw Signet enrollment is enabled", name)
			}
		}
		if sf.OpenClawSignetContainer == "" || sf.OpenClawSignetConfigPath == "" {
			return fmt.Errorf("config validation failed: soul_factory.openclaw_signet_container and openclaw_signet_config_path are required when OpenClaw Signet enrollment is enabled")
		}
		provisioners, err := normalizePubkeyList([]string{sf.OpenClawSignetProvisionerPubkey})
		if err != nil || len(provisioners) != 1 {
			return fmt.Errorf("config validation failed: soul_factory.openclaw_signet_provisioner_pubkey must be a 64-character hex pubkey")
		}
		sf.OpenClawSignetProvisionerPubkey = provisioners[0]
	}
	if sf.LLMBaseURL == "" {
		return fmt.Errorf("config validation failed: soul_factory.llm_base_url is required when soul_factory.enabled=true")
	}
	parsed, err := url.Parse(sf.LLMBaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("config validation failed: soul_factory.llm_base_url must be a valid URL")
	}
	if strings.Trim(parsed.Path, "/") != "" {
		return fmt.Errorf("config validation failed: soul_factory.llm_base_url must be an API origin without a path because the SoulFactory generator appends /v1/messages")
	}
	if sf.LLMModel == "" {
		return fmt.Errorf("config validation failed: soul_factory.llm_model is required when soul_factory.enabled=true")
	}
	if sf.LLMAPIKey == "" {
		return fmt.Errorf("config validation failed: soul_factory.llm_api_key is required when soul_factory.enabled=true")
	}
	if sf.LLMTimeout <= 0 {
		return fmt.Errorf("config validation failed: soul_factory.llm_timeout must be > 0 when soul_factory.enabled=true")
	}
	if sf.WorkspaceGiteaURL != "" {
		parsedWorkspace, err := url.Parse(sf.WorkspaceGiteaURL)
		if err != nil || parsedWorkspace.Scheme == "" || parsedWorkspace.Host == "" {
			return fmt.Errorf("config validation failed: soul_factory.workspace_gitea_url must be a valid URL")
		}
		if sf.WorkspacePrivateKeyRef == "" {
			return fmt.Errorf("config validation failed: soul_factory.workspace_private_key_ref is required when soul_factory.workspace_gitea_url is set")
		}
		if sf.WorkspaceAgentMemoryMCPURLRef == "" {
			return fmt.Errorf("config validation failed: soul_factory.workspace_agent_memory_mcp_url_ref is required when soul_factory.workspace_gitea_url is set")
		}
		if sf.WorkspaceGatewayPort < 0 || sf.WorkspaceGatewayPort > 65535 {
			return fmt.Errorf("config validation failed: soul_factory.workspace_gateway_port must be between 0 and 65535")
		}
	}
	return nil
}

func (c *Config) validateWorkerPressure() error {
	p := c.WorkerPressure
	if p.MemoryWarningMinGB <= 0 || p.MemoryCriticalMinGB <= 0 || p.DiskWarningMinGB <= 0 || p.DiskCriticalMinGB <= 0 || p.VRAMWarningMinGB <= 0 || p.VRAMCriticalMinGB <= 0 {
		return fmt.Errorf("config validation failed: worker_pressure minimum GB thresholds must be > 0")
	}
	if p.MemoryWarningMinGB < p.MemoryCriticalMinGB {
		return fmt.Errorf("config validation failed: worker_pressure.memory_warning_min_gb must be >= memory_critical_min_gb")
	}
	if p.DiskWarningMinGB < p.DiskCriticalMinGB {
		return fmt.Errorf("config validation failed: worker_pressure.disk_warning_min_gb must be >= disk_critical_min_gb")
	}
	if p.VRAMWarningMinGB < p.VRAMCriticalMinGB {
		return fmt.Errorf("config validation failed: worker_pressure.vram_warning_min_gb must be >= vram_critical_min_gb")
	}
	if err := validatePressureRatio("memory_warning_min_ratio", p.MemoryWarningRatio); err != nil {
		return err
	}
	if err := validatePressureRatio("memory_critical_min_ratio", p.MemoryCriticalRatio); err != nil {
		return err
	}
	if err := validatePressureRatio("disk_warning_min_ratio", p.DiskWarningRatio); err != nil {
		return err
	}
	if err := validatePressureRatio("disk_critical_min_ratio", p.DiskCriticalRatio); err != nil {
		return err
	}
	if err := validatePressureRatio("vram_warning_min_ratio", p.VRAMWarningRatio); err != nil {
		return err
	}
	if err := validatePressureRatio("vram_critical_min_ratio", p.VRAMCriticalRatio); err != nil {
		return err
	}
	if p.MemoryWarningRatio < p.MemoryCriticalRatio {
		return fmt.Errorf("config validation failed: worker_pressure.memory_warning_min_ratio must be >= memory_critical_min_ratio")
	}
	if p.DiskWarningRatio < p.DiskCriticalRatio {
		return fmt.Errorf("config validation failed: worker_pressure.disk_warning_min_ratio must be >= disk_critical_min_ratio")
	}
	if p.VRAMWarningRatio < p.VRAMCriticalRatio {
		return fmt.Errorf("config validation failed: worker_pressure.vram_warning_min_ratio must be >= vram_critical_min_ratio")
	}
	if p.ThermalWarningC <= 0 || p.ThermalCriticalC <= 0 || p.ThermalWarningC >= p.ThermalCriticalC {
		return fmt.Errorf("config validation failed: worker_pressure thermal thresholds must be > 0 with warning below critical")
	}
	if p.QueueWarningRatio <= 0 || p.QueueCriticalRatio <= 0 || p.QueueWarningRatio >= p.QueueCriticalRatio {
		return fmt.Errorf("config validation failed: worker_pressure queue ratios must be > 0 with warning below critical")
	}
	return nil
}

func validatePressureRatio(name string, value float64) error {
	if value <= 0 || value > 1 {
		return fmt.Errorf("config validation failed: worker_pressure.%s must be > 0 and <= 1", name)
	}
	return nil
}

func (c *Config) validateNostrRelayPolicy() error {
	if c.Nostr.StaleRunAfter <= 0 {
		return fmt.Errorf("config validation failed: nostr.stale_run_after must be > 0")
	}
	if c.Nostr.PublishQuorum < PublishQuorumAllRelays {
		return fmt.Errorf("config validation failed: nostr.publish_quorum must be >= 1, or -1 for every write relay (0/unset means 1)")
	}
	if c.Nostr.Sidecar.MirrorExternal {
		if _, err := c.Nostr.MirrorExternalRelays(); err != nil {
			return fmt.Errorf("config validation failed: %w", err)
		}
	}
	for _, relay := range c.Nostr.ControlledRelays {
		if relayguard.IsWellKnownPublic(relay) {
			return fmt.Errorf("config validation failed: nostr.controlled_relays lists public relay %s: Bahia's control plane is never published to public relays", relay)
		}
	}
	if c.Nostr.requiresControlledRelays() {
		var named []string
		for _, list := range [][]string{c.Nostr.ServiceRelayPolicyRelays(), c.Nostr.ContextVMRelayPolicyRelays(), c.Nostr.BrowserRelayPolicyRelays()} {
			for _, relay := range list {
				named = appendUniqueRelayURL(named, relayguard.Normalize(relay))
			}
		}
		return fmt.Errorf("config validation failed: nostr.controlled_relays is required when the daemon publishes with a service identity: list the relays Bahia operates (at least every service, contextvm and browser relay; never a public relay), e.g. controlled_relays: [%s]", strings.Join(named, ", "))
	}
	if err := c.Nostr.ValidateControlPlaneRelays("nostr", ControlPlaneRelays{
		Service:   c.Nostr.ServiceRelayPolicyRelays(),
		ContextVM: c.Nostr.ContextVMRelayPolicyRelays(),
		Browser:   c.Nostr.BrowserRelayPolicyRelays(),
	}); err != nil {
		return fmt.Errorf("config validation failed: %w", err)
	}
	if err := c.validatePublicRelayUse(); err != nil {
		return err
	}
	switch c.Nostr.RelayAuthUnavailablePolicy {
	case RelayAuthUnavailableExcludeAndFail:
		return nil
	default:
		return fmt.Errorf("config validation failed: nostr.relay_auth_unavailable must be %q", RelayAuthUnavailableExcludeAndFail)
	}
}

// validatePublicRelayUse rejects well-known public relays in the
// non-control-plane relay lists unless nostr.allowed_public_relays names them.
func (c *Config) validatePublicRelayUse() error {
	type relayList struct {
		name   string
		relays []string
	}
	lists := []relayList{
		{"loom.relays", c.Loom.Relays},
		{"nostr.nip34_relays", c.Nostr.NIP34Relays},
		{"soul_factory.relays", c.SoulFactory.Relays},
		{"soul_factory.additional_relays", c.SoulFactory.AdditionalRelays},
		{"soul_factory.nip05_relays", c.SoulFactory.NIP05Relays},
		{"fips.relay_urls", c.FIPS.RelayURLs},
	}
	backendNames := make([]string, 0, len(c.DNS.Backends))
	for name := range c.DNS.Backends {
		backendNames = append(backendNames, name)
	}
	sort.Strings(backendNames)
	for _, name := range backendNames {
		lists = append(lists, relayList{"dns.backends." + name + ".agent_relays", c.DNS.Backends[name].AgentRelays})
	}
	for i, list := range c.Nostr.DMRelayLists {
		lists = append(lists, relayList{fmt.Sprintf("nostr.dm_relay_lists[%d].relays", i), list.Relays})
	}
	for _, list := range lists {
		if err := c.Nostr.ValidatePublicRelayUse(list.name, list.relays); err != nil {
			return fmt.Errorf("config validation failed: %w", err)
		}
	}
	return nil
}

// ValidatePublicRelayUse rejects well-known public relays in a
// non-control-plane relay list unless nostr.allowed_public_relays names them.
func (c NostrConfig) ValidatePublicRelayUse(name string, relays []string) error {
	for _, relay := range relays {
		normalized := relayguard.Normalize(relay)
		if !relayguard.IsWellKnownPublic(normalized) {
			continue
		}
		allowed := false
		for _, permitted := range c.AllowedPublicRelays {
			allowed = allowed || relayguard.Normalize(permitted) == normalized
		}
		if !allowed {
			return fmt.Errorf("%s lists public relay %s; list it in nostr.allowed_public_relays to use it for this non-control-plane purpose", name, normalized)
		}
	}
	return nil
}

func (c *Config) validateDMRelayLists() error {
	seenEnabled := map[string]struct{}{}
	for i := range c.Nostr.DMRelayLists {
		list := &c.Nostr.DMRelayLists[i]
		if !list.Enabled {
			continue
		}
		if list.Feature == "" {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].feature is required when enabled", i)
		}
		if list.Feature != DMRelayListFeatureNotifications {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].feature %q is not a DM-enabled Bahia feature", i, list.Feature)
		}
		if !c.Notifications.Enabled || !c.Notifications.NostrDM {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d] requires notifications.enabled=true and notifications.nostr_dm=true", i)
		}
		if list.Identity == "" {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].identity is required when enabled", i)
		}
		if list.Identity != DMRelayListIdentityService {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].identity %q is not supported; only %q can be signed by Bahia", i, list.Identity, DMRelayListIdentityService)
		}
		if !c.Nostr.HasServiceIdentity() {
			return fmt.Errorf("config validation failed: a service signer (nostr.private_key or nostr.signer) is required to publish nostr.dm_relay_lists[%d]", i)
		}
		if len(list.Relays) == 0 {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].relays requires at least one DM receive relay", i)
		}
		for _, relay := range list.Relays {
			if err := validateWebsocketRelayURL(relay); err != nil {
				return fmt.Errorf("config validation failed: nostr.dm_relay_lists[%d].relays: %w", i, err)
			}
		}
		key := list.Feature + ":" + list.Identity
		if _, exists := seenEnabled[key]; exists {
			return fmt.Errorf("config validation failed: nostr.dm_relay_lists has duplicate enabled list for feature %q identity %q", list.Feature, list.Identity)
		}
		seenEnabled[key] = struct{}{}
	}
	return nil
}

func (c *Config) validateRelayAdministration() error {
	admin := &c.Nostr.RelayAdministration
	admin.AdministratorPrivateKeyRef = strings.TrimSpace(admin.AdministratorPrivateKeyRef)
	if !admin.Enabled {
		return nil
	}
	if admin.AdministratorPrivateKeyRef == "" {
		return fmt.Errorf("config validation failed: nostr.relay_administration.administrator_private_key_ref is required when relay administration is enabled")
	}
	if looksLikeRawNostrPrivateKey(admin.AdministratorPrivateKeyRef) {
		return fmt.Errorf("config validation failed: nostr.relay_administration.administrator_private_key_ref must be a secret reference, not private key material")
	}
	if len(admin.Targets) == 0 {
		return fmt.Errorf("config validation failed: nostr.relay_administration.targets requires at least one Bahia-owned or Bahia-authorized relay when enabled")
	}
	seen := map[string]struct{}{}
	for i := range admin.Targets {
		target := &admin.Targets[i]
		target.Ref = strings.TrimSpace(target.Ref)
		target.RelayURL = strings.TrimSpace(target.RelayURL)
		target.HTTPURL = strings.TrimSpace(target.HTTPURL)
		target.Authorization = strings.ToLower(strings.TrimSpace(target.Authorization))
		if target.Ref == "" {
			return fmt.Errorf("config validation failed: nostr.relay_administration.targets[%d].ref is required", i)
		}
		if _, exists := seen[target.Ref]; exists {
			return fmt.Errorf("config validation failed: nostr.relay_administration target ref %q is duplicated", target.Ref)
		}
		seen[target.Ref] = struct{}{}
		if err := validateWebsocketRelayURL(target.RelayURL); err != nil {
			return fmt.Errorf("config validation failed: nostr.relay_administration target %q relay_url: %w", target.Ref, err)
		}
		if target.HTTPURL != "" {
			if err := validateHTTPManagementURL(target.HTTPURL); err != nil {
				return fmt.Errorf("config validation failed: nostr.relay_administration target %q http_url: %w", target.Ref, err)
			}
		}
		switch target.Authorization {
		case RelayAdministrationBahiaOwned, RelayAdministrationBahiaAuthorized:
		default:
			return fmt.Errorf("config validation failed: nostr.relay_administration target %q authorization must be %q or %q", target.Ref, RelayAdministrationBahiaOwned, RelayAdministrationBahiaAuthorized)
		}
		pubkeys, err := normalizePubkeyList(target.AdministratorPubkeys)
		if err != nil {
			return fmt.Errorf("config validation failed: nostr.relay_administration target %q administrator_pubkeys: %w", target.Ref, err)
		}
		if len(pubkeys) == 0 {
			return fmt.Errorf("config validation failed: nostr.relay_administration target %q requires administrator_pubkeys", target.Ref)
		}
		target.AdministratorPubkeys = pubkeys
	}
	return nil
}

func looksLikeRawNostrPrivateKey(value string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(trimmed, "nsec1") {
		return true
	}
	if len(trimmed) == 64 {
		if _, err := hex.DecodeString(trimmed); err == nil {
			return true
		}
	}
	return false
}

func validateWebsocketRelayURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("must be an absolute ws/wss URL")
	}
	switch parsed.Scheme {
	case "wss":
		return nil
	case "ws":
		if isLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("ws relay administration URLs are allowed only for localhost or loopback targets; use wss")
	default:
		return fmt.Errorf("scheme must be ws or wss")
	}
}

func validateHTTPManagementURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("must be an absolute http/https URL")
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("http relay administration URLs are allowed only for localhost or loopback targets; use https")
	default:
		return fmt.Errorf("scheme must be http or https")
	}
}

func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isWildcardHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func validateSidecarWebsocketURL(raw string, allowInsecureDev bool) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("must be an absolute ws/wss URL")
	}
	switch parsed.Scheme {
	case "wss":
		return nil
	case "ws":
		if allowInsecureDev || isLoopbackHost(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("plaintext ws is allowed only for localhost or loopback targets outside dev_mode; use wss")
	default:
		return fmt.Errorf("scheme must be ws or wss")
	}
}

// isContainerNetworkName reports a host that only a container network's own
// resolver can answer: one label, no dots, not an address. The daemon reaches
// a sidecar in the same Compose network by such a name (ws://relay:3334), and
// that traffic never leaves the host's private bridge.
func isContainerNetworkName(host string) bool {
	host = strings.TrimSpace(host)
	return host != "" && !strings.ContainsAny(host, ".:") && net.ParseIP(host) == nil
}

// validateSidecarBackendURL is validateSidecarWebsocketURL for the address the
// daemon dials: plaintext is also allowed to a container network name.
func validateSidecarBackendURL(raw string, allowInsecureDev bool) error {
	err := validateSidecarWebsocketURL(raw, allowInsecureDev)
	if err == nil {
		return nil
	}
	if parsed, parseErr := url.Parse(strings.TrimSpace(raw)); parseErr == nil && parsed.Scheme == "ws" && isContainerNetworkName(parsed.Hostname()) {
		return nil
	}
	return fmt.Errorf("%w (a one-label container network name is also allowed)", err)
}

func (c *Config) validateRelaySidecar() error {
	sidecar := &c.Nostr.Sidecar
	sidecar.AckPrivateKeyFile = strings.TrimSpace(sidecar.AckPrivateKeyFile)
	if err := sidecar.AckSigner.validate(); err != nil {
		return err
	}
	if sidecar.AckPrivateKeyFile != "" && sidecar.AckSigner.Method != "" {
		return fmt.Errorf("config validation failed: nostr.sidecar.ack_signer and ack_private_key_file are mutually exclusive")
	}
	if !sidecar.Enabled {
		return nil
	}
	if strings.TrimSpace(sidecar.ListenAddr) == "" {
		return fmt.Errorf("config validation failed: nostr.sidecar.listen_addr is required when sidecar is enabled")
	}
	if strings.TrimSpace(sidecar.PublicURL) == "" {
		return fmt.Errorf("config validation failed: nostr.sidecar.public_url is required when sidecar is enabled")
	}
	if strings.TrimSpace(sidecar.BackendURL) == "" {
		return fmt.Errorf("config validation failed: nostr.sidecar.backend_url is required when sidecar is enabled")
	}
	if err := validateSidecarWebsocketURL(sidecar.PublicURL, c.DevMode); err != nil {
		return fmt.Errorf("config validation failed: nostr.sidecar.public_url: %w", err)
	}
	if err := validateSidecarBackendURL(sidecar.BackendURL, c.DevMode); err != nil {
		return fmt.Errorf("config validation failed: nostr.sidecar.backend_url: %w", err)
	}
	listenHost, _, err := net.SplitHostPort(strings.TrimSpace(sidecar.ListenAddr))
	if err != nil {
		return fmt.Errorf("config validation failed: nostr.sidecar.listen_addr must be host:port: %w", err)
	}
	if !c.DevMode && !isLoopbackHost(listenHost) {
		publicURL, _ := url.Parse(sidecar.PublicURL)
		if publicURL.Scheme != "wss" {
			return fmt.Errorf("config validation failed: nostr.sidecar.public_url must use wss when listen_addr is non-loopback outside dev_mode")
		}
	}
	if strings.TrimSpace(sidecar.DataDir) == "" {
		return fmt.Errorf("config validation failed: nostr.sidecar.data_dir is required when sidecar is enabled")
	}
	if err := validateRelaySidecarRetention(sidecar); err != nil {
		return err
	}
	if sidecar.MaxQueryLimit <= 0 {
		return fmt.Errorf("config validation failed: nostr.sidecar.max_query_limit must be > 0 when sidecar is enabled")
	}
	if sidecar.SubscriberQueueSize <= 0 || sidecar.SubscriberQueueSize > MaxRelaySidecarSubscriberQueueSize {
		return fmt.Errorf("config validation failed: nostr.sidecar.subscriber_queue_size must be between 1 and %d when sidecar is enabled", MaxRelaySidecarSubscriberQueueSize)
	}
	administrators, err := normalizePubkeyList(sidecar.AdministratorPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: nostr.sidecar.administrator_pubkeys: %w", err)
	}
	sidecar.AdministratorPubkeys = administrators
	trusted, err := normalizePubkeyList(sidecar.ConfigTrustedPubkeys)
	if err != nil {
		return fmt.Errorf("config validation failed: nostr.sidecar.config_trusted_pubkeys: %w", err)
	}
	if len(trusted) == 0 {
		trusted = append([]string(nil), administrators...)
	}
	sidecar.ConfigTrustedPubkeys = trusted
	if strings.TrimSpace(sidecar.AdminPolicyPath) == "" {
		sidecar.AdminPolicyPath = filepath.Join(sidecar.DataDir, "relay-admin-policy.json")
	}
	if strings.TrimSpace(sidecar.ConfigProjectionPath) == "" {
		sidecar.ConfigProjectionPath = filepath.Join(sidecar.DataDir, "config-fabric-projection.json")
	}
	if !agentRuntimeIDPattern.MatchString(sidecar.ServiceID) {
		return fmt.Errorf("config validation failed: nostr.sidecar.service_id is invalid")
	}
	if sidecar.Scope != "prod" && sidecar.Scope != "staging" && sidecar.Scope != "fleet" && !strings.HasPrefix(sidecar.Scope, "host:") {
		return fmt.Errorf("config validation failed: nostr.sidecar.scope is invalid")
	}
	return nil
}

// PackageBackend returns a configured package backend by reference after trimming whitespace.
func (c *Config) PackageBackend(ref string) (PackageBackendConfig, bool) {
	if c == nil || c.Packages.Backends == nil {
		return PackageBackendConfig{}, false
	}
	backend, ok := c.Packages.Backends[strings.TrimSpace(ref)]
	return backend, ok
}

func (c *Config) validateRuntimeEndpointRefs() error {
	if ref := strings.TrimSpace(c.Runtime.Default.EndpointRef); ref != "" {
		if _, ok := c.Runtime.Endpoints[ref]; !ok {
			return fmt.Errorf("config validation failed: runtime.default.endpoint_ref %q is not configured", ref)
		}
	}
	for name, target := range c.Runtime.Environments {
		ref := strings.TrimSpace(target.EndpointRef)
		if ref == "" {
			continue
		}
		if _, ok := c.Runtime.Endpoints[ref]; !ok {
			return fmt.Errorf("config validation failed: runtime.environments.%s.endpoint_ref %q is not configured", name, ref)
		}
	}
	return nil
}

// Validate applies the same normalization and validation as Load to an in-memory config.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("config validation failed: config is required")
	}
	return c.validate()
}

// ServerAddress returns the host:port string for the HTTP server.
func (c *Config) ServerAddress() string {
	return net.JoinHostPort(strings.Trim(c.Server.Host, "[]"), strconv.Itoa(c.Server.Port))
}

const maxPrivateKeyFileBytes = 4096

// LoadPrivateKey reads a Nostr private key from the file at path, enforces a
// 4 KiB size limit, and refuses to proceed when the environment variable named
// by envDenyKey is set (the key must only come from a mounted file).
func LoadPrivateKey(path, envDenyKey string) (string, error) {
	if strings.TrimSpace(os.Getenv(envDenyKey)) != "" {
		return "", fmt.Errorf("%s is not accepted; mount the secret and set a file path instead", envDenyKey)
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("private key file is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxPrivateKeyFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxPrivateKeyFileBytes {
		return "", fmt.Errorf("private key file exceeds %d bytes", maxPrivateKeyFileBytes)
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("private key file is empty")
	}
	return key, nil
}
