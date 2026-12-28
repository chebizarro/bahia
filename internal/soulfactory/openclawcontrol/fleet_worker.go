package openclawcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/soulfactory"
)

const fleetConfigMount = "/etc/fleet-worker/"
const fleetClientKey = "/run/secrets/signet-client-key"

// fleetCompatibleProvider is reported for a model reached through an
// operator-configured OpenAI-compatible base URL.
const fleetCompatibleProvider = "openai-compatible"

type fleetBoardRole struct {
	Role            string `json:"role"`
	Relay           string `json:"board_relay_url"`
	Owner           string `json:"board_owner_pubkey"`
	GrantAuthor     string `json:"grant_author_pubkey"`
	Service         string `json:"service,omitempty"`
	ForgeTemplate   string `json:"forge_url_template,omitempty"`
	GitRemote       string `json:"git_remote,omitempty"`
	GitAuthorName   string `json:"git_author_name,omitempty"`
	GitAuthorEmail  string `json:"git_author_email,omitempty"`
	TheteBinary     string `json:"thete_binary"`
	ProviderBaseURL string `json:"provider_base_url,omitempty"`
	Model           string `json:"model"`
	SkillFile       string `json:"skill_file"`
	ThetePolicy     string `json:"thete_policy"`
	WorkspaceRoot   string `json:"workspace_root"`
	// Turn limits, passed to the worker unchanged. A model served with a small
	// context window needs context_window_tokens, or Thete assumes a large one.
	TurnTimeout         string `json:"turn_timeout,omitempty"`
	MaxSteps            int    `json:"max_steps,omitempty"`
	ContextWindowTokens int    `json:"context_window_tokens,omitempty"`
}

type fleetWorkerBackend struct {
	Root         string            `json:"root"`
	Image        string            `json:"image"`
	SourceCommit string            `json:"source_commit"`
	CPUs         string            `json:"cpus"`
	Memory       string            `json:"memory"`
	PIDsLimit    int               `json:"pids_limit"`
	User         string            `json:"user"`
	BoardRole    fleetBoardRole    `json:"board_role"`
	Remotes      map[string]string `json:"remotes"`
	TestCommand  []string          `json:"test_command"`
	orchestrator RuntimeOrchestrator
}

func fleetWorkerFromEnv(getenv func(string) string) (*fleetWorkerBackend, error) {
	path := getenv("FLEET_WORKER_SOULFACTORY_CONFIG")
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("FLEET_WORKER_SOULFACTORY_CONFIG must point to an absolute config path")
	}
	config, ok, err := readJSONFile[fleetWorkerBackend](path)
	if err != nil || !ok {
		return nil, fmt.Errorf("cannot read fleet-worker bridge configuration")
	}
	config.orchestrator = DockerComposeOrchestrator{DockerBin: "docker", Runner: ExecRunner{}}
	return &config, nil
}

func (b *fleetWorkerBackend) execute(ctx context.Context, in soulfactory.OpenClawControlInvocation) *soulfactory.OpenClawControlOutcome {
	if in.Method != soulfactory.RuntimeMethodProvision {
		return rejected(ErrorUnsupportedMethod, "fleet-worker supports provision only", false, nil)
	}
	spec, provider, files, err := b.render(in)
	if err != nil {
		return rejected(ErrorMissingRequired, err.Error(), false, nil)
	}
	if err := validateRuntimeSpec(spec); err != nil {
		return rejected(ErrorMissingRequired, err.Error(), false, nil)
	}
	inspection, err := b.orchestrator.Inspect(ctx, spec)
	if err != nil || (inspection.Exists && verifyRuntimeOwnership(spec, inspection.Labels) != nil) {
		return failed(ErrorExecutionFailed, "fleet-worker container inspection or ownership check failed", true, nil)
	}
	if err := b.write(spec, files); err != nil {
		return failed(ErrorExecutionFailed, err.Error(), true, nil)
	}
	lineage, err := b.orchestrator.Reconcile(ctx, spec)
	if err != nil || lineage.Health != "healthy" {
		// Do not surface runtime command output: it may contain sensitive diagnostics.
		return failed(ErrorExecutionFailed, "fleet-worker did not pass the image readiness check", true, nil)
	}
	return success(map[string]interface{}{
		"readiness_verified": true, "state": "running", "runtime": "fleet-worker",
		"runtime_binding": "fleet-worker://agents/" + in.AgentID,
		"model":           spec.Model, "provider": provider, "health": lineage.Health,
		"container_id": lineage.ContainerID, "deployment_id": spec.DeploymentID,
	})
}

func (b *fleetWorkerBackend) render(in soulfactory.OpenClawControlInvocation) (RuntimeSpec, string, map[string][]byte, error) {
	var spec RuntimeSpec
	if err := validateInvocationIdentity(in); err != nil {
		return spec, "", nil, err
	}
	if !filepath.IsAbs(b.Root) {
		return spec, "", nil, fmt.Errorf("fleet-worker root must be absolute")
	}
	contract, outcome := parseSignetIdentityContract(in)
	if outcome != nil || contract == nil {
		return spec, "", nil, fmt.Errorf("fleet-worker requires a matching Signet identity contract")
	}
	bunker, err := url.Parse(contract.BunkerURL)
	if err != nil || bunker.Scheme != "bunker" || bunker.User != nil || bunker.Path != "" || bunker.Fragment != "" {
		return spec, "", nil, fmt.Errorf("invalid fleet-worker bunker URL")
	}
	query, err := url.ParseQuery(bunker.RawQuery)
	if err != nil || len(query) != 1 || len(query["relay"]) == 0 {
		return spec, "", nil, fmt.Errorf("fleet-worker bunker URL may contain only relay parameters")
	}
	if _, err := nostr.PubKeyFromHex(bunker.Host); err != nil {
		return spec, "", nil, fmt.Errorf("invalid bunker public key")
	}
	for _, relay := range append(slices.Clone(query["relay"]), contract.Relays...) {
		if !fleetEndpoint(relay, "ws", "wss") {
			return spec, "", nil, fmt.Errorf("invalid bunker relay URL")
		}
	}
	secrets := map[string]string{"signet-client-key": contract.ClientKeyRef}
	if err := validateSecretFiles(secrets); err != nil {
		return spec, "", nil, err
	}
	keyData, err := os.ReadFile(contract.ClientKeyRef)
	if err != nil {
		return spec, "", nil, fmt.Errorf("cannot read Signet client key file")
	}
	key, err := nostr.SecretKeyFromHex(strings.TrimSpace(string(keyData)))
	if err != nil || key.Public().Hex() != contract.ClientPubkey {
		return spec, "", nil, fmt.Errorf("Signet client key does not match enrollment")
	}
	if _, err := nostr.PubKeyFromHex(contract.ManagedPubkey); err != nil {
		return spec, "", nil, fmt.Errorf("invalid fleet-worker managed public key")
	}
	skill, _ := in.Params["soul_md"].(string)
	if strings.TrimSpace(skill) == "" {
		return spec, "", nil, fmt.Errorf("fleet-worker requires draft SoulMD")
	}

	role := b.BoardRole
	runtime := objectAt(in.Params, "runtime")
	if firstString(runtime, "image") != b.Image {
		return spec, "", nil, fmt.Errorf("fleet-worker bridge image does not match the verified runtime release")
	}
	role.Role = firstNonEmpty(firstString(runtime, "board_role"), role.Role)
	role.Model = firstNonEmpty(firstString(runtime, "model"), role.Model)
	provider := fleetModelProvider(role.Model)
	if role.ProviderBaseURL != "" {
		// The operator named an OpenAI-compatible endpoint (a local model
		// server, for one). Thete takes any model ID with a base URL, so the
		// model need not belong to a hosted family.
		if !fleetEndpoint(role.ProviderBaseURL, "http", "https") || strings.TrimSpace(role.Model) == "" {
			return spec, "", nil, fmt.Errorf("fleet-worker provider base URL must be an http(s) URL with a model")
		}
		provider = fleetCompatibleProvider
	}
	if provider == "" || (firstString(runtime, "provider") != "" && firstString(runtime, "provider") != provider) {
		return spec, "", nil, fmt.Errorf("fleet-worker model must match its Thete provider")
	}
	if role.TurnTimeout != "" {
		if d, err := time.ParseDuration(role.TurnTimeout); err != nil || d <= 0 {
			return spec, "", nil, fmt.Errorf("fleet-worker turn_timeout must be a positive duration")
		}
	}
	if role.MaxSteps < 0 || role.ContextWindowTokens < 0 {
		return spec, "", nil, fmt.Errorf("fleet-worker turn limits must not be negative")
	}
	if !slices.Contains([]string{"worker", "foreman", "ops", "reviewer", "clerk"}, role.Role) || !fleetEndpoint(role.Relay, "ws", "wss") || !filepath.IsAbs(role.TheteBinary) {
		return spec, "", nil, fmt.Errorf("fleet-worker requires a supported role, board relay and absolute Thete binary path")
	}
	for _, key := range []string{role.Owner, role.GrantAuthor} {
		if _, err := nostr.PubKeyFromHex(key); err != nil {
			return spec, "", nil, fmt.Errorf("invalid board owner or grant author public key")
		}
	}
	role.GitRemote = firstNonEmpty(role.GitRemote, "origin")
	if role.Role == "worker" && (!strings.Contains(role.ForgeTemplate, "{owner}") || !strings.Contains(role.ForgeTemplate, "{name}") || role.GitAuthorName == "" || role.GitAuthorEmail == "") {
		return spec, "", nil, fmt.Errorf("worker role requires forge URL template and Git author")
	}
	role.SkillFile, role.ThetePolicy, role.WorkspaceRoot = fleetConfigMount+"SKILL.md", fleetConfigMount+"thete-policy.json", "/tmp"
	if role.Role != "worker" {
		role.WorkspaceRoot = "/var/empty"
	}
	policy, err := b.policy(in.Params, role)
	if err != nil {
		return spec, "", nil, err
	}

	env := in.Envelope
	id := strings.Replace(deterministicRuntimeName(in.AgentID, env.Operator.RequestEvent, env.IdempotencyKey), "bahia-ocw-", "bahia-fw-", 1)
	dir := filepath.Join(b.Root, in.AgentID, id)
	config, err := json.MarshalIndent(map[string]interface{}{
		"board_role": role, "worker_pubkey": contract.ManagedPubkey, "relays": contract.Relays,
		"signet_bunker_url": contract.BunkerURL, "signet_session_dir": "/var/lib/fleet-worker",
	}, "", "  ")
	if err != nil {
		return spec, "", nil, err
	}
	spec = RuntimeSpec{
		Owner: "fleet-worker-soulfactory", DeploymentID: id, ContainerName: id, AgentID: in.AgentID, SoulID: in.SoulID,
		Model: role.Model, RequestID: env.Operator.RequestEvent, RunID: env.IdempotencyKey, SpecHash: in.SpecHash,
		ImageDigest: b.Image, SourceCommit: b.SourceCommit, ComposePath: filepath.Join(dir, "compose.yaml"), ConfigDir: dir,
		CPUs: b.CPUs, Memory: b.Memory, PIDsLimit: b.PIDsLimit, User: b.User, SecretFiles: secrets,
	}
	spec.ConfigRevision = runtimeConfigRevision(slices.Concat(config, policy, []byte(skill), []byte(contract.ClientPubkey+"\x00"+contract.ClientKeyRef)))
	return spec, provider, map[string][]byte{"fleet-worker.json": config, "SKILL.md": []byte(skill), "thete-policy.json": policy}, nil
}

func fleetModelProvider(model string) string {
	for _, prefix := range []string{"gpt-", "o1-", "o3-", "o4-"} {
		if strings.HasPrefix(model, prefix) {
			return "openai"
		}
	}
	if strings.HasPrefix(model, "claude-") {
		return "anthropic"
	}
	if strings.HasPrefix(model, "gemini-") {
		return "gemini"
	}
	return ""
}

func fleetEndpoint(raw string, schemes ...string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && slices.Contains(schemes, u.Scheme)
}

func (b *fleetWorkerBackend) policy(params map[string]interface{}, role fleetBoardRole) ([]byte, error) {
	var permissions domain.SoulPermissionSpec
	found, err := decodeDraftSection(params, "permissions", &permissions)
	if !found || err != nil {
		return nil, fmt.Errorf("fleet-worker requires valid draft permissions")
	}
	if permissions.ApprovalPolicy != "" && permissions.ApprovalPolicy != "none" {
		return nil, fmt.Errorf("fleet-worker does not support interactive approval policies")
	}
	tools := []string{}
	settings := map[string]interface{}{}
	remotes := map[string]string{}
	for _, grant := range permissions.ToolGrants {
		if grant.MCPServer != "thete" || len(grant.Scopes) == 0 {
			return nil, fmt.Errorf("unknown fleet-worker tool grant: expected thete with named tool scopes")
		}
		for _, tool := range grant.Scopes {
			switch tool {
			case "read_file", "write_file", "git_status", "git_diff":
			case "git_commit", "git_push":
				if b.Remotes[role.GitRemote] == "" {
					return nil, fmt.Errorf("Thete Git writes require the configured remote URL")
				}
				remotes[role.GitRemote] = b.Remotes[role.GitRemote]
				settings["git"] = map[string]string{"branch": "task/*", "author_name": role.GitAuthorName, "author_email": role.GitAuthorEmail}
			case "test_run":
				if len(b.TestCommand) == 0 || !filepath.IsAbs(b.TestCommand[0]) {
					return nil, fmt.Errorf("test_run requires an operator-owned absolute test_command")
				}
				settings["test_command"] = b.TestCommand
			default:
				return nil, fmt.Errorf("unknown Thete tool %q", tool)
			}
			if role.Role != "worker" && tool != "read_file" {
				return nil, fmt.Errorf("role %s supports only read_file", role.Role)
			}
			if !slices.Contains(tools, tool) {
				tools = append(tools, tool)
			}
		}
	}
	return json.MarshalIndent(map[string]interface{}{"tools": tools, "remotes": remotes, "tool_settings": settings}, "", "  ")
}

func (b *fleetWorkerBackend) write(spec RuntimeSpec, files map[string][]byte) error {
	for _, dir := range []string{b.Root, filepath.Dir(spec.ConfigDir), spec.ConfigDir} {
		if err := ensurePrivateDirectory(dir); err != nil {
			return err
		}
	}
	mounts := []map[string]interface{}{}
	for _, name := range []string{"fleet-worker.json", "SKILL.md", "thete-policy.json"} {
		path := filepath.Join(spec.ConfigDir, name)
		if err := atomicWriteFile(path, files[name], 0600); err != nil {
			return err
		}
		mounts = append(mounts, fleetBind(path, fleetConfigMount+name))
	}
	mounts = append(mounts, fleetBind(spec.SecretFiles["signet-client-key"], fleetClientKey),
		map[string]interface{}{"type": "volume", "source": "session", "target": "/var/lib/fleet-worker"})
	labels := runtimeLabels(spec)
	for name, value := range labels {
		labels[name] = composeLiteral(value)
	}
	service := map[string]interface{}{
		"image": composeLiteral(spec.ImageDigest), "container_name": spec.ContainerName, "labels": labels,
		"user": composeLiteral(spec.User), "cpus": composeLiteral(spec.CPUs), "mem_limit": composeLiteral(spec.Memory), "pids_limit": spec.PIDsLimit,
		"entrypoint": []string{"/usr/local/bin/fleet-worker"},
		"command":    []string{"--config", fleetConfigMount + "fleet-worker.json", "--signet-client-key-file", fleetClientKey},
		"volumes":    mounts, "read_only": true, "init": true, "restart": "unless-stopped",
		"cap_drop": []string{"ALL"}, "security_opt": []string{"no-new-privileges:true"},
		"tmpfs": []string{"/tmp:rw,nosuid,size=512m"},
	}
	// JSON is valid YAML. The pinned image supplies the health check.
	return atomicWriteJSON(spec.ComposePath, map[string]interface{}{"services": map[string]interface{}{"worker": service}, "volumes": map[string]interface{}{"session": map[string]interface{}{}}}, 0600)
}

func composeLiteral(s string) string { return strings.ReplaceAll(s, "$", "$$") }

func fleetBind(source, target string) map[string]interface{} {
	return map[string]interface{}{"type": "bind", "source": composeLiteral(source), "target": target, "read_only": true,
		"bind": map[string]bool{"create_host_path": false}}
}
