package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/soulfactory"
	"github.com/spf13/cobra"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// SoulFactoryConfig holds Soul Factory CLI configuration.
type SoulFactoryConfig struct {
	Relays            []string `json:"relays" yaml:"relays"`
	SoulFactoryPubkey string   `json:"soul_factory_pubkey" yaml:"soul_factory_pubkey"`
}

// Soul represents a soul for CLI output.
type Soul struct {
	AgentID      string `json:"agent_id"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	DeployStatus string `json:"deploy_status,omitempty"`
	Tier         string `json:"tier"`
	Npub         string `json:"npub"`
	NIP05        string `json:"nip05,omitempty"`
	AvatarURL    string `json:"avatar_url,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// Template represents a template for CLI output.
type Template struct {
	Identifier  string   `json:"identifier"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tier        string   `json:"tier"`
	Tags        []string `json:"tags,omitempty"`
}

type cliSoulFactoryClient interface {
	Close()
	ListSouls(context.Context, int, string) ([]domain.AgentSoul, error)
	GetSoul(context.Context, string) (*domain.AgentSoul, error)
	ListTemplates(context.Context, int, string) ([]domain.SoulTemplate, error)
	PublishProvisionRequest(context.Context, domain.ProvisioningRequest) (*soulfactory.SoulFactoryRequestReceipt, error)
	AwaitProvisioningResult(context.Context, *soulfactory.SoulFactoryRequestReceipt, func(soulfactory.SoulFactoryStatusEvent)) (*domain.ProvisioningRun, error)
	ExecuteSoulAction(context.Context, string, domain.SoulActionType, string, string) (*nostr.Event, error)
	AwaitSoulActionResult(context.Context, string) (*nostr.Event, error)
}

// soulReplyTimeoutEnv is the environment form of soul_factory.reply_timeout,
// the same variable the daemon's config loader maps to that key.
const soulReplyTimeoutEnv = "BAHIA_SOUL_FACTORY_REPLY_TIMEOUT"

// newCLISoulFactoryClient builds the relay-backed client. replyTimeout bounds
// each wait for a terminal result; zero uses the client default.
var newCLISoulFactoryClient = func(relays []string, privateKey string, replyTimeout time.Duration) (cliSoulFactoryClient, error) {
	client, err := soulfactory.NewNostrClientFromPrivateKey(relays, privateKey)
	if err != nil {
		return nil, err
	}
	return client.WithReplyTimeout(replyTimeout), nil
}

func soulFactoryCommands() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "souls",
		Short:   "Soul Factory agent provisioning",
		Aliases: []string{"soul", "sf"},
	}

	cmd.PersistentFlags().Duration("reply-timeout", 0, fmt.Sprintf("Maximum time to wait for a terminal provisioning or soul action result (env %s, config soul_factory.reply_timeout; default %s)", soulReplyTimeoutEnv, soulfactory.DefaultSoulFactoryReplyTimeout))

	cmd.AddCommand(
		soulsListCommand(),
		soulsGetCommand(),
		soulsProvisionCommand(),
		soulsSuspendCommand(),
		soulsResumeCommand(),
		soulsRevokeCommand(),
		soulsRedeployCommand(),
		soulsRegenerateCommand(),
		soulsAwaitCommand(),
		templatesCommand(),
	)

	return cmd
}

// resolveSoulReplyTimeout returns --reply-timeout when set, else
// BAHIA_SOUL_FACTORY_REPLY_TIMEOUT, else zero (the client default).
func resolveSoulReplyTimeout(cmd *cobra.Command) (time.Duration, error) {
	timeout := time.Duration(0)
	if flag := cmd.Flags().Lookup("reply-timeout"); flag != nil && flag.Changed {
		parsed, err := cmd.Flags().GetDuration("reply-timeout")
		if err != nil {
			return 0, err
		}
		timeout = parsed
	} else if raw := strings.TrimSpace(os.Getenv(soulReplyTimeoutEnv)); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", soulReplyTimeoutEnv, err)
		}
		timeout = parsed
	}
	if timeout < 0 {
		return 0, fmt.Errorf("reply timeout must be >= 0, got %s", timeout)
	}
	return timeout, nil
}

func soulsAwaitCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "await [request-id]",
		Short: "Wait for the terminal result of an already published soul action",
		Long: "Resume waiting for a soul action whose earlier wait ended without a terminal result. " +
			"The result is a stored Nostr event, so it is picked up whether it was published before or after this command starts.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			resultEvent, err := cli.AwaitSoulActionResult(cmd.Context(), args[0])
			if err != nil {
				return soulActionWaitError("soul action", args[0], err)
			}
			action := firstNonEmpty(firstTagValue(resultEvent.Tags, "action"), "soul action")
			if !actionResultAccepted(resultEvent) {
				return soulActionResultError(action, resultEvent)
			}
			return outputSoulActionResult(action, firstTagValue(resultEvent.Tags, "agent-id"), resultEvent)
		},
	}
}

func soulsListCommand() *cobra.Command {
	var status string
	var limit int

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List agent souls",
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			souls, err := cli.ListSouls(cmd.Context(), limit, status)
			if err != nil {
				return err
			}
			items := make([]Soul, 0, len(souls))
			for _, soul := range souls {
				items = append(items, soulToCLI(soul))
			}
			return output(items, []string{"AGENT ID", "NAME", "STATUS", "DEPLOY", "TIER", "NPUB"}, func(s Soul) []string {
				return []string{s.AgentID, s.Name, s.Status, firstNonEmpty(s.DeployStatus, "-"), s.Tier, truncate(s.Npub, 16)}
			})
		},
	}

	cmd.Flags().StringVarP(&status, "status", "s", "", "Filter by status (active, suspended, revoked)")
	cmd.Flags().IntVarP(&limit, "limit", "n", 50, "Maximum number of results")

	return cmd
}

func soulsGetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "get [agent-id]",
		Short: "Get soul details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			soul, err := cli.GetSoul(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if soul == nil {
				return fmt.Errorf("soul not found: %s", args[0])
			}
			return outputSingle(soul)
		},
	}
}

func soulsProvisionCommand() *cobra.Command {
	var (
		name        string
		tier        string
		template    string
		brief       string
		briefFile   string
		follow      bool
		interactive bool
	)

	cmd := &cobra.Command{
		Use:   "provision [agent-id]",
		Short: "Provision a new agent soul",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID := args[0]

			if briefFile != "" {
				data, err := os.ReadFile(briefFile)
				if err != nil {
					return fmt.Errorf("reading brief file: %w", err)
				}
				brief = string(data)
			}

			if brief == "" && template == "" {
				return fmt.Errorf("must specify --brief or --template")
			}
			if name == "" {
				name = cases.Title(language.Und, cases.NoLower).String(strings.ReplaceAll(agentID, "-", " "))
			}
			if tier == "" {
				tier = string(domain.SoulTierStandard)
			}

			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			receipt, err := cli.PublishProvisionRequest(cmd.Context(), domain.ProvisioningRequest{
				AgentID:     agentID,
				Name:        name,
				Tier:        domain.SoulTier(tier),
				TemplateRef: template,
				Brief:       brief,
			})
			if err != nil {
				return err
			}
			if !follow {
				return outputSingle(receipt)
			}

			run, err := cli.AwaitProvisioningResult(cmd.Context(), receipt, soulProvisionStatusCallback(cmd))
			if err != nil {
				return err
			}
			if outputFormat != "table" {
				if err := outputSingle(run); err != nil {
					return err
				}
			}
			if run.Status != domain.ProvisioningStatusCompleted {
				return fmt.Errorf("%s", firstNonEmpty(run.Error, "provisioning failed"))
			}
			if outputFormat == "table" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "✓ Soul provisioned: %s\n", firstNonEmpty(run.AgentID, agentID)); err != nil {
					return fmt.Errorf("write provisioning result: %w", err)
				}
			}
			_ = interactive
			return nil
		},
	}

	cmd.Flags().StringVarP(&name, "name", "n", "", "Agent name (default: derived from agent-id)")
	cmd.Flags().StringVarP(&tier, "tier", "t", "standard", "Resource tier: lightweight, standard, heavy")
	cmd.Flags().StringVar(&template, "template", "", "Template reference (e.g., 31950:pubkey:identifier)")
	cmd.Flags().StringVarP(&brief, "brief", "b", "", "Agent brief/description")
	cmd.Flags().StringVarP(&briefFile, "brief-file", "f", "", "Read brief from file")
	cmd.Flags().BoolVarP(&follow, "follow", "w", false, "Watch provisioning progress")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "Interactive mode")

	return cmd
}

func soulsSuspendCommand() *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "suspend [agent-id]",
		Short: "Suspend an agent soul",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSoulActionCommand(cmd, args[0], domain.SoulActionSuspend, reason, "")
		},
	}

	cmd.Flags().StringVarP(&reason, "reason", "r", "", "Reason for suspension")

	return cmd
}

func soulsResumeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "resume [agent-id]",
		Short: "Resume a suspended soul",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSoulActionCommand(cmd, args[0], domain.SoulActionResume, "", "")
		},
	}
}

func soulsRevokeCommand() *cobra.Command {
	var reason string
	var force bool

	cmd := &cobra.Command{
		Use:   "revoke [agent-id]",
		Short: "Permanently revoke an agent soul",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			agentID := args[0]
			if !force {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "⚠️  This will permanently revoke soul '%s' and cannot be undone.\n", agentID); err != nil {
					return fmt.Errorf("write revocation warning: %w", err)
				}
				if _, err := fmt.Fprint(cmd.OutOrStdout(), "Type the agent ID to confirm: "); err != nil {
					return fmt.Errorf("write revocation prompt: %w", err)
				}
				var confirm string
				if _, err := fmt.Fscanln(cmd.InOrStdin(), &confirm); err != nil {
					return fmt.Errorf("read revocation confirmation: %w", err)
				}
				if confirm != agentID {
					return fmt.Errorf("confirmation failed")
				}
			}
			return runSoulActionCommand(cmd, agentID, domain.SoulActionRevoke, reason, "")
		},
	}

	cmd.Flags().StringVarP(&reason, "reason", "r", "", "Reason for revocation")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Skip confirmation")

	return cmd
}

func soulsRedeployCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "redeploy [agent-id]",
		Short: "Trigger a fresh deployment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSoulActionCommand(cmd, args[0], domain.SoulActionRedeploy, "", "")
		},
	}
}

func soulsRegenerateCommand() *cobra.Command {
	var brief string
	var briefFile string

	cmd := &cobra.Command{
		Use:   "regenerate [agent-id]",
		Short: "Regenerate soul with a new brief",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if briefFile != "" {
				data, err := os.ReadFile(briefFile)
				if err != nil {
					return fmt.Errorf("reading brief file: %w", err)
				}
				brief = string(data)
			}
			if brief == "" {
				return fmt.Errorf("must specify --brief or --brief-file")
			}
			return runSoulActionCommand(cmd, args[0], domain.SoulActionRegenerate, "", brief)
		},
	}

	cmd.Flags().StringVarP(&brief, "brief", "b", "", "New brief for regeneration")
	cmd.Flags().StringVarP(&briefFile, "brief-file", "f", "", "Read new brief from file")

	return cmd
}

func templatesCommand() *cobra.Command {
	var tier string
	var limit int
	cmd := &cobra.Command{
		Use:   "templates",
		Short: "Manage soul templates",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List available templates",
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			templates, err := cli.ListTemplates(cmd.Context(), limit, tier)
			if err != nil {
				return err
			}
			items := make([]Template, 0, len(templates))
			for _, tmpl := range templates {
				items = append(items, templateToCLI(tmpl))
			}
			return output(items, []string{"IDENTIFIER", "NAME", "TIER", "DESCRIPTION"}, func(t Template) []string {
				return []string{t.Identifier, t.Name, t.Tier, truncate(t.Description, 48)}
			})
		},
	}
	listCmd.Flags().StringVarP(&tier, "tier", "t", "", "Filter by tier")
	listCmd.Flags().IntVarP(&limit, "limit", "n", 50, "Maximum number of results")

	getCmd := &cobra.Command{
		Use:   "get [identifier]",
		Short: "Get template details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cli, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer cli.Close()

			templates, err := cli.ListTemplates(cmd.Context(), 200, "")
			if err != nil {
				return err
			}
			for _, tmpl := range templates {
				if tmpl.Identifier == args[0] {
					return outputSingle(tmpl)
				}
			}
			return fmt.Errorf("template not found: %s", args[0])
		},
	}

	seedCmd := &cobra.Command{
		Use:   "seed-fleet-roles <skills-checkout>",
		Short: "Publish fleet-worker role templates using a local skill checkout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := buildCLISoulFactoryClient(cmd)
			if err != nil {
				return err
			}
			defer client.Close()
			publisher, ok := client.(interface {
				PublishFleetRoleTemplates(context.Context, fs.FS) ([]string, error)
			})
			if !ok {
				return fmt.Errorf("SoulFactory client does not support fleet role template publication")
			}
			refs, err := publisher.PublishFleetRoleTemplates(cmd.Context(), os.DirFS(args[0]))
			for _, ref := range refs {
				fmt.Fprintln(cmd.OutOrStdout(), ref)
			}
			return err
		},
	}
	cmd.AddCommand(listCmd, getCmd, seedCmd)
	return cmd
}

func buildCLISoulFactoryClient(cmd *cobra.Command) (cliSoulFactoryClient, error) {
	key, err := resolveNostrPrivateKeyInput(cmd)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("provide --nostr-key-file, BAHIA_NOSTR_KEY_FILE, BAHIA_NOSTR_NSEC, or BAHIA_NOSTR_PRIVATE_KEY for signer-first Soul Factory requests")
	}
	relays, err := resolveOperatorRelays(cmd)
	if err != nil {
		return nil, err
	}
	replyTimeout, err := resolveSoulReplyTimeout(cmd)
	if err != nil {
		return nil, err
	}
	return newCLISoulFactoryClient(relays, key, replyTimeout)
}

func soulProvisionStatusCallback(cmd *cobra.Command) func(soulfactory.SoulFactoryStatusEvent) {
	if outputFormat != "table" {
		return nil
	}
	return func(status soulfactory.SoulFactoryStatusEvent) {
		message := strings.TrimSpace(status.Message)
		if message == "" {
			message = firstNonEmpty(status.Step, status.Status)
		}
		if message == "" {
			message = "status update"
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "→ provisioning: %s\n", message)
	}
}

func runSoulActionCommand(cmd *cobra.Command, agentID string, action domain.SoulActionType, reason, newBrief string) error {
	cli, err := buildCLISoulFactoryClient(cmd)
	if err != nil {
		return err
	}
	defer cli.Close()

	soul, err := cli.GetSoul(cmd.Context(), agentID)
	if err != nil {
		return err
	}
	if soul == nil {
		return fmt.Errorf("soul not found: %s", agentID)
	}

	resultEvent, err := cli.ExecuteSoulAction(cmd.Context(), soul.AgentID, action, reason, newBrief)
	if err != nil {
		var noResult *soulfactory.NoTerminalResultError
		if errors.As(err, &noResult) {
			return soulActionWaitError(string(action), noResult.RequestID, err)
		}
		return err
	}
	if !actionResultAccepted(resultEvent) {
		return soulActionResultError(string(action), resultEvent)
	}
	return outputSoulActionResult(string(action), soul.AgentID, resultEvent)
}

func outputSoulActionResult(action, agentID string, resultEvent *nostr.Event) error {
	return outputSingle(map[string]any{
		"action":   action,
		"agent_id": agentID,
		"event_id": resultEvent.ID,
		"status":   firstTagValue(resultEvent.Tags, "status"),
		"result":   decodeJSONContent(resultEvent.Content),
	})
}

// soulActionWaitError explains a wait that ended without a terminal result:
// the action's outcome is unknown, not failed, and can still be awaited.
func soulActionWaitError(action, requestID string, err error) error {
	if !errors.Is(err, soulfactory.ErrNoTerminalResult) {
		return err
	}
	return fmt.Errorf("%s outcome unknown: %w; the action may still complete, run `bahia souls await %s` to keep waiting", action, err, requestID)
}

func actionResultAccepted(event *nostr.Event) bool {
	return strings.EqualFold(firstTagValue(event.Tags, "status"), "completed") || strings.EqualFold(firstTagValue(event.Tags, "status"), "success")
}

func soulActionResultError(action string, event *nostr.Event) error {
	message := firstTagValue(event.Tags, "error")
	if message == "" {
		payload := decodeJSONContent(event.Content)
		if mapped, ok := payload.(map[string]any); ok {
			if v, ok := mapped["error"].(string); ok {
				message = v
			} else if v, ok := mapped["message"].(string); ok {
				message = v
			}
		}
	}
	message = firstNonEmpty(strings.TrimSpace(message), strings.TrimSpace(event.Content), "terminal result was not successful")
	return fmt.Errorf("%s failed: %s", action, message)
}

func decodeJSONContent(content string) any {
	content = strings.TrimSpace(content)
	if content == "" {
		return map[string]any{}
	}
	var payload any
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		return content
	}
	return payload
}

func firstTagValue(tags nostr.Tags, key string) string {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == key {
			return tag[1]
		}
	}
	return ""
}

func soulToCLI(soul domain.AgentSoul) Soul {
	return Soul{
		AgentID:      soul.AgentID,
		Name:         soul.Name,
		Status:       string(soul.Status),
		DeployStatus: soul.DeployStatus,
		Tier:         string(soul.Tier),
		Npub:         soul.NostrNpub,
		NIP05:        soul.NIP05,
		AvatarURL:    soul.AvatarURL,
		CreatedAt:    soul.CreatedAt.Format(time.RFC3339),
	}
}

func templateToCLI(template domain.SoulTemplate) Template {
	return Template{
		Identifier:  template.Identifier,
		Name:        template.Name,
		Description: template.Description,
		Tier:        string(template.Tier),
		Tags:        append([]string(nil), template.Tags...),
	}
}
