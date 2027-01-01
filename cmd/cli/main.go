// Package main is the entrypoint for the Bahia CLI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip19"
	"github.com/google/uuid"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/secretstore"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/openagentsinc/bahia/pkg/client"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	outputFormat                  string
	nostrKeyFile                  string
	nostrBunkerFile               string
	nostrBunkerRelays             []string
	nostrClientKeyFile            string
	operatorRelays                []string
	operatorBootstrapRelays       []string
	operatorServicePubkey         string
	operatorServiceID             string
	operatorRootPubkey            string
	operatorIntentOrg             string
	operatorTrustedServicePubkeys []string
	operatorEncrypted             bool
	operatorResultTimeout         time.Duration
	operatorResultRetries         int
)

func main() {
	rootCmd := newRootCommand()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := rootCmd.ExecuteContext(ctx)
	// The command's result stands whether or not its signer sessions end
	// cleanly; a session that does not is reported, not hidden.
	if closeErr := cliSignerSessions.closeAll(); closeErr != nil {
		fmt.Fprintln(os.Stderr, "warning: closing the signer session:", closeErr)
	}
	if err != nil {
		var intentErr *IntentExitError
		if errors.As(err, &intentErr) {
			os.Exit(intentErr.Code)
		}
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "bahia",
		Short: "Bahia Deployment Registry CLI",
		Long:  "Command-line interface for the Bahia Nostr-Native Deployment Registry Service",
	}

	rootCmd.PersistentFlags().StringVarP(&outputFormat, "output", "o", "table", "Output format: table, json, yaml")
	rootCmd.PersistentFlags().StringVar(&nostrKeyFile, "nostr-key-file", "", "Read the Nostr private key from this file (use - for stdin; env BAHIA_NOSTR_KEY_FILE, BAHIA_NOSTR_NSEC, or BAHIA_NOSTR_PRIVATE_KEY)")
	rootCmd.PersistentFlags().StringVar(&nostrBunkerFile, "nostr-bunker-file", "", "Read the NIP-46 bunker URI from this file (env BAHIA_NOSTR_BUNKER_FILE or BAHIA_NOSTR_BUNKER_URI)")
	rootCmd.PersistentFlags().StringArrayVar(&nostrBunkerRelays, "nostr-bunker-relay", nil, "NIP-46 signer relay when it is stored separately from the bunker URI (repeatable; env BAHIA_NOSTR_BUNKER_RELAYS)")
	rootCmd.PersistentFlags().StringVar(&nostrClientKeyFile, "nostr-client-key-file", "", "Read the persistent NIP-46 client key from this file (env BAHIA_NOSTR_CLIENT_KEY_FILE or BAHIA_NOSTR_CLIENT_PRIVATE_KEY)")
	rootCmd.PersistentFlags().StringArrayVar(&operatorRelays, "relay", nil, "Nostr relay URL for signer-first operator requests (repeatable; env BAHIA_NOSTR_RELAYS)")
	rootCmd.PersistentFlags().StringArrayVar(&operatorBootstrapRelays, "bootstrap-relay", nil, "Bootstrap relay URL for trusted operator relay discovery when --relay/BAHIA_NOSTR_RELAYS are absent (repeatable; env BAHIA_NOSTR_BOOTSTRAP_RELAYS)")
	rootCmd.PersistentFlags().StringVar(&operatorIntentOrg, "org", getEnvOrDefault("BAHIA_ORG_ID", ""), "Organization UUID for signed mutation intents (env BAHIA_ORG_ID)")
	rootCmd.PersistentFlags().StringVar(&operatorServicePubkey, "service-pubkey", getEnvOrDefault("BAHIA_NOSTR_SERVICE_PUBKEY", ""), "Bahia service pubkey for intent status, run-log fetch, and single-service discovery trust (env BAHIA_NOSTR_SERVICE_PUBKEY)")
	rootCmd.PersistentFlags().StringVar(&operatorServiceID, "service-id", getEnvOrDefault("BAHIA_NOSTR_SERVICE_ID", ""), "Stable service ID for trust-epoch verification (env BAHIA_NOSTR_SERVICE_ID)")
	rootCmd.PersistentFlags().StringVar(&operatorRootPubkey, "operator-root-pubkey", getEnvOrDefault("BAHIA_NOSTR_OPERATOR_ROOT_PUBKEY", ""), "Independent operator trust root (env BAHIA_NOSTR_OPERATOR_ROOT_PUBKEY)")
	rootCmd.PersistentFlags().StringArrayVar(&operatorTrustedServicePubkeys, "trusted-service-pubkey", nil, "Trusted Bahia service pubkey for operator bootstrap discovery (repeatable; env BAHIA_NOSTR_TRUSTED_SERVICE_PUBKEYS)")
	rootCmd.PersistentFlags().BoolVar(&operatorEncrypted, "encrypted", false, "Encrypt logs run ContextVM request and response with NIP-59/NIP-44 (requires --service-pubkey)")
	rootCmd.PersistentFlags().DurationVar(&operatorResultTimeout, "result-timeout", client.DefaultOperatorResultTimeout, "Maximum time to await a 30315 intent status or logs run ContextVM result (BAHIA_RESULT_TIMEOUT for intents)")
	rootCmd.PersistentFlags().IntVar(&operatorResultRetries, "result-retries", client.DefaultOperatorResultRetries, "Number of idempotent logs run ContextVM re-publish attempts after result timeout")
	registerNostrReadFlags(rootCmd)

	// Add all command groups
	rootCmd.AddCommand(
		authCommands(),
		servicesCommands(),
		environmentsCommands(),
		stateCommands(),
		buildsCommands(),
		artifactsCommands(),
		dnsCommands(),
		deployCommands(),
		adoptCommands(),
		workersCommands(),
		logsCommands(),
		policiesCommands(),
		hiveCIPolicyCommands(),
		configCommands(),
		secretsCommands(),
		orgsCommands(),
		notificationCommands(),
		packageCommands(),
		soulFactoryCommands(),
		appCommands(),
		outboxCommands(),
		llmGatewayOwnershipCommands(),
	)
	deploymentAliases := deployCommands()
	for _, alias := range append([]*cobra.Command(nil), deploymentAliases.Commands()...) {
		if alias.Name() == "deploy" || alias.Name() == "rollback" {
			deploymentAliases.RemoveCommand(alias)
			rootCmd.AddCommand(alias)
		}
	}

	return rootCmd
}

// --- Auth Commands ---

func authCommands() *cobra.Command {
	authCmd := &cobra.Command{Use: "auth", Short: "Inspect Nostr signer identity"}

	inspectCmd := &cobra.Command{
		Use:   "inspect",
		Short: "Show the configured Nostr signer identity",
		RunE: func(cmd *cobra.Command, args []string) error {
			signer, closeSigner, err := newCLIReadSigner(cmd)
			if err != nil {
				return err
			}
			if closeSigner != nil {
				// Signer teardown is best-effort after identity inspection.
				defer func() { _ = closeSigner() }()
			}
			pubkey, err := signer.GetPublicKey(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("pubkey: %s\n", pubkey.Hex())
			fmt.Printf("npub: %s\n", nip19.EncodeNpub(pubkey))
			return nil
		},
	}

	authCmd.AddCommand(inspectCmd)
	return authCmd
}

// --- Services Commands ---

func servicesCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "services", Short: "Manage services", Aliases: []string{"svc"}}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List all services",
		RunE:  func(cmd *cobra.Command, args []string) error { return runServicesListNostr(cmd) },
	}

	getCmd := &cobra.Command{
		Use:   "get [id]",
		Short: "Get a service by ID",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runServiceGetNostr(cmd, args[0]) },
	}

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new service through a signed 30900 intent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			name, _ := cmd.Flags().GetString("name")
			orgID, _ := cmd.Flags().GetString("org")
			repoURL, _ := cmd.Flags().GetString("repo-url")
			repoSource, _ := cmd.Flags().GetString("repo-source")
			repoCoordinate, _ := cmd.Flags().GetString("repo-coordinate")
			cloneURL, _ := cmd.Flags().GetString("clone-url")
			webURL, _ := cmd.Flags().GetString("web-url")
			ciProvider, _ := cmd.Flags().GetString("ci-provider")
			ciWorkflow, _ := cmd.Flags().GetString("ci-workflow")
			artifactRepo, _ := cmd.Flags().GetString("artifact-repo")
			defaultBranch, _ := cmd.Flags().GetString("default-branch")
			runtimeType, _ := cmd.Flags().GetString("runtime-type")
			runtimeConfigFile, _ := cmd.Flags().GetString("managed-runtime-config-file")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")
			rawID, _ := cmd.Flags().GetString("id")
			id, err := cliCreateEntityID(cmd, "service", rawID)
			if err != nil {
				return err
			}
			managed, err := readManagedRuntimeConfigFile(runtimeConfigFile)
			if err != nil {
				return err
			}
			var repository *client.RepositoryRefRequest
			if repoSource != "" || repoCoordinate != "" || cloneURL != "" || webURL != "" || ciProvider != "" || ciWorkflow != "" {
				repository = &client.RepositoryRefRequest{
					Source:         repoSource,
					RepoCoordinate: repoCoordinate,
					CloneURL:       firstNonEmpty(cloneURL, repoURL),
					WebURL:         webURL,
				}
				if ciProvider != "" || ciWorkflow != "" {
					repository.CI = &client.ServiceCIConfigRequest{Provider: ciProvider, WorkflowPath: ciWorkflow}
				}
			}
			result, err := runServiceCreateIntent(cmd, client.CreateServiceNostrRequest{
				ID: id, OrgID: orgID, Name: name, RepoURL: repoURL, Repository: repository, ArtifactRepo: artifactRepo,
				DefaultBranch: defaultBranch, RuntimeType: runtimeType, ManagedRuntimeConfig: managed, IdempotencyKey: idempotencyKey,
			})
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	createCmd.Flags().String("name", "", "Service name")
	createCmd.Flags().String("org", "", "Organization UUID (required for intents)")
	createCmd.Flags().String("repo-url", "", "Repository clone URL")
	createCmd.Flags().String("repo-source", "", "Repository source, for example gitea or github")
	createCmd.Flags().String("repo-coordinate", "", "Repository coordinate for build routing, for example owner/repo")
	createCmd.Flags().String("clone-url", "", "Repository clone URL for structured repository metadata")
	createCmd.Flags().String("web-url", "", "Repository web URL")
	createCmd.Flags().String("ci-provider", "", "CI provider, for example hiveci")
	createCmd.Flags().String("ci-workflow", "", "CI workflow path")
	createCmd.Flags().String("artifact-repo", "", "Artifact repository")
	createCmd.Flags().String("default-branch", "main", "Default branch")
	createCmd.Flags().String("runtime-type", string(domain.RuntimeTypeCompose), "Runtime type: docker, compose, kubernetes")
	createCmd.Flags().String("managed-runtime-config-file", "", "Read managed_runtime_config JSON object from this file")
	createCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying the same signed intent")
	createCmd.Flags().String("id", "", cliCreateEntityIDUsage("service"))
	_ = createCmd.MarkFlagRequired("name")
	_ = createCmd.MarkFlagRequired("artifact-repo")
	_ = createCmd.MarkFlagRequired("org")

	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update a service through a signed 30900 intent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			orgID := optionalChangedStringFlag(cmd, "org")
			name := optionalChangedStringFlag(cmd, "name")
			repoURL := optionalChangedStringFlag(cmd, "repo-url")
			repoSource, _ := cmd.Flags().GetString("repo-source")
			repoCoordinate, _ := cmd.Flags().GetString("repo-coordinate")
			cloneURL, _ := cmd.Flags().GetString("clone-url")
			webURL, _ := cmd.Flags().GetString("web-url")
			ciProvider, _ := cmd.Flags().GetString("ci-provider")
			ciWorkflow, _ := cmd.Flags().GetString("ci-workflow")
			artifactRepo := optionalChangedStringFlag(cmd, "artifact-repo")
			defaultBranch := optionalChangedStringFlag(cmd, "default-branch")
			runtimeType := optionalChangedStringFlag(cmd, "runtime-type")
			runtimeConfigFile, _ := cmd.Flags().GetString("managed-runtime-config-file")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")
			managed, err := readManagedRuntimeConfigFile(runtimeConfigFile)
			if err != nil {
				return err
			}
			setEnv, _ := cmd.Flags().GetStringArray("set-env")
			unsetEnv, _ := cmd.Flags().GetStringArray("unset-env")
			adoptedEnvironment, err := environmentAssignments(setEnv)
			if err != nil {
				return err
			}
			healthCommand, _ := cmd.Flags().GetString("set-healthcheck-cmd")
			healthInterval, _ := cmd.Flags().GetString("healthcheck-interval")
			healthTimeout, _ := cmd.Flags().GetString("healthcheck-timeout")
			healthStartPeriod, _ := cmd.Flags().GetString("healthcheck-start-period")
			healthRetries, _ := cmd.Flags().GetInt("healthcheck-retries")
			adoptedHealthcheck, err := shellHealthcheck(healthCommand, healthInterval, healthTimeout, healthStartPeriod, healthRetries)
			if err != nil {
				return err
			}
			var repository *client.RepositoryRefRequest
			if cmd.Flags().Changed("repo-source") || cmd.Flags().Changed("repo-coordinate") || cmd.Flags().Changed("clone-url") || cmd.Flags().Changed("web-url") || cmd.Flags().Changed("ci-provider") || cmd.Flags().Changed("ci-workflow") {
				repository = &client.RepositoryRefRequest{
					Source:         repoSource,
					RepoCoordinate: repoCoordinate,
					CloneURL:       firstNonEmpty(cloneURL, optionalStringValue(repoURL)),
					WebURL:         webURL,
				}
				if cmd.Flags().Changed("ci-provider") || cmd.Flags().Changed("ci-workflow") {
					repository.CI = &client.ServiceCIConfigRequest{Provider: ciProvider, WorkflowPath: ciWorkflow}
				}
			}
			result, err := runServiceUpdateIntent(cmd, client.UpdateServiceNostrRequest{
				ID: serviceID, OrgID: orgID, Name: name, RepoURL: repoURL, Repository: repository, ArtifactRepo: artifactRepo,
				DefaultBranch: defaultBranch, RuntimeType: runtimeType, ManagedRuntimeConfig: managed, IdempotencyKey: idempotencyKey,
				AdoptedPublicEnvironment: adoptedEnvironment, AdoptedPublicEnvironmentRemove: unsetEnv,
				AdoptedRestart: optionalChangedStringFlag(cmd, "set-restart"), AdoptedHealthcheck: adoptedHealthcheck,
				AdoptedStopGracePeriod: optionalChangedStringFlag(cmd, "set-stop-grace"),
			})
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	updateCmd.Flags().String("service", "", "Service ID")
	updateCmd.Flags().String("org", "", "Organization ID")
	updateCmd.Flags().String("name", "", "Service name")
	updateCmd.Flags().String("repo-url", "", "Repository clone URL")
	updateCmd.Flags().String("repo-source", "", "Repository source, for example gitea or github")
	updateCmd.Flags().String("repo-coordinate", "", "Repository coordinate for build routing, for example owner/repo")
	updateCmd.Flags().String("clone-url", "", "Repository clone URL for structured repository metadata")
	updateCmd.Flags().String("web-url", "", "Repository web URL")
	updateCmd.Flags().String("ci-provider", "", "CI provider, for example hiveci")
	updateCmd.Flags().String("ci-workflow", "", "CI workflow path")
	updateCmd.Flags().String("artifact-repo", "", "Artifact repository")
	updateCmd.Flags().String("default-branch", "", "Default branch")
	updateCmd.Flags().String("runtime-type", "", "Runtime type: docker, compose, kubernetes")
	updateCmd.Flags().String("managed-runtime-config-file", "", "Read managed_runtime_config JSON object from this file")
	updateCmd.Flags().StringArray("set-env", nil, "Adopted service: set a plain environment value, KEY=VALUE (repeatable); applies with the next deployment")
	updateCmd.Flags().StringArray("unset-env", nil, "Adopted service: remove a plain environment value by KEY (repeatable)")
	updateCmd.Flags().String("set-stop-grace", "", "Adopted service: time the container is given to stop before it is killed, such as 45s; applies with the next deployment")
	updateCmd.Flags().String("set-restart", "", "Adopted service: restart policy: no, always, unless-stopped or on-failure; applies with the next deployment")
	updateCmd.Flags().String("set-healthcheck-cmd", "", "Adopted service: health check command, run in the container's shell; applies with the next deployment")
	updateCmd.Flags().String("healthcheck-interval", "", "With --set-healthcheck-cmd: time between checks, for example 30s")
	updateCmd.Flags().String("healthcheck-timeout", "", "With --set-healthcheck-cmd: time one check may take, for example 10s")
	updateCmd.Flags().String("healthcheck-start-period", "", "With --set-healthcheck-cmd: grace time after start, for example 40s")
	updateCmd.Flags().Int("healthcheck-retries", 0, "With --set-healthcheck-cmd: failures in a row before the container is unhealthy")
	updateCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying the same signed intent")
	_ = updateCmd.MarkFlagRequired("service")

	actionsCmd := serviceActionsCommands()

	cmd.AddCommand(listCmd, getCmd, createCmd, updateCmd, actionsCmd)
	directActions := serviceActionsCommands()
	for _, action := range append([]*cobra.Command(nil), directActions.Commands()...) {
		directActions.RemoveCommand(action)
		cmd.AddCommand(action)
	}
	return cmd
}

func optionalChangedStringFlag(cmd *cobra.Command, name string) *string {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	value, _ := cmd.Flags().GetString(name)
	return &value
}

func optionalStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func serviceActionsCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "actions", Short: "Direct runtime lifecycle actions"}

	deployCmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy a service directly through its resolved runtime",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			artifactID, _ := cmd.Flags().GetString("artifact")
			org, _ := cmd.Flags().GetString("org")
			key, _ := cmd.Flags().GetString("idempotency-key")
			result, err := runRuntimeIntent(cmd, org, "deploy", serviceID, envID, artifactID, key)
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	deployCmd.Flags().String("org", "", "Organization ID")
	deployCmd.Flags().String("service", "", "Service ID")
	deployCmd.Flags().String("environment", "", "Environment ID")
	deployCmd.Flags().String("artifact", "", "Artifact ID (optional; defaults to desired artifact)")
	deployCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this action")
	_ = deployCmd.MarkFlagRequired("org")
	_ = deployCmd.MarkFlagRequired("service")
	_ = deployCmd.MarkFlagRequired("environment")

	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart a service directly through its resolved runtime",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			org, _ := cmd.Flags().GetString("org")
			key, _ := cmd.Flags().GetString("idempotency-key")
			result, err := runRuntimeIntent(cmd, org, "restart", serviceID, envID, "", key)
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	restartCmd.Flags().String("org", "", "Organization ID")
	restartCmd.Flags().String("service", "", "Service ID")
	restartCmd.Flags().String("environment", "", "Environment ID")
	restartCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this action")
	_ = restartCmd.MarkFlagRequired("org")
	_ = restartCmd.MarkFlagRequired("service")
	_ = restartCmd.MarkFlagRequired("environment")

	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop a service directly through its resolved runtime",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			org, _ := cmd.Flags().GetString("org")
			key, _ := cmd.Flags().GetString("idempotency-key")
			result, err := runRuntimeIntent(cmd, org, "stop", serviceID, envID, "", key)
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	stopCmd.Flags().String("org", "", "Organization ID")
	stopCmd.Flags().String("service", "", "Service ID")
	stopCmd.Flags().String("environment", "", "Environment ID")
	stopCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this action")
	_ = stopCmd.MarkFlagRequired("org")
	_ = stopCmd.MarkFlagRequired("service")
	_ = stopCmd.MarkFlagRequired("environment")

	cmd.AddCommand(deployCmd, restartCmd, stopCmd)
	return cmd
}

// --- Environments Commands ---

func environmentsCommands() *cobra.Command {
	return newEnvironmentsCommand()
}

// --- State Commands ---

func stateCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "state", Short: "View deployment state"}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List all environment service states",
		RunE: func(cmd *cobra.Command, args []string) error {
			states, err := listCLIStates(cmd, false)
			if err != nil {
				return err
			}
			return output(states, []string{"SERVICE", "ENVIRONMENT", "DRIFT"}, func(s domain.EnvironmentServiceState) []string {
				return []string{s.ServiceID.String(), s.EnvironmentID.String(), string(s.DriftStatus)}
			})
		},
	}

	driftedCmd := &cobra.Command{
		Use:   "drifted",
		Short: "List drifted deployments",
		RunE: func(cmd *cobra.Command, args []string) error {
			states, err := listCLIStates(cmd, true)
			if err != nil {
				return err
			}
			if len(states) == 0 {
				fmt.Println("No drifted deployments found.")
				return nil
			}
			return output(states, []string{"SERVICE", "ENVIRONMENT"}, func(s domain.EnvironmentServiceState) []string {
				return []string{s.ServiceID.String(), s.EnvironmentID.String()}
			})
		},
	}

	cmd.AddCommand(listCmd, driftedCmd)
	return cmd
}

// --- Deploy Commands ---

func deployCommands() *cobra.Command {
	previewCmd := &cobra.Command{
		Use:   "preview",
		Short: "Preview a managed desired state",
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			deploymentUnitID, _ := cmd.Flags().GetString("deployment-unit")
			artifactID, _ := cmd.Flags().GetString("artifact")
			runtimeConfigFile, _ := cmd.Flags().GetString("managed-runtime-config-file")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")
			runtimeConfig, err := readJSONObjectFile(runtimeConfigFile)
			if err != nil {
				return err
			}
			compact, _ := cmd.Flags().GetBool("compact")
			result, err := runDeploymentPreviewIntent(cmd, client.DeploymentPreviewNostrRequest{
				ServiceID:            serviceID,
				EnvironmentID:        envID,
				DeploymentUnitID:     deploymentUnitID,
				ArtifactID:           artifactID,
				ManagedRuntimeConfig: runtimeConfig,
				Compact:              compact,
				IdempotencyKey:       idempotencyKey,
			})
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				return outputSingle(result)
			}
			hash, _ := result["desired_state_hash"].(string)
			if hash != "" {
				fmt.Printf("✓ Deployment preview ready: %s\n", hash)
			} else {
				fmt.Println("✓ Deployment preview ready")
			}
			if summary, ok := result["desired_state_summary"].(map[string]any); ok {
				fmt.Printf("  Image:       %v\n", summary["image_ref"])
				fmt.Printf("  Ports:       %v\n", summary["ports_count"])
				fmt.Printf("  Volumes:     %v\n", summary["volumes_count"])
				fmt.Printf("  Env Keys:    %v\n", summary["env_key_count"])
				if hostname, ok := summary["public_route_hostname"].(string); ok {
					fmt.Printf("  Public Route: %s\n", hostname)
				}
			}
			if policy, ok := result["policy"].(map[string]any); ok {
				if allowed, _ := policy["allowed"].(bool); allowed {
					fmt.Println("  Policy:      allowed")
				} else {
					fmt.Printf("  Policy:      blocked (%v warnings, %v blockers)\n", policy["warnings"], policy["blockers"])
				}
			}
			if truncated, _ := result["plan_truncated"].(bool); truncated {
				fmt.Println("  Plan:        bounded public summary; use hash to approve the full state")
			}

			return nil
		},
	}
	previewCmd.Flags().String("service", "", "Service ID")
	previewCmd.Flags().String("environment", "", "Environment ID")
	previewCmd.Flags().String("deployment-unit", "", "Deployment unit ID for explicit-unit deployments")
	previewCmd.Flags().String("artifact", "", "Artifact ID")
	previewCmd.Flags().String("managed-runtime-config-file", "", "Read managed_runtime_config JSON object from this file")
	previewCmd.Flags().String("idempotency-key", "", "Optional retry idempotency key")
	previewCmd.Flags().Bool("compact", false, "Return a compact reviewed hash plus structural summary for cases where the full preview is too large to deliver over relays")
	_ = previewCmd.MarkFlagRequired("service")
	_ = previewCmd.MarkFlagRequired("environment")
	_ = previewCmd.MarkFlagRequired("artifact")
	_ = previewCmd.MarkFlagRequired("managed-runtime-config-file")

	deployCmd := &cobra.Command{
		Use:   "deploy",
		Short: "Create a deployment intent",
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			deploymentUnitID, _ := cmd.Flags().GetString("deployment-unit")
			artifactID, _ := cmd.Flags().GetString("artifact")
			expectedDesiredStateHash, _ := cmd.Flags().GetString("expected-desired-state-hash")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")

			org, _ := cmd.Flags().GetString("org")
			result, err := runDeploymentCreateIntent(cmd, org, client.DeploymentIntentNostrRequest{
				ServiceID:                serviceID,
				EnvironmentID:            envID,
				DeploymentUnitID:         deploymentUnitID,
				ArtifactID:               artifactID,
				ExpectedDesiredStateHash: expectedDesiredStateHash,
				IdempotencyKey:           idempotencyKey,
			})
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				return outputSingle(result)
			}
			if result.IntentID != "" {
				fmt.Printf("✓ Deployment intent submitted: %s (status: %s)\n", result.IntentID, firstNonEmpty(result.Status, "submitted"))
			} else {
				fmt.Printf("✓ Deployment intent submitted (status: %s)\n", firstNonEmpty(result.Status, "submitted"))
			}
			return nil
		},
	}
	deployCmd.Flags().String("org", "", "Organization ID")
	deployCmd.Flags().String("service", "", "Service ID")
	deployCmd.Flags().String("environment", "", "Environment ID")
	deployCmd.Flags().String("deployment-unit", "", "Deployment unit ID for explicit-unit deployments")
	deployCmd.Flags().String("artifact", "", "Artifact ID")
	deployCmd.Flags().String("expected-desired-state-hash", "", "Expected managed desired-state hash from a reviewed deploy preview")
	deployCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this deployment")
	_ = deployCmd.MarkFlagRequired("org")
	_ = deployCmd.MarkFlagRequired("service")
	_ = deployCmd.MarkFlagRequired("environment")
	_ = deployCmd.MarkFlagRequired("artifact")

	routeAttachCmd := &cobra.Command{
		Use:   "route-attach",
		Short: "Attach a signed public route without redeploying the service artifact",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			unitID, _ := cmd.Flags().GetString("deployment-unit")
			hostname, _ := cmd.Flags().GetString("hostname")
			upstreamScheme, _ := cmd.Flags().GetString("upstream-scheme")
			upstreamPort, _ := cmd.Flags().GetInt("upstream-port")
			healthPath, _ := cmd.Flags().GetString("health-path")
			tlsMode, _ := cmd.Flags().GetString("tls")
			internal, _ := cmd.Flags().GetBool("internal")
			var internalOverride *bool
			if cmd.Flags().Changed("internal") {
				internalOverride = &internal
			}
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")
			expectedUpdatedAt, _ := cmd.Flags().GetString("expected-updated-at")
			result, err := runRouteAttachIntent(cmd, client.RouteAttachRequest{
				ServiceID:        serviceID,
				EnvironmentID:    envID,
				DeploymentUnitID: unitID,
				PublicRoute: domain.PublicRouteRequest{
					Hostname: hostname, UpstreamScheme: upstreamScheme, UpstreamPort: upstreamPort,
					HealthPath: healthPath, TLS: tlsMode,
				},
				Internal:          internalOverride,
				ExpectedUpdatedAt: expectedUpdatedAt,
				IdempotencyKey:    idempotencyKey,
			})
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				return outputSingle(result)
			}
			fmt.Printf("✓ Public route attachment submitted: %s (status: %s)\n", result.IntentID, firstNonEmpty(result.Status, "submitted"))
			return nil
		},
	}
	routeAttachCmd.Flags().String("service", "", "Existing deployed service ID")
	routeAttachCmd.Flags().String("environment", "", "Environment ID")
	routeAttachCmd.Flags().String("deployment-unit", "", "Deployment unit ID")
	routeAttachCmd.Flags().String("hostname", "", "Managed public hostname")
	routeAttachCmd.Flags().String("upstream-scheme", "http", "Upstream scheme (http)")
	routeAttachCmd.Flags().Int("upstream-port", 0, "Existing service upstream port")
	routeAttachCmd.Flags().String("health-path", "", "HTTPS verification health path")
	routeAttachCmd.Flags().String("tls", "managed", "TLS mode (managed)")
	routeAttachCmd.Flags().Bool("internal", true, "Automatically attach configured internal HTTPS routing; set --internal=false to opt out")
	routeAttachCmd.Flags().String("expected-updated-at", "", "Optional current deployment revision (RFC3339) for compare-and-set")
	routeAttachCmd.Flags().String("idempotency-key", "", "Optional retry idempotency key")
	for _, flag := range []string{"service", "environment", "deployment-unit", "hostname", "upstream-port", "health-path"} {
		_ = routeAttachCmd.MarkFlagRequired(flag)
	}

	rollbackCmd := &cobra.Command{
		Use:   "rollback",
		Short: "Roll back a deployment",
		RunE: func(cmd *cobra.Command, args []string) error {
			serviceID, _ := cmd.Flags().GetString("service")
			envID, _ := cmd.Flags().GetString("environment")
			unitID, _ := cmd.Flags().GetString("deployment-unit")
			targetArtifactID, _ := cmd.Flags().GetString("target-artifact")
			supersedesIntentID, _ := cmd.Flags().GetString("supersedes-intent")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")

			org, _ := cmd.Flags().GetString("org")
			result, err := runDeploymentRollbackIntent(cmd, org, client.RollbackDeploymentNostrRequest{
				ServiceID:          serviceID,
				EnvironmentID:      envID,
				DeploymentUnitID:   unitID,
				TargetArtifactID:   targetArtifactID,
				SupersedesIntentID: supersedesIntentID,
				IdempotencyKey:     idempotencyKey,
			})
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				return outputSingle(result)
			}
			if result.IntentID != "" {
				fmt.Printf("✓ Rollback intent submitted: %s\n", result.IntentID)
			} else {
				fmt.Println("✓ Rollback intent submitted")
			}
			return nil
		},
	}
	rollbackCmd.Flags().String("org", "", "Organization ID")
	rollbackCmd.Flags().String("service", "", "Service ID")
	rollbackCmd.Flags().String("environment", "", "Environment ID")
	rollbackCmd.Flags().String("deployment-unit", "", "Deployment unit ID (required for explicit-unit intents)")
	rollbackCmd.Flags().String("target-artifact", "", "Previously healthy artifact ID to restore")
	rollbackCmd.Flags().String("supersedes-intent", "", "Current deployed intent ID being superseded")
	rollbackCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this rollback")
	_ = rollbackCmd.MarkFlagRequired("org")
	_ = rollbackCmd.MarkFlagRequired("service")
	_ = rollbackCmd.MarkFlagRequired("environment")
	_ = rollbackCmd.MarkFlagRequired("target-artifact")
	_ = rollbackCmd.MarkFlagRequired("supersedes-intent")

	approvalCommand := func(name, decision, short string) *cobra.Command {
		cmd := &cobra.Command{
			Use:   name,
			Short: short,
			RunE: func(cmd *cobra.Command, args []string) error {
				intentID, _ := cmd.Flags().GetString("intent")
				idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")

				org, _ := cmd.Flags().GetString("org")
				revision, _ := cmd.Flags().GetString("expected-updated-at")
				result, err := runDeploymentDecisionIntent(cmd, org, client.DeploymentApprovalNostrRequest{
					IntentID:       intentID,
					Decision:       decision,
					IdempotencyKey: idempotencyKey,
				}, revision)
				if err != nil {
					return err
				}
				if outputFormat != "table" {
					return outputSingle(result)
				}
				if result.IntentID != "" {
					fmt.Printf("✓ Deployment intent %s submitted: %s (status: %s)\n", decision, result.IntentID, firstNonEmpty(result.Status, "submitted"))
				} else {
					fmt.Printf("✓ Deployment intent %s submitted (status: %s)\n", decision, firstNonEmpty(result.Status, "submitted"))
				}
				return nil
			},
		}
		cmd.Flags().String("org", "", "Organization ID")
		cmd.Flags().String("intent", "", "Deployment intent ID")
		cmd.Flags().String("expected-updated-at", "", "Expected canonical deployment revision (RFC3339)")
		cmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this decision")
		_ = cmd.MarkFlagRequired("org")
		_ = cmd.MarkFlagRequired("intent")
		_ = cmd.MarkFlagRequired("expected-updated-at")
		return cmd
	}

	deploymentsCmd := &cobra.Command{
		Use:   "deployments",
		Short: "Deployment commands",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	deploymentsCmd.AddCommand(
		previewCmd,
		deployCmd,
		routeAttachCmd,
		rollbackCmd,
		approvalCommand("approve", "approve", "Approve a pending deployment intent"),
		approvalCommand("reject", "reject", "Reject a pending deployment intent"),
	)
	return deploymentsCmd
}

// --- Adoption Commands ---

func adoptCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "adopt", Short: "Scan and import existing Docker workloads"}

	var scanTargets []string
	var scanEnvironments []string
	var scanOffset, scanLimit int
	scanCmd := &cobra.Command{
		Use:   "scan",
		Short: "Preview adoptable containers from Docker targets",
		RunE: func(cmd *cobra.Command, args []string) error {
			targets, err := parseAdoptionTargets(scanTargets, scanEnvironments)
			if err != nil {
				return err
			}
			retryKey, _ := cmd.Flags().GetString("idempotency-key")
			previews, err := runAdoptionScanIntent(cmd, client.AdoptionScanRequest{Targets: targets, Offset: scanOffset, Limit: scanLimit, IdempotencyKey: retryKey})
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				return outputJSONorYAML(previews)
			}
			rows := flattenAdoptionPreviewRows(previews)
			return output(rows, []string{"TARGET", "CONTAINER", "SERVICE", "IMAGE", "ADOPTABLE", "WARNINGS", "STATUS"}, func(row adoptionPreviewRow) []string {
				return []string{row.Target, row.Container, row.Service, row.Image, row.Adoptable, row.Warnings, row.Status}
			})
		},
	}
	scanCmd.Flags().StringArrayVar(&scanTargets, "target", nil, "Server-managed endpoint target as endpointRef or alias=endpointRef (repeatable)")
	scanCmd.Flags().StringArrayVar(&scanEnvironments, "environment", nil, "Environment name as alias=environmentName (repeatable)")
	scanCmd.Flags().IntVar(&scanOffset, "offset", 0, "Finding offset for a bounded scan page")
	scanCmd.Flags().IntVar(&scanLimit, "limit", 20, "Maximum findings in the status page (1-100)")
	scanCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for safe scan replay")

	var importTargets []string
	var importEnvironments []string
	var importSelections []string
	var importServiceIDs []string
	var importEnvironmentIDs []string
	var importAll bool
	var importOrgID string
	var importNonSecretEnv []string
	var importSecretRefs []string
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import selected or all discovered containers into Bahia",
		RunE: func(cmd *cobra.Command, args []string) error {
			targets, err := parseAdoptionTargets(importTargets, importEnvironments)
			if err != nil {
				return err
			}
			selections, err := parseAdoptionSelections(importSelections)
			if err != nil {
				return err
			}
			if importAll || len(selections) == 0 {
				return fmt.Errorf("signed import requires --select for every workload; --all cannot carry fixed author IDs")
			}
			if err := assignAdoptionImportIDs(targets, selections, importEnvironmentIDs, importServiceIDs); err != nil {
				return err
			}
			secretRefs, err := parseAdoptionSecretRefs(importSecretRefs)
			if err != nil {
				return err
			}
			retryKey, _ := cmd.Flags().GetString("idempotency-key")
			req := client.AdoptionImportRequest{Targets: targets, Selections: selections, ImportAll: importAll, OrgID: strings.TrimSpace(importOrgID), IdempotencyKey: retryKey, NonSecretEnvKeys: importNonSecretEnv, SecretRefs: secretRefs}
			result, err := runAdoptionImportIntent(cmd, req)
			if err != nil {
				return err
			}
			return outputSingle(result)
		},
	}
	importCmd.Flags().StringArrayVar(&importTargets, "target", nil, "Server-managed endpoint target as endpointRef or alias=endpointRef (repeatable)")
	importCmd.Flags().StringArrayVar(&importEnvironments, "environment", nil, "Environment name as alias=environmentName (repeatable)")
	importCmd.Flags().StringArrayVar(&importSelections, "select", nil, "Container selection as alias/containerID[=serviceName] (repeatable)")
	importCmd.Flags().StringArrayVar(&importServiceIDs, "service-id", nil, "Author-minted UUIDv7 as alias/containerID=uuid (repeatable; keep fixed on retries)")
	importCmd.Flags().StringArrayVar(&importEnvironmentIDs, "environment-id", nil, "Author-minted UUIDv7 as alias=uuid (repeatable; keep fixed on retries)")
	importCmd.Flags().BoolVar(&importAll, "all", false, "Unsupported for signed import; scan and select each workload with fixed IDs")
	importCmd.Flags().StringArrayVar(&importNonSecretEnv, "non-secret-env", nil, "Environment key that is not a secret despite its name (repeatable); adoption keeps it instead of refusing the container")
	importCmd.Flags().StringArrayVar(&importSecretRefs, "secret-ref", nil, "Imported Signet credential as KEY=credential-id:version (repeatable); adopted secrets contain references only")
	importCmd.Flags().StringVar(&importOrgID, "org", "", "Organization UUID for imported services and environments")
	importCmd.Flags().String("idempotency-key", "", "Explicit UUIDv7 intent ID for retrying this import")

	cmd.AddCommand(scanCmd, importCmd)
	return cmd
}

func parseAdoptionSecretRefs(args []string) (map[string]domain.SecretCredentialRef, error) {
	refs := make(map[string]domain.SecretCredentialRef, len(args))
	for _, arg := range args {
		key, rest, ok := strings.Cut(arg, "=")
		id, versionText, hasVersion := strings.Cut(rest, ":")
		if !ok || !hasVersion || key == "" || id == "" || strings.Contains(versionText, ":") || strings.TrimSpace(key) != key || strings.ContainsAny(key, "=\x00\r\n") {
			return nil, fmt.Errorf("--secret-ref must be KEY=credential-id:version")
		}
		if _, exists := refs[key]; exists {
			return nil, fmt.Errorf("--secret-ref repeats key %s", key)
		}
		version, err := strconv.Atoi(versionText)
		if err != nil || version < 1 {
			return nil, fmt.Errorf("--secret-ref %s needs a positive version", key)
		}
		ref := domain.SecretCredentialRef{Store: secretstore.BackendSignet, CredentialID: id, Version: version}
		if err := service.ValidateAdoptionCredentialRef(ref); err != nil {
			return nil, fmt.Errorf("--secret-ref %s has an invalid credential reference", key)
		}
		refs[key] = ref
	}
	return refs, nil
}

type adoptionPreviewRow struct {
	Target    string
	Container string
	Service   string
	Image     string
	Adoptable string
	Warnings  string
	Status    string
}

func flattenAdoptionPreviewRows(previews *adoptionScanStatus) []adoptionPreviewRow {
	rows := make([]adoptionPreviewRow, 0, len(previews.Findings))
	for _, finding := range previews.Findings {
		row := adoptionPreviewRow{
			Target: finding.TargetName, Container: firstNonEmpty(finding.ContainerName, finding.ContainerID),
			Service: finding.ProposedServiceName, Image: finding.ImageRef,
			Adoptable: "no", Warnings: fmt.Sprint(finding.WarningsCount),
		}
		if finding.Adoptable {
			row.Adoptable = "yes"
		}
		if finding.ScanFailed {
			row.Status = "scan failed"
		} else if finding.ItemTruncated {
			row.Status = "truncated"
		}
		rows = append(rows, row)
	}
	return rows
}

func parseAdoptionTargets(targetFlags, environmentFlags []string) ([]client.AdoptionTarget, error) {
	environments := map[string]string{}
	for _, raw := range environmentFlags {
		alias, envName, err := parseKeyValueFlag(raw, "environment")
		if err != nil {
			return nil, err
		}
		alias = normalizeAdoptionFlagName(alias)
		envName = normalizeAdoptionFlagName(envName)
		if alias == "" || envName == "" {
			return nil, fmt.Errorf("environment must contain a valid alias and environment name")
		}
		environments[alias] = envName
	}
	if len(targetFlags) == 0 {
		return nil, fmt.Errorf("at least one --target endpointRef is required")
	}
	targets := make([]client.AdoptionTarget, 0, len(targetFlags))
	seen := map[string]struct{}{}
	for _, raw := range targetFlags {
		aliasRaw := strings.TrimSpace(raw)
		endpointRef := aliasRaw
		if before, after, ok := strings.Cut(aliasRaw, "="); ok {
			aliasRaw = strings.TrimSpace(before)
			endpointRef = strings.TrimSpace(after)
		}
		alias := normalizeAdoptionFlagName(aliasRaw)
		if alias == "" || endpointRef == "" {
			return nil, fmt.Errorf("target must be endpointRef or alias=endpointRef")
		}
		if _, ok := seen[alias]; ok {
			return nil, fmt.Errorf("duplicate target alias %q", alias)
		}
		seen[alias] = struct{}{}
		targets = append(targets, client.AdoptionTarget{Name: alias, EndpointRef: endpointRef, EnvironmentName: environments[alias]})
	}
	for alias := range environments {
		if _, ok := seen[alias]; !ok {
			return nil, fmt.Errorf("environment alias %q has no matching target", alias)
		}
	}
	return targets, nil
}

func parseAdoptionSelections(selectionFlags []string) ([]client.AdoptionSelection, error) {
	selections := make([]client.AdoptionSelection, 0, len(selectionFlags))
	seen := map[string]struct{}{}
	for _, raw := range selectionFlags {
		selection := strings.TrimSpace(raw)
		if selection == "" {
			return nil, fmt.Errorf("select value cannot be empty")
		}
		serviceName := ""
		if before, after, ok := strings.Cut(selection, "="); ok {
			selection = strings.TrimSpace(before)
			serviceName = normalizeAdoptionFlagName(after)
			if serviceName == "" {
				return nil, fmt.Errorf("select service name override cannot be empty or invalid")
			}
		}
		alias, containerID, ok := strings.Cut(selection, "/")
		alias = normalizeAdoptionFlagName(alias)
		containerID = strings.TrimSpace(containerID)
		if !ok || alias == "" || containerID == "" {
			return nil, fmt.Errorf("select must be alias/containerID or alias/containerID=serviceName")
		}
		key := alias + "/" + containerID
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("duplicate selection %q", key)
		}
		seen[key] = struct{}{}
		selections = append(selections, client.AdoptionSelection{TargetName: alias, ContainerID: containerID, ServiceNameOverride: serviceName})
	}
	return selections, nil
}

var invalidAdoptionFlagNameChars = regexp.MustCompile(`[^a-z0-9-]+`)

func normalizeAdoptionFlagName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = invalidAdoptionFlagNameChars.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-")
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	return name
}

func parseKeyValueFlag(raw, flagName string) (string, string, error) {
	key, value, ok := strings.Cut(strings.TrimSpace(raw), "=")
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if !ok || key == "" || value == "" {
		return "", "", fmt.Errorf("%s must be alias=value", flagName)
	}
	return key, value, nil
}

func outputJSONorYAML(v any) error {
	if outputFormat == "yaml" {
		return outputYAML(v)
	}
	return outputJSON(v)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// --- Workers Commands ---

func workersCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "workers", Short: "Manage Loom workers"}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List discovered workers",
		RunE: func(cmd *cobra.Command, args []string) error {
			workers, err := listCLIWorkers(cmd)
			if err != nil {
				return err
			}
			return renderWorkers(workers)

		},
	}

	showCmd := &cobra.Command{
		Use:   "show [pubkey]",
		Short: "Show worker details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			worker, err := getCLIWorker(cmd, args[0])
			if err != nil {
				return err
			}
			return outputSingle(worker)

		},
	}

	cmd.AddCommand(listCmd, showCmd, workersCleanupOrphansCommand())
	cmd.AddCommand(workerIntentCommands()...)
	return cmd
}

// --- Logs Commands ---

type cliRunLogs struct {
	RunID    string `json:"run_id"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode *int   `json:"exit_code"`
	Duration string `json:"duration"`
}

func logsCommands() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "View deployment and container logs",
	}

	runLogsCmd := &cobra.Command{
		Use:   "run [run-id]",
		Short: "Get logs for a completed deployment run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tail, _ := cmd.Flags().GetInt("tail")
			stream, _ := cmd.Flags().GetString("stream")

			result := &struct {
				Logs cliRunLogs `json:"logs"`
			}{}
			err := fetchCLIRunLogs(cmd, args[0], tail, stream, result)
			logs := &result.Logs
			if err != nil {
				return err
			}

			if outputFormat != "table" {
				return outputSingle(logs)
			}

			if logs.Stdout != "" {
				fmt.Println("=== STDOUT ===")
				fmt.Println(logs.Stdout)
			}
			if logs.Stderr != "" {
				fmt.Println("=== STDERR ===")
				fmt.Println(logs.Stderr)
			}
			if logs.ExitCode != nil {
				fmt.Printf("\nExit code: %d\n", *logs.ExitCode)
			}
			if logs.Duration != "" {
				fmt.Printf("Duration: %s\n", logs.Duration)
			}
			return nil
		},
	}
	runLogsCmd.Flags().Int("tail", 0, "Number of lines from end (0 = all)")
	runLogsCmd.Flags().String("stream", "", "Stream filter: stdout, stderr, or merged")

	cmd.AddCommand(runLogsCmd)
	return cmd
}

// --- Policies Commands ---

func policiesCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "policies", Short: "Manage deployment policies"}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List all policies",
		RunE: func(cmd *cobra.Command, args []string) error {
			policies, err := listCLIPolicies(cmd)
			if err != nil {
				return err
			}
			return output(policies, []string{"ID", "NAME", "ENFORCEMENT", "ENABLED"}, func(p domain.DeploymentPolicy) []string {
				enabled := "no"
				if p.Enabled {
					enabled = "yes"
				}
				return []string{p.ID.String(), p.Name, string(p.Enforcement), enabled}
			})
		},
	}

	getCmd := &cobra.Command{
		Use:   "get [id]",
		Short: "Get a policy by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			policy, err := getCLIPolicy(cmd, args[0])
			if err != nil {
				return err
			}
			return outputSingle(policy)
		},
	}

	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Publish a signed PolicyCreate request (kind 5986)",
		RunE: func(cmd *cobra.Command, args []string) error {
			name, _ := cmd.Flags().GetString("name")
			envIDRaw, _ := cmd.Flags().GetString("environment")
			enforcement, _ := cmd.Flags().GetString("enforcement")
			rulesJSON, _ := cmd.Flags().GetString("rules")
			idempotencyKey, _ := cmd.Flags().GetString("idempotency-key")

			rules, err := parsePolicyRulesJSON(rulesJSON)
			if err != nil {
				return err
			}
			var envID *uuid.UUID
			if strings.TrimSpace(envIDRaw) != "" {
				parsed, err := uuid.Parse(strings.TrimSpace(envIDRaw))
				if err != nil {
					return fmt.Errorf("invalid environment UUID: %w", err)
				}
				envID = &parsed
			}
			policyID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			content := map[string]interface{}{"id": policyID.String(), "name": name, "rules": rules, "enforcement": enforcement, "enabled": true}
			if envID != nil {
				content["environment_id"] = envID.String()
			}
			intentID, err := publishMutationIntent(cmd, "policy", "create", policyID.String(), "", idempotencyKey, content)
			if err != nil {
				return err
			}
			return outputSingle(map[string]string{"intent_id": intentID, "policy_id": policyID.String()})
		},
	}
	createCmd.Flags().String("name", "", "Policy name")
	createCmd.Flags().String("environment", "", "Environment ID (optional)")
	createCmd.Flags().String("enforcement", "warn", "Enforcement: warn, block")
	createCmd.Flags().String("rules", "[]", "Policy rules as JSON array")
	createCmd.Flags().String("idempotency-key", "", "Optional Nostr d tag for idempotency/correlation")
	_ = createCmd.MarkFlagRequired("name")

	cmd.AddCommand(listCmd, getCmd, createCmd)
	return cmd
}

func parsePolicyRulesJSON(raw string) ([]domain.PolicyRule, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("rules JSON is required")
	}
	var rules []domain.PolicyRule
	if err := json.Unmarshal([]byte(raw), &rules); err == nil {
		if len(rules) == 0 {
			return nil, fmt.Errorf("at least one policy rule is required")
		}
		return rules, nil
	}
	var single domain.PolicyRule
	if err := json.Unmarshal([]byte(raw), &single); err != nil {
		return nil, fmt.Errorf("invalid rules JSON: %w", err)
	}
	if single.Type == "" {
		return nil, fmt.Errorf("policy rule type is required")
	}
	return []domain.PolicyRule{single}, nil
}

// --- Secrets Commands ---

func secretsCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "secrets", Short: "Manage service secrets"}

	listCmd := &cobra.Command{
		Use:   "list [service-id]",
		Short: "List secrets for a service",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return listCLISecrets(cmd, args[0]) },
	}

	var credentialID string
	var credentialVersion int
	setCmd := &cobra.Command{
		Use:   "set [service-id] [name]",
		Short: "Set a secret to a credential in the secret store",
		Long: "Point a secret at a credential in the daemon's secret store. Import the value first " +
			"(signetctl import-credential <owner> --type credential --label <org-id>/<service-id>/<name> --stdin), " +
			"then pass --credential-id and --credential-version: the intent carries only the reference, " +
			"never the value. Re-run with the new version after rotating the credential.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			envID, _ := cmd.Flags().GetString("environment")
			ref := domain.SecretCredentialRef{Store: secretstore.BackendSignet, CredentialID: credentialID, Version: credentialVersion}
			if err := secretstore.ValidateRef(ref); err != nil {
				return fmt.Errorf("--credential-id and --credential-version: %w", err)
			}
			return runSecretSetIntent(cmd, args[0], args[1], envID, ref)
		},
	}
	setCmd.Flags().String("environment", "", "Environment ID (optional, for env-specific secret)")
	setCmd.Flags().StringVar(&credentialID, "credential-id", "", "Signet credential id (cred_...) holding the value; the intent carries only this reference")
	setCmd.Flags().IntVar(&credentialVersion, "credential-version", 0, "Signet credential version the secret is pinned to")
	_ = setCmd.MarkFlagRequired("credential-id")
	_ = setCmd.MarkFlagRequired("credential-version")

	deleteCmd := &cobra.Command{
		Use:   "delete [service-id] [secret-id]",
		Short: "Delete a secret",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSecretDeleteIntent(cmd, args[0], args[1])
		},
	}

	cmd.AddCommand(listCmd, setCmd, deleteCmd)
	return cmd
}

// --- Orgs Commands ---

func orgsCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "orgs", Short: "Manage organizations"}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List your organizations",
		RunE:  func(cmd *cobra.Command, _ []string) error { return listCLIOrgs(cmd) },
	}

	getCmd := &cobra.Command{
		Use:   "get [id-or-name]",
		Short: "Get an organization",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return getCLIOrg(cmd, args[0]) },
	}

	createCmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create an organization",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			displayName, _ := cmd.Flags().GetString("display-name")
			if displayName == "" {
				displayName = args[0]
			}
			orgID, err := uuid.NewV7()
			if err != nil {
				return err
			}
			intentID, err := publishMutationIntentForOrg(cmd, "org", "create", orgID.String(), "", "", orgID.String(), map[string]interface{}{
				"id": orgID.String(), "name": args[0], "display_name": displayName,
			})
			if err != nil {
				return err
			}
			return outputSingle(map[string]string{"intent_id": intentID, "org_id": orgID.String()})
		},
	}
	createCmd.Flags().String("display-name", "", "Display name")

	// Members subcommand
	membersCmd := &cobra.Command{Use: "members", Short: "Manage organization members"}

	membersListCmd := &cobra.Command{
		Use:   "list [org-id]",
		Short: "List organization members",
		Args:  cobra.ExactArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return listCLIOrgMembers(cmd, args[0]) },
	}

	membersAddCmd := &cobra.Command{
		Use:   "add [org-id] [pubkey]",
		Short: "Add a member to an organization",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			role, _ := cmd.Flags().GetString("role")
			if _, err := uuid.Parse(args[0]); err != nil {
				return fmt.Errorf("invalid org ID: %w", err)
			}
			if _, err := nostr.PubKeyFromHex(args[1]); err != nil {
				return fmt.Errorf("invalid member pubkey: %w", err)
			}
			if !validCLIOrgRole(domain.Role(role)) {
				return fmt.Errorf("invalid member role %q", role)
			}
			coordinate := "org:member:" + args[0] + ":" + args[1]
			intentID, err := publishMutationIntentForOrg(cmd, "org", "create", coordinate, "bahia.intent.org-member.v1", "", args[0], map[string]interface{}{
				"pubkey": args[1], "role": role,
			})
			if err != nil {
				return err
			}
			return outputSingle(map[string]string{"intent_id": intentID, "coordinate": coordinate})
		},
	}
	membersAddCmd.Flags().String("role", "viewer", "Role: viewer, deployer, admin, owner")

	membersRemoveCmd := &cobra.Command{
		Use:   "remove [org-id] [pubkey]",
		Short: "Remove a member from an organization",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := uuid.Parse(args[0]); err != nil {
				return fmt.Errorf("invalid org ID: %w", err)
			}
			if _, err := nostr.PubKeyFromHex(args[1]); err != nil {
				return fmt.Errorf("invalid member pubkey: %w", err)
			}
			coordinate := "org:member:" + args[0] + ":" + args[1]
			intentID, err := publishMutationIntentForOrg(cmd, "org", "delete", coordinate, "bahia.intent.org-member.v1", "", args[0], map[string]interface{}{"pubkey": args[1]})
			if err != nil {
				return err
			}
			return outputSingle(map[string]string{"intent_id": intentID, "coordinate": coordinate})
		},
	}

	membersCmd.AddCommand(membersListCmd, membersAddCmd, membersRemoveCmd)
	deleteCmd := &cobra.Command{Use: "delete [org-id]", Short: "Delete an organization", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		id, err := uuid.Parse(args[0])
		if err != nil || id == uuid.Nil {
			return fmt.Errorf("org ID must be a non-nil UUID")
		}
		intentID, err := publishMutationIntentForOrg(cmd, "org", "delete", id.String(), "", "", id.String(), map[string]interface{}{"id": id.String()})
		if err != nil {
			return err
		}
		return outputSingle(map[string]string{"intent_id": intentID, "org_id": id.String()})
	}}
	invitesCmd := &cobra.Command{Use: "invites", Short: "Manage organization invitations"}
	inviteCreateCmd := &cobra.Command{Use: "create [org-id] [pubkey]", Short: "Invite a member", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := uuid.Parse(args[0])
		if err != nil || orgID == uuid.Nil {
			return fmt.Errorf("org ID must be a non-nil UUID")
		}
		if _, err := nostr.PubKeyFromHex(args[1]); err != nil {
			return fmt.Errorf("invalid invitee pubkey: %w", err)
		}
		role, _ := cmd.Flags().GetString("role")
		if !validCLIOrgRole(domain.Role(role)) {
			return fmt.Errorf("invalid invite role %q", role)
		}
		expiresIn, _ := cmd.Flags().GetInt("expires-in")
		if expiresIn <= 0 {
			return fmt.Errorf("expires-in must be positive")
		}
		inviteID, err := uuid.NewV7()
		if err != nil {
			return err
		}
		intentID, err := publishMutationIntentForOrg(cmd, "org", "create", inviteID.String(), "bahia.intent.org-invite.v1", "", orgID.String(), map[string]interface{}{"id": inviteID.String(), "pubkey": args[1], "role": role, "expires_in": expiresIn})
		if err != nil {
			return err
		}
		return outputSingle(map[string]string{"intent_id": intentID, "invite_id": inviteID.String()})
	}}
	inviteCreateCmd.Flags().String("role", "viewer", "Invite role")
	inviteCreateCmd.Flags().Int("expires-in", 72, "Invite expiry in hours")
	inviteDeleteCmd := &cobra.Command{Use: "delete [org-id] [invite-id]", Short: "Revoke an invitation", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		orgID, err := uuid.Parse(args[0])
		if err != nil || orgID == uuid.Nil {
			return fmt.Errorf("org ID must be a non-nil UUID")
		}
		inviteID, err := uuid.Parse(args[1])
		if err != nil || inviteID == uuid.Nil {
			return fmt.Errorf("invite ID must be a non-nil UUID")
		}
		intentID, err := publishMutationIntentForOrg(cmd, "org", "delete", inviteID.String(), "bahia.intent.org-invite.v1", "", orgID.String(), map[string]interface{}{"id": inviteID.String()})
		if err != nil {
			return err
		}
		return outputSingle(map[string]string{"intent_id": intentID, "invite_id": inviteID.String()})
	}}
	invitesCmd.AddCommand(inviteCreateCmd, inviteDeleteCmd)
	cmd.AddCommand(listCmd, getCmd, createCmd, deleteCmd, membersCmd, invitesCmd)
	return cmd
}

// --- Output Helpers ---

func output[T any](items []T, headers []string, rowFn func(T) []string) error {
	switch outputFormat {
	case "json":
		return outputJSON(items)
	case "yaml":
		return outputYAML(items)
	default:
		return outputTable(items, headers, rowFn)
	}
}

func outputSingle(item any) error {
	switch outputFormat {
	case "json":
		return outputJSON(item)
	case "yaml":
		return outputYAML(item)
	default:
		return outputJSON(item) // Default to JSON for single items
	}
}

func outputTable[T any](items []T, headers []string, rowFn func(T) []string) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, strings.Join(headers, "\t")); err != nil {
		return fmt.Errorf("write table header: %w", err)
	}
	for _, item := range items {
		if _, err := fmt.Fprintln(w, strings.Join(rowFn(item), "\t")); err != nil {
			return fmt.Errorf("write table row: %w", err)
		}
	}
	return w.Flush()
}

func outputJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func outputYAML(v any) error {
	enc := yaml.NewEncoder(os.Stdout)
	enc.SetIndent(2)
	return enc.Encode(v)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// --- Nostr signer input ---

const maxNostrPrivateKeyInputBytes = 4096

func resolveNostrPrivateKeyInput(cmd *cobra.Command) (string, error) {
	if cmd != nil && cmd.Root() != nil {
		flags := cmd.Root().PersistentFlags()
		if flags != nil && flags.Changed("nostr-key-file") {
			path := strings.TrimSpace(nostrKeyFile)
			if path == "" {
				return "", fmt.Errorf("--nostr-key-file requires a file path or - for stdin")
			}
			return readNostrPrivateKeyInput(cmd, path)
		}
	}

	envKeyFile := strings.TrimSpace(os.Getenv("BAHIA_NOSTR_KEY_FILE"))
	envNsec := strings.TrimSpace(os.Getenv("BAHIA_NOSTR_NSEC"))
	envPrivateKey := strings.TrimSpace(os.Getenv("BAHIA_NOSTR_PRIVATE_KEY"))
	configured := 0
	for _, value := range []string{envKeyFile, envNsec, envPrivateKey} {
		if value != "" {
			configured++
		}
	}
	if configured > 1 {
		return "", fmt.Errorf("specify only one of BAHIA_NOSTR_KEY_FILE, BAHIA_NOSTR_NSEC, or BAHIA_NOSTR_PRIVATE_KEY")
	}
	if envKeyFile != "" {
		return readNostrPrivateKeyInput(cmd, envKeyFile)
	}
	if envNsec != "" {
		return envNsec, nil
	}
	return envPrivateKey, nil
}

func readNostrPrivateKeyInput(cmd *cobra.Command, path string) (string, error) {
	var (
		reader io.Reader
		close  func() error
	)
	if path == "-" {
		if cmd == nil {
			return "", fmt.Errorf("stdin key input requires a command context")
		}
		reader = cmd.InOrStdin()
	} else {
		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("open Nostr private key file: %w", err)
		}
		reader = file
		close = file.Close
	}
	if close != nil {
		defer close() //nolint:errcheck
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxNostrPrivateKeyInputBytes+1))
	if err != nil {
		return "", fmt.Errorf("read Nostr private key: %w", err)
	}
	if len(data) > maxNostrPrivateKeyInputBytes {
		return "", fmt.Errorf("nostr private key input exceeds %d bytes", maxNostrPrivateKeyInputBytes)
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("nostr private key input is empty")
	}
	return key, nil
}

func assignAdoptionImportIDs(targets []client.AdoptionTarget, selections []client.AdoptionSelection, environmentFlags, serviceFlags []string) error {
	parseAssignments := func(flags []string, field string) (map[string]string, error) {
		out := make(map[string]string, len(flags))
		for _, raw := range flags {
			key, value, ok := strings.Cut(raw, "=")
			key = strings.TrimSpace(key)
			if !ok || key == "" {
				return nil, fmt.Errorf("%s requires key=uuidv7", field)
			}
			id, err := uuid.Parse(value)
			if err != nil || id.Version() != 7 || id.String() != value || id.Variant() != uuid.RFC4122 {
				return nil, fmt.Errorf("%s %q requires a canonical UUIDv7", field, key)
			}
			if _, duplicate := out[key]; duplicate {
				return nil, fmt.Errorf("duplicate %s %q", field, key)
			}
			out[key] = value
		}
		return out, nil
	}
	environments, err := parseAssignments(environmentFlags, "--environment-id")
	if err != nil {
		return err
	}
	services, err := parseAssignments(serviceFlags, "--service-id")
	if err != nil {
		return err
	}
	for i := range targets {
		id, ok := environments[targets[i].Name]
		if !ok {
			return fmt.Errorf("--environment-id %s=uuidv7 is required", targets[i].Name)
		}
		targets[i].EnvironmentID = id
		delete(environments, targets[i].Name)
	}
	for i := range selections {
		key := selections[i].TargetName + "/" + selections[i].ContainerID
		id, ok := services[key]
		if !ok {
			return fmt.Errorf("--service-id %s=uuidv7 is required", key)
		}
		selections[i].ServiceID = id
		delete(services, key)
	}
	if len(environments) > 0 || len(services) > 0 {
		return fmt.Errorf("adoption id assignment does not match a target or selection")
	}
	return nil
}
