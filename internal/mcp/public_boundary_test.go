package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"github.com/google/uuid"
	nostrpool "github.com/openagentsinc/bahia/internal/adapters/nostr"
	"github.com/openagentsinc/bahia/internal/auth"
	"github.com/openagentsinc/bahia/internal/controlplane"
	"github.com/openagentsinc/bahia/internal/domain"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func callRegisteredBoundaryTool(t *testing.T, server *Server, ctx context.Context, name string, args map[string]any) *ToolResult {
	t.Helper()
	registered := false
	for _, tool := range server.GetTools() {
		if tool.Name == name {
			registered = true
			break
		}
	}
	require.True(t, registered, "tool must be in the public catalog: %s", name)
	result, err := server.CallTool(ctx, name, args)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

type boundaryReadCounter struct{ reads int }

func (s *boundaryReadCounter) QueryEvents(nostr.Filter) iter.Seq[nostr.Event] {
	s.reads++
	return func(func(nostr.Event) bool) {}
}

func TestPublicBuildReadsAuthenticateBeforeStateAccess(t *testing.T) {
	store := &boundaryReadCounter{}
	server := newTestServerWithOptions(nil, zap.NewNop(), ServerDeps{StateStore: store, ServicePubkey: nostr.Generate().Public().Hex()})
	for _, name := range []string{"bahia_list_builds", "bahia_get_build"} {
		result := callRegisteredBoundaryTool(t, server, context.Background(), name, map[string]any{"service_id": uuid.NewString(), "build_id": uuid.NewString()})
		require.True(t, result.IsError)
		require.Contains(t, result.Content[0].Text, "authentication required")
	}
	require.Zero(t, store.reads, "authentication must precede any build or service lookup")
}

func TestPublicLLMRegistryAvailability(t *testing.T) {
	for _, mode := range []string{"configured", "disabled", "handler missing", "registry unavailable", "processor missing"} {
		t.Run(mode, func(t *testing.T) {
			server, routes, _ := newTestLLMRegistryServer()
			fixture := attachCanonicalMCPFixture(t, server)
			actor, stranger, org := nostr.Generate().Public().Hex(), nostr.Generate().Public().Hex(), uuid.New()
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: actor, PubKey: actor, Method: auth.MethodNIP98})
			strangerCtx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: stranger, PubKey: stranger, Method: auth.MethodNIP98})
			trust := controlplane.NewTrustSet(nil, zap.NewNop(), controlplane.WithBootstrapOwners(map[string]string{org.String(): actor}))
			proc := controlplane.NewIntentProcessor(trust, fixture.store, nil, controlplane.IntentProcessorConfig{EnabledDomains: map[string]bool{"llm": mode != "disabled"}}, zap.NewNop())
			var backend controlplane.LLMRouteCRUD = server.llmRegistry
			if mode == "registry unavailable" {
				backend = nil
				server.llmRegistry = nil
			}
			clock := nostr.Now()
			if mode != "handler missing" {
				proc.RegisterHandler("llm", controlplane.NewLLMRouteIntentHandler(controlplane.LLMRouteIntentHandlerConfig{Routes: backend, Publish: func(_ context.Context, route *domain.LLMRoute, deleted bool) error {
					tags, content := controlplane.LLMRouteRegistryRecord(route, deleted)
					clock++
					event := nostr.Event{Kind: nostr.Kind(kinds.CASControlState), CreatedAt: clock, Tags: append(nostr.Tags{{"d", route.ID.String()}, {"domain", "llm-route"}, {"schema", kinds.CASControlStateSchema}, {"legacy_kind", fmt.Sprint(nostrpool.KindLLMRouteRegistry)}, {"deleted", fmt.Sprint(deleted)}, {"t", kinds.CPStateTopicLLMRoute}}, tags...), Content: content}
					signer, err := controlplane.NewPrivateKeySigner(fixture.privateKey)
					require.NoError(t, err)
					require.NoError(t, controlplane.SignGoNostrEvent(context.Background(), signer, &event))
					_, err = fixture.store.SaveEvent(event)
					require.NoError(t, err)
					return nil
				}}))
			}
			if mode != "processor missing" {
				server.intentProc = proc
			}
			// Route reads are canonical-store reads, not SQL registry availability checks.
			server.authorizedPubkeys = []string{actor}
			listed := callRegisteredBoundaryTool(t, server, ctx, "bahia_llm_list_routes", nil)
			require.False(t, listed.IsError)
			require.EqualValues(t, 0, decodeResultMap(t, listed)["total"])
			id := uuid.New()
			for _, op := range []string{"create", "update"} {
				args := map[string]any{"org_id": org.String(), "id": id.String(), "route_id": id.String(), "name": "chat-" + op, "idempotency_key": uuid.NewString()}
				if op == "update" && mode != "configured" {
					publishRegistryState(t, fixture, nostrpool.KindLLMRouteRegistry, id.String(), map[string]any{"id": id.String(), "name": "existing"}, false)
				}
				if mode == "configured" {
					denied := callRegisteredBoundaryTool(t, server, strangerCtx, "bahia_llm_"+op+"_route", args)
					require.True(t, denied.IsError, "nonmember must not mutate route registry")
				}
				result := callRegisteredBoundaryTool(t, server, ctx, "bahia_llm_"+op+"_route", args)
				if mode == "configured" {
					require.False(t, result.IsError, "%v", result.Content)
					require.Equal(t, "accepted", decodeResultMap(t, result)["status"], "op=%s result=%v", op, result.Content)
					require.Equal(t, "chat-"+op, routes.routes[id].Name)
				} else {
					require.True(t, result.IsError, "%v", result.Content)
					expected := map[string]string{"disabled": "disabled", "handler missing": "not configured", "registry unavailable": "LLM repository unavailable", "processor missing": "intent processor is not configured"}[mode]
					require.Contains(t, result.Content[0].Text, expected)
					require.Empty(t, routes.routes)
				}
			}
		})
	}
}

func TestPublicLLMLifecycleAndToolProvisioningStayPaused(t *testing.T) {
	server := newTestServerWithOptions(nil, zap.NewNop(), ServerDeps{})
	fixture := attachCanonicalMCPFixture(t, server)
	actor := nostr.Generate().Public().Hex()
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: actor, PubKey: actor, Method: auth.MethodNIP98})
	server.intentProc = controlplane.NewIntentProcessor(controlplane.NewTrustSet([]string{actor}, zap.NewNop()), fixture.store, nil, controlplane.IntentProcessorConfig{EnabledDomains: map[string]bool{"llm": true, "tool": true}}, zap.NewNop())
	server.intentProc.RegisterHandler("tool", controlplane.NewToolIntentHandler(nil))
	server.authorizedPubkeys = []string{actor}
	for _, name := range []string{"bahia_llm_register_release", "bahia_llm_deploy", "bahia_llm_rollback", "bahia_llm_approve_deployment", "bahia_llm_reject_deployment", "bahia_assistant_llm_deploy", "bahia_assistant_llm_rollback", "bahia_assistant_llm_approve_deployment", "bahia_tool_provision_request", "bahia_tool_provision_approve", "bahia_tool_provision_reject"} {
		t.Run(name, func(t *testing.T) {
			result := callRegisteredBoundaryTool(t, server, ctx, name, map[string]any{"intent_id": uuid.NewString(), "org_id": uuid.NewString(), "reason": "operator decision"})
			require.True(t, result.IsError)
			require.Contains(t, result.Content[0].Text, "signed")
			require.NotContains(t, result.Content[0].Text, `"receipt"`)
		})
	}
}

func TestPublicSecretMetadataRedactsProtectedContentAndErrors(t *testing.T) {
	const sentinel = "SENTINEL-private-credential-8i1yx"
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprint(malformed), func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			server := newTestServerWithOptions(nil, zap.New(core), ServerDeps{})
			fixture := attachCanonicalMCPFixture(t, server)
			encryptor := fixture.confidentialEncryptor(t, server)
			secretID, serviceID, envID, orgID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			created := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
			fields := map[string]any{"id": secretID.String(), "service_id": serviceID.String(), "environment_id": envID.String(), "name": "TOKEN", "version": 3, "created_by": "operator", "created_at": created, "updated_at": created,
				"value": sentinel, "encrypted_value": sentinel, "resolved_headers": map[string]any{"Authorization": sentinel}, "internal_record": sentinel,
				"credential_ref": map[string]any{"store": "signet", "credential_id": "cred_" + fmt.Sprintf("%064d", 1), "version": 3}}
			if malformed {
				fields["created_at"] = sentinel
			}
			body, err := json.Marshal(fields)
			require.NoError(t, err)
			encrypted, err := encryptor.EncryptConfidential(context.Background(), orgID.String(), body, nostrpool.KindSecretRegistry, secretID.String(), kinds.CPStateTopicSecretRegistry, body)
			require.NoError(t, err)
			event := nostr.Event{Kind: nostr.Kind(kinds.CASControlState), CreatedAt: nostr.Now(), Tags: nostr.Tags{{"d", secretID.String()}, {"domain", "secret"}, {"schema", "bahia.cp-state.v1"}, {"legacy_kind", fmt.Sprint(nostrpool.KindSecretRegistry)}, {"deleted", "false"}, {"t", kinds.CPStateTopicSecretRegistry}}, Content: encrypted}
			signer, err := controlplane.NewPrivateKeySigner(fixture.privateKey)
			require.NoError(t, err)
			require.NoError(t, controlplane.SignGoNostrEvent(context.Background(), signer, &event))
			_, err = fixture.store.SaveEvent(event)
			require.NoError(t, err)
			result := callRegisteredBoundaryTool(t, server, authorizedMCPContext(), "bahia_list_secrets", map[string]any{"service_id": serviceID.String()})
			serialized, err := json.Marshal(result)
			require.NoError(t, err)
			require.NotContains(t, string(serialized), sentinel)
			require.Equal(t, malformed, result.IsError)
			if malformed {
				require.Equal(t, "failed to read secret metadata", result.Content[0].Text)
			}
			if !malformed {
				payload := decodeResultMap(t, result)
				require.EqualValues(t, 1, payload["total"])
				item := payload["secrets"].([]any)[0].(map[string]any)
				require.Equal(t, secretID.String(), item["id"])
				require.Equal(t, envID.String(), item["environment_id"])
				require.Len(t, item, 9, "public metadata allowlist only")
			}
			// The public write entry point must reject value input without echoing it.
			actor := nostr.Generate().Public().Hex()
			server.intentProc = controlplane.NewIntentProcessor(controlplane.NewTrustSet([]string{actor}, zap.NewNop()), fixture.store, nil, controlplane.IntentProcessorConfig{EnabledDomains: map[string]bool{"secret": true}}, zap.New(core))
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: actor, PubKey: actor, Method: auth.MethodNIP98})
			for _, name := range []string{"bahia_create_secret", "bahia_update_secret"} {
				rejected := callRegisteredBoundaryTool(t, server, ctx, name, map[string]any{"service_id": serviceID.String(), "secret_id": secretID.String(), "name": "TOKEN", "value": sentinel})
				require.True(t, rejected.IsError)
				encoded, err := json.Marshal(rejected)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), sentinel)
			}
			captured, err := json.Marshal(logs.All())
			require.NoError(t, err)
			require.NotContains(t, string(captured), sentinel)
		})
	}
}
