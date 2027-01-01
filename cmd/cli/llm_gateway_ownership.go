package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"
	llmadapter "github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	signetadapter "github.com/openagentsinc/bahia/internal/adapters/signet"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/internal/reconcile"
	"github.com/openagentsinc/bahia/internal/service"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

func llmGatewayOwnershipCommands() *cobra.Command {
	cmd := &cobra.Command{Use: "llm-gateway-ownership", Short: "Offline physical gateway ownership inspection and transitions (daemon stopped)"}
	for _, operation := range []string{"inspect", "adopt", "retire"} {
		cmd.AddCommand(llmGatewayOwnershipCommand(operation))
	}
	return cmd
}

func protectedGatewayState(path string) error {
	for _, name := range []string{filepath.Clean(path), filepath.Dir(filepath.Clean(path))} {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 ||
			(stat.Uid != uint32(os.Geteuid()) && os.Geteuid() != 0) {
			return fmt.Errorf("protected daemon state/config must be owned by caller or accessed by root, not symlinked or group/world writable: %s", name)
		}
	}
	return nil
}

func llmGatewayOwnershipCommand(operation string) *cobra.Command {
	var configPath, namespace, route, environment, expectedHash string
	var confirm, exclusive bool
	cmd := &cobra.Command{Use: operation, Args: cobra.NoArgs, Short: operation + " physical ownership using authoritative adapter evidence",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if configPath == "" {
				return fmt.Errorf("--config is required")
			}
			if operation != "inspect" && (!confirm || !exclusive || namespace == "" || expectedHash == "") {
				return fmt.Errorf("--confirm, --exclusive-writer, --namespace and --config-hash are required; inspect first")
			}
			if err := protectedGatewayState(configPath); err != nil {
				return err
			}
			cfg, err := config.LoadReadOnly(configPath)
			if err != nil {
				return err
			}
			path := cfg.Nostr.LocalStore.ResolvedOutboxPath()
			for _, file := range []string{path, cfg.Nostr.LocalStore.Path} {
				if err := protectedGatewayState(file); err != nil {
					return err
				}
			}
			// Mutations take the daemon's exclusive storage lock without repairing
			// the authority journal. No command initializes absent state, opens
			// the service signer, contacts control-plane relays or publishes
			// receipts. Only the configured Signet relays can be contacted.
			var outbox *localstore.Outbox
			if operation == "inspect" {
				outbox, err = localstore.OpenOutboxReadOnly(path)
			} else {
				outbox, err = localstore.OpenExistingOutboxStrict(path)
			}
			if err != nil {
				return err
			}
			defer func() {
				if closeErr := outbox.Close(); closeErr != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "close outbox:", closeErr)
				}
			}()

			endpoints := make(map[string]llmadapter.GatewayHTTPEndpointConfig)
			for _, ep := range cfg.LLM.Gateways {
				if ep.AuthToken != "" || ep.AuthTokenFile != "" {
					return fmt.Errorf("unversioned admin credentials are not supported for canonical ownership")
				}
			}
			if ep, ok := cfg.LLM.Gateways[cfg.LLM.DefaultGatewayRef]; ok && ep.AdminCredential != nil {
				// Install the actual operator admission and containment fence
				// before constructing a Signet client, even with llm disabled.
				admission, err := nostrout.InitDefault(cfg.Nostr.Outbound.Admission())
				if err != nil {
					return err
				}
				if err := admission.ConfigureRuntimeKillSwitch(path + ".identity-containment"); err != nil {
					return err
				}
				// Offline commands must not open the service signer to derive
				// its identity. Require the operator's explicit public-key pin.
				if cfg.Nostr.PublicKey == "" {
					return fmt.Errorf("gateway admin requires explicit nostr.public_key to establish requester/service identity separation without opening the service signer")
				}
				store, err := signetadapter.OpenConfiguredCredentialStore(cmd.Context(), cfg, cfg.Nostr.PublicKey, admission, zap.NewNop())
				if err != nil {
					return fmt.Errorf("open gateway admin Signet store failed")
				}
				if store == nil {
					return fmt.Errorf("gateway admin requires secret_store.backend=signet")
				}
				defer store.Close()
				configured, _, err := llmadapter.SignetGatewayEndpoint(ep, cfg.SecretStore, store.RequesterPubkey(), store)
				if err != nil {
					return err
				}
				endpoints[cfg.LLM.DefaultGatewayRef] = configured
			}
			ownership := reconcile.GatewayOwnership{Outbox: outbox, Writer: cfg.Nostr.PublicKey,
				Gateway: llmadapter.NewHTTPGatewayRouteManager(llmadapter.GatewayHTTPConfig{Endpoints: endpoints}, nil), GatewayRef: cfg.LLM.DefaultGatewayRef}
			inventory, record, inspectionErr := ownership.Inspect(cmd.Context())
			if operation == "inspect" {
				claims, err := outbox.ControlRecordsByID("canonical-llm-gateway-ownership-v1")
				if err != nil {
					return err
				}
				receipts, err := outbox.ListControlRecords("canonical-llm-route-v1")
				if err != nil {
					return err
				}
				retained := make([]json.RawMessage, 0, len(receipts))
				for _, raw := range receipts {
					retained = append(retained, json.RawMessage(raw))
				}
				bindings := make(map[string]json.RawMessage)
				for key, raw := range claims {
					bindings[key] = json.RawMessage(raw)
				}
				report := map[string]any{"inventory": inventory, "ownership": record, "retained_bindings": bindings, "retained_receipts": retained}
				if inspectionErr != nil {
					report["inspection_error"] = inspectionErr.Error()
				}
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
					return err
				}
				return inspectionErr
			}

			if inspectionErr != nil {
				return inspectionErr
			}
			if inventory.NamespaceID != namespace {
				return reconcile.ErrGatewayTransitionRequired
			}
			routeID, err := uuid.Parse(route)
			if err != nil {
				return err
			}
			envID, err := uuid.Parse(environment)
			if err != nil {
				return err
			}
			lock, err := service.NewRuntimeApplyLock(path)
			if err != nil {
				return err
			}
			ownership.Lock = lock
			unlock, fencedNamespace, err := ownership.Fence(cmd.Context(), envID)
			if err != nil {
				return err
			}
			defer unlock()
			if fencedNamespace != namespace {
				return reconcile.ErrGatewayTransitionRequired
			}
			var snapshot reconcile.ApplySnapshot
			if operation == "retire" {
				// Retirement names the retained old keys, not potentially changed canonical
				// configuration. Deleted/updated routes must not orphan their old claims.
				if record == nil {
					return reconcile.ErrGatewayTransitionRequired
				}
				prior, ok := record.Claims[routeID.String()]
				if !ok || prior.EnvironmentID != envID {
					return reconcile.ErrGatewayTransitionRequired
				}
				snapshot = reconcile.ApplySnapshot{Spec: domain.DesiredServiceSpec{ServiceID: routeID, EnvironmentID: envID},
					LLM: &reconcile.LLMEffectInput{Route: domain.LLMRoute{ID: routeID, GatewayConfig: &domain.LLMGatewayRouteConfig{PublicModel: prior.PublicModel, Path: prior.Path}}}}
			} else {
				store, err := localstore.Open(cfg.Nostr.LocalStore.Path)
				if err != nil {
					return err
				}
				defer func() {
					if closeErr := store.Close(); closeErr != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "close local store:", closeErr)
					}
				}()
				snapshot, err = reconcile.GatewayOwnershipBinding(cmd.Context(), store, cfg.Nostr.PublicKey, routeID, envID)
				if err != nil {
					return err
				}
			}

			claim, err := ownership.Transition(cmd.Context(), snapshot, namespace, operation, expectedHash)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(claim)
		}}
	cmd.Flags().StringVar(&configPath, "config", "", "Protected daemon config path")
	cmd.Flags().StringVar(&namespace, "namespace", "", "Exact inspected physical namespace identity")
	cmd.Flags().StringVar(&route, "route", "", "Exact canonical route UUID")
	cmd.Flags().StringVar(&environment, "environment", "", "Exact owner environment UUID")
	cmd.Flags().StringVar(&expectedHash, "config-hash", "", "Exact inspected config hash, or absent (required for retirement)")
	cmd.Flags().BoolVar(&confirm, "confirm", false, "Confirm the inspected resource and local ownership transition")
	cmd.Flags().BoolVar(&exclusive, "exclusive-writer", false, "Attest this protected journal is the only authorized Bahia writer for the physical namespace")
	return cmd
}
