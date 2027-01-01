package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/adapters/llm"
	"github.com/openagentsinc/bahia/internal/adapters/nostr/localstore"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/nostrout"
	"github.com/openagentsinc/bahia/test/testkit/gatewayadmin"
	"github.com/stretchr/testify/require"
)

func TestGatewayOwnershipLocalCommandsRequireProtectedExplicitInputs(t *testing.T) {
	for _, operation := range []string{"inspect", "adopt", "retire"} {
		root := newRootCommand()
		root.SetArgs([]string{"llm-gateway-ownership", operation})
		require.ErrorContains(t, root.Execute(), "--config is required")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("nostr: {}\n"), 0o600))
	require.NoError(t, protectedGatewayState(path))
	require.NoError(t, os.Chmod(path, 0o666))
	require.ErrorContains(t, protectedGatewayState(path), "protected daemon state/config")
	require.NoError(t, os.Chmod(path, 0o600))
	alias := filepath.Join(dir, "alias.yaml")
	require.NoError(t, os.Symlink(path, alias))
	require.ErrorContains(t, protectedGatewayState(alias), "not symlinked")
}

func TestGatewayOwnershipAdminNeverRepairsCorruptOrEmptyAuthorityJournal(t *testing.T) {
	for _, operation := range []string{"adopt", "retire"} {
		for _, original := range [][]byte{[]byte("corrupt authority journal with retained signed evidence"), {}} {
			name := "corrupt"
			if len(original) == 0 {
				name = "empty"
			}
			t.Run(operation+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				configPath, storePath, outboxPath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "events.bolt"), filepath.Join(dir, "outbox.bolt")
				configBytes := []byte(fmt.Sprintf("dev_mode: true\nnostr:\n  local_store:\n    path: %s\n    outbox_path: %s\n", storePath, outboxPath))
				eventBytes := []byte("protected event store is not opened by a failed ownership command")
				require.NoError(t, os.WriteFile(configPath, configBytes, 0o600))
				require.NoError(t, os.WriteFile(storePath, eventBytes, 0o600))
				require.NoError(t, os.WriteFile(outboxPath, original, 0o600))
				before, err := os.Stat(outboxPath)
				require.NoError(t, err)
				entriesBefore, err := os.ReadDir(dir)
				require.NoError(t, err)
				cmd := newRootCommand()
				var output bytes.Buffer
				cmd.SetOut(&output)
				cmd.SetErr(&output)
				cmd.SetArgs([]string{"llm-gateway-ownership", operation, "--config", configPath, "--confirm", "--exclusive-writer", "--namespace", "physical", "--config-hash", "absent", "--route", "00000000-0000-0000-0000-000000000001", "--environment", "00000000-0000-0000-0000-000000000002"})
				err = cmd.ExecuteContext(t.Context())
				if len(original) == 0 {
					require.ErrorContains(t, err, "nonempty regular file")
				} else {
					require.ErrorContains(t, err, "without repair")
				}
				after, err := os.Stat(outboxPath)
				require.NoError(t, err)
				require.True(t, os.SameFile(before, after), "journal inode must not be replaced")
				for file, expected := range map[string][]byte{outboxPath: original, configPath: configBytes, storePath: eventBytes} {
					actual, err := os.ReadFile(file)
					require.NoError(t, err)
					require.Equal(t, expected, actual, file)
				}
				entriesAfter, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Equal(t, entriesBefore, entriesAfter, "no replacement, quarantine or initialization artifacts")
			})
		}
	}
}

func TestGatewayOwnershipAdminInspectionFailureDoesNotUpgradeExistingJournal(t *testing.T) {
	for _, operation := range []string{"adopt", "retire"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			configPath, storePath, outboxPath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "events.bolt"), filepath.Join(dir, "outbox.bolt")
			require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("dev_mode: true\nnostr:\n  local_store:\n    path: %s\n    outbox_path: %s\n", storePath, outboxPath)), 0o600))
			require.NoError(t, os.WriteFile(storePath, []byte("retained event evidence"), 0o600))
			outbox, err := localstore.OpenOutbox(outboxPath)
			require.NoError(t, err)
			require.NoError(t, outbox.PutControlRecord("authority", "retained", []byte("signed journal evidence")))
			require.NoError(t, outbox.Close())
			prior, err := os.ReadFile(outboxPath)
			require.NoError(t, err)
			cmd := newRootCommand()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{"llm-gateway-ownership", operation, "--config", configPath, "--confirm", "--exclusive-writer", "--namespace", "physical", "--config-hash", "absent"})
			require.ErrorIs(t, cmd.ExecuteContext(t.Context()), llm.ErrGatewayInspectionUnavailable)
			after, err := os.ReadFile(outboxPath)
			require.NoError(t, err)
			require.Equal(t, prior, after, "failed real inspection must not upgrade or rewrite the authority journal")
		})
	}
}

// Process isolation is required: outbound admission settings and containment
// are intentionally fixed for a process, not resettable test configuration.
func TestGatewayOwnershipConfiguredSignetCLI(t *testing.T) {
	for _, scenario := range []string{"valid-disabled", "padded-disabled", "padded-enabled", "unsupported-witness", "invalid-version-disabled", "containment", "unsafe-key", "static"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			configPath, storePath, outboxPath, keyPath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "events.bolt"), filepath.Join(dir, "outbox.bolt"), filepath.Join(dir, "requester.key")
			require.NoError(t, os.WriteFile(storePath, []byte("retained event evidence"), 0600))
			outbox, err := localstore.OpenOutbox(outboxPath)
			require.NoError(t, err)
			require.NoError(t, outbox.PutControlRecord("authority", "retained", []byte("signed evidence")))
			require.NoError(t, outbox.Close())
			key := nostr.Generate()
			require.NoError(t, os.WriteFile(keyPath, []byte(key.Hex()), 0600))
			version := 1
			ref := "fleet"
			enabled := scenario == "padded-enabled"
			extra := ""
			switch scenario {
			case "padded-disabled", "padded-enabled":
				ref = " \tfleet\n "
			case "invalid-version-disabled":
				version = 0
			case "containment":
				require.NoError(t, os.WriteFile(outboxPath+".identity-containment", []byte("malformed containment marker"), 0600))
			case "unsafe-key":
				require.NoError(t, os.Chmod(keyPath, 0644))
			case "static":
				extra = "      auth_token: static-canary-must-not-be-used\n"
			}
			signetPubkey, relayURL, gatewayURL := nostr.Generate().Public().Hex(), "ws://127.0.0.1:1", "http://127.0.0.1:1"
			var gatewayRequests atomic.Int32
			var signet *gatewayadmin.Signet
			if scenario == "valid-disabled" || scenario == "padded-disabled" || scenario == "padded-enabled" || scenario == "unsupported-witness" {
				signet = gatewayadmin.NewSignet(t, key.Public(), "bahia-vault", "cred_"+strings.Repeat("a", 64), "bahia-system/gateway-admin/fleet", "cli-admin-canary")
				signetPubkey, relayURL = signet.Pubkey.Hex(), signet.RelayURL
				gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gatewayRequests.Add(1)
					require.Equal(t, "/api/v1/namespace", r.URL.Path)
					require.Equal(t, http.MethodGet, r.Method)
					require.Equal(t, "Bearer cli-admin-canary", r.Header.Get("Authorization"))
					if scenario == "unsupported-witness" {
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write([]byte(`{"namespace_id":"physical-cli-tenant","complete":true,"routes":[]}`))
				}))
				defer gateway.Close()
				gatewayURL = gateway.URL
			}

			// A nonexistent service signer proves the offline path does not open it.
			content := fmt.Sprintf("dev_mode: true\nnostr:\n  outbound:\n    aggregate:\n      rate_per_minute: 137\n  public_key: %s\n  signer:\n    method: nip46\n    bunker_uri: bunker://BUNKER_PUBKEY?relay=ws://127.0.0.1:1\n    client_secret_key_file: %s/nonexistent-service-key\n  local_store:\n    path: %s\n    outbox_path: %s\nsecret_store:\n  backend: signet\n  signet:\n    pubkey: %s\n    relays: [%s]\n    client_key_file: %s\n    owner: bahia-vault\n    request_timeout: 1s\nllm:\n  enabled: %t\n  default_gateway_ref: %q\n  gateways:\n    fleet:\n      base_url: %s\n%s      admin_credential:\n        key_id: fleet\n        credential_id: cred_%s\n        version: %d\n", nostr.Generate().Public().Hex(), dir, storePath, outboxPath, signetPubkey, relayURL, keyPath, enabled, ref, gatewayURL, extra, strings.Repeat("a", 64), version)
			content = strings.Replace(content, "BUNKER_PUBKEY", strings.Repeat("1", 64), 1)
			require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))
			original, err := os.ReadFile(outboxPath)
			require.NoError(t, err)
			executable, err := os.Executable()
			require.NoError(t, err)
			child := exec.CommandContext(t.Context(), executable, "-test.run=^TestGatewayOwnershipConfiguredSignetChild$")
			child.Env = append(os.Environ(), "BAHIA_GATEWAY_CLI_TEST_CONFIG="+configPath, "BAHIA_GATEWAY_CLI_TEST_SCENARIO="+scenario)
			output, err := child.CombinedOutput()
			require.NoError(t, err, string(output))
			require.NotContains(t, string(output), key.Hex())
			require.NotContains(t, string(output), "static-canary")
			require.NotContains(t, string(output), "cli-admin-canary")
			if signet != nil {
				require.EqualValues(t, 1, gatewayRequests.Load())
				require.EqualValues(t, 1, signet.Deliveries.Load())
			} else {
				require.Zero(t, gatewayRequests.Load())
			}
			after, err := os.ReadFile(outboxPath)
			require.NoError(t, err)
			require.Equal(t, original, after)
			after, err = os.ReadFile(configPath)
			require.NoError(t, err)
			require.Equal(t, content, string(after))
		})
	}
}

func TestGatewayOwnershipConfiguredSignetChild(t *testing.T) {
	path := os.Getenv("BAHIA_GATEWAY_CLI_TEST_CONFIG")
	if path == "" {
		return
	}
	cmd := newRootCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"llm-gateway-ownership", "inspect", "--config", path})
	err := cmd.ExecuteContext(t.Context())
	switch os.Getenv("BAHIA_GATEWAY_CLI_TEST_SCENARIO") {
	case "valid-disabled", "padded-disabled", "padded-enabled", "unsupported-witness":
		if os.Getenv("BAHIA_GATEWAY_CLI_TEST_SCENARIO") != "unsupported-witness" {
			require.NoError(t, err)
			require.Contains(t, output.String(), `"namespace_id":"physical-cli-tenant"`)
			require.Contains(t, output.String(), `"routes":[]`)
		} else {
			require.ErrorIs(t, err, llm.ErrGatewayInspectionUnavailable)
		}
		cfg, loadErr := config.LoadReadOnly(path)
		require.NoError(t, loadErr)
		// A default-constructed controller would refuse this nondefault config.
		_, admissionErr := nostrout.InitDefault(cfg.Nostr.Outbound.Admission())
		require.NoError(t, admissionErr)
	case "invalid-version-disabled":
		require.ErrorContains(t, err, "positive version")
	case "containment":
		require.ErrorContains(t, err, "containment marker is malformed")
	case "unsafe-key":
		require.ErrorContains(t, err, "open gateway admin Signet store failed")
	case "static":
		require.ErrorContains(t, err, "excludes auth_token")
	case "omitted-service-pin":
		require.ErrorContains(t, err, "explicit nostr.public_key")
		cfg, loadErr := config.LoadReadOnly(path)
		require.NoError(t, loadErr)
		_, admissionErr := nostrout.InitDefault(cfg.Nostr.Outbound.Admission())
		require.NoError(t, admissionErr, "configured outbound admission must remain installed")
	case "same-service-pin":
		require.ErrorContains(t, err, "open gateway admin Signet store failed")
	}
	require.NotContains(t, output.String(), "canary")
}

func TestGatewayOwnershipLocalSignerSeparationBeforeRelayContact(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, pinned := range []bool{false, true} {
			t.Run(fmt.Sprintf("llm-enabled=%t/pinned=%t", enabled, pinned), func(t *testing.T) {
				var relayContacts atomic.Int32
				relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					relayContacts.Add(1)
					w.WriteHeader(http.StatusForbidden)
				}))
				defer relay.Close()
				dir := t.TempDir()
				configPath, storePath, outboxPath, keyPath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "events.bolt"), filepath.Join(dir, "outbox.bolt"), filepath.Join(dir, "requester.key")
				key := nostr.Generate()
				require.NoError(t, os.WriteFile(keyPath, []byte(key.Hex()), 0600))
				require.NoError(t, os.WriteFile(storePath, []byte("retained event evidence"), 0600))
				outbox, err := localstore.OpenOutbox(outboxPath)
				require.NoError(t, err)
				require.NoError(t, outbox.PutControlRecord("authority", "retained", []byte("signed evidence")))
				require.NoError(t, outbox.Close())
				pin := ""
				scenario := "omitted-service-pin"
				if pinned {
					pin = "  public_key: " + key.Public().Hex() + "\n"
					scenario = "same-service-pin"
				}
				content := fmt.Sprintf("dev_mode: true\nnostr:\n  private_key: %s\n%s  outbound:\n    aggregate:\n      rate_per_minute: 137\n  local_store:\n    path: %s\n    outbox_path: %s\nsecret_store:\n  backend: signet\n  signet:\n    pubkey: %s\n    relays: [%s]\n    client_key_file: %s\n    owner: bahia-vault\n    request_timeout: 1s\nllm:\n  enabled: %t\n  default_gateway_ref: fleet\n  gateways:\n    fleet:\n      base_url: http://127.0.0.1:1\n      admin_credential:\n        key_id: fleet\n        credential_id: cred_%s\n        version: 1\n", key.Hex(), pin, storePath, outboxPath, nostr.Generate().Public().Hex(), "ws"+strings.TrimPrefix(relay.URL, "http"), keyPath, enabled, strings.Repeat("a", 64))
				require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))
				// Both cases are valid local-signer configs. Refusal must happen in the
				// credential bootstrap, not incidentally in config or journal loading.
				loaded, err := config.LoadReadOnly(configPath)
				require.NoError(t, err)
				require.Equal(t, config.NostrSignerLocal, loaded.Nostr.ServiceSignerMethod())
				if !pinned {
					require.Empty(t, loaded.Nostr.PublicKey)
				}
				prior, err := os.ReadFile(outboxPath)
				require.NoError(t, err)
				executable, err := os.Executable()
				require.NoError(t, err)
				child := exec.CommandContext(t.Context(), executable, "-test.run=^TestGatewayOwnershipConfiguredSignetChild$")
				child.Env = append(os.Environ(), "BAHIA_GATEWAY_CLI_TEST_CONFIG="+configPath, "BAHIA_GATEWAY_CLI_TEST_SCENARIO="+scenario)
				output, err := child.CombinedOutput()
				require.NoError(t, err, string(output))
				relay.Close() // Drain the listener before observing its contact count.
				require.Zero(t, relayContacts.Load(), "refusal must precede any Signet relay connection or NIP-42 AUTH")
				require.NotContains(t, string(output), key.Hex())
				after, err := os.ReadFile(outboxPath)
				require.NoError(t, err)
				require.Equal(t, prior, after)
			})
		}
	}
}
