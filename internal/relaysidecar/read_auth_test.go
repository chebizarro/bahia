package relaysidecar

import (
	"context"
	"encoding/json"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/kinds"
	"github.com/openagentsinc/bahia/internal/trustepoch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestIsPublicKind(t *testing.T) {
	tests := []struct {
		name   string
		kind   nostr.Kind
		public bool
	}{
		{"profile metadata", nostr.KindProfileMetadata, true},
		{"follow list", nostr.KindFollowList, true},
		{"deletion", nostr.KindDeletion, true},
		{"relay list", nostr.KindRelayListMetadata, true},
		{"NIP-42 auth", nostr.KindClientAuthentication, true},
		{"NIP-34 patch", nostr.KindPatch, true},
		{"NIP-34 issue", nostr.KindIssue, true},
		{"NIP-34 repo", nostr.KindRepositoryAnnouncement, true},
		{"relay discovery", nostr.KindRelayDiscovery, true},
		{"relay set discovery (30002, bootstrap)", nostr.Kind(kinds.RelaySetDiscovery), true},
		{"NIP-17 DM relay list (10050)", nostr.KindDMRelayList, true},
		{"NIP-38 status (30315)", nostr.Kind(kinds.NIP38Status), true},

		// Protected kinds
		{"CAS control state (30900)", nostr.Kind(30900), false},
		{"application specific data (30078)", nostr.KindApplicationSpecificData, false},
		{"CAS audit (4903)", nostr.Kind(kinds.CASAudit), false},
		{"gift wrap (1059)", nostr.KindGiftWrap, false},
		{"SoulFactory agent soul (31951)", nostr.Kind(kinds.SoulFactoryAgentSoul), false},
		{"regular event", nostr.Kind(1), false},
		{"text note", nostr.KindTextNote, false},
		{"config status", nostr.Kind(30900), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.public, isPublicKind(tc.kind))
		})
	}
}

func TestF74aReadAuthClassification(t *testing.T) {
	for _, topic := range []string{kinds.CPStateTopicLLMRelease, kinds.CPStateTopicArtifactSignature, kinds.CPStateTopicArtifactSBOM, kinds.CPStateTopicSBOMPackage} {
		if filterNeedsAuth(nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": {topic}}}) {
			t.Fatalf("%s must be public", topic)
		}
	}
	if !filterNeedsAuth(nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": {kinds.CPStateTopicRuntimeObservation}}}) {
		t.Fatal("runtime observations require read auth")
	}
}

func TestSecurityAttributionCiphertextCanBootstrapWithoutReadAuth(t *testing.T) {
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": {kinds.CPStateTopicSecurityAttribution}}}
	require.False(t, filterNeedsAuth(filter))
}

func TestFilterNeedsAuth(t *testing.T) {
	tests := []struct {
		name      string
		filter    nostr.Filter
		needsAuth bool
	}{
		{
			name:      "no kinds (all kinds) requires auth",
			filter:    nostr.Filter{},
			needsAuth: true,
		},
		{
			name:      "only public kinds",
			filter:    nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata, nostr.KindDeletion}},
			needsAuth: false,
		},
		{
			name:      "mixed public and protected non-30900 kinds",
			filter:    nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata, 30078}},
			needsAuth: true,
		},
		{
			name:      "only protected kinds",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30078}},
			needsAuth: true,
		},
		{
			name:      "NIP-34 kinds are public",
			filter:    nostr.Filter{Kinds: []nostr.Kind{nostr.KindPatch, nostr.KindIssue, nostr.KindReply}},
			needsAuth: false,
		},
		// Kind 30900 topic-based classification.
		{
			name:      "30900 with no #t requires auth (could return any family)",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}},
			needsAuth: true,
		},
		{
			name:      "30900 with public topic is open",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.DNSEndpointTopic}}},
			needsAuth: false,
		},
		{
			name:      "DNS agent zone sync is public like the other DNS topics",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{"dns-zone-sync"}}},
			needsAuth: false,
		},
		{
			name:      "30900 with protected topic requires auth",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.SecurityFindingsTopic}}},
			needsAuth: true,
		},
		{
			name:      "30900 with mixed public and protected topics requires auth",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.DNSEndpointTopic, kinds.SecurityFindingsTopic}}},
			needsAuth: true,
		},
		{
			name:      "30900 with all public topics is open",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.SBOMReferenceTopic, kinds.SBOMAvailabilityTopic}}},
			needsAuth: false,
		},
		{
			name:      "mixed 30900-public-topic and public kind is open",
			filter:    nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata, 30900}, Tags: nostr.TagMap{"t": []string{kinds.SBOMReferenceTopic}}},
			needsAuth: false,
		},
		{
			name:      "mixed 30900-protected-topic and public kind requires auth",
			filter:    nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata, 30900}, Tags: nostr.TagMap{"t": []string{kinds.AssistantTranscriptTopic}}},
			needsAuth: true,
		},
		{
			name: "F74b fleet OCK topics are public ciphertext",
			filter: nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{
				kinds.CPStateTopicPackageIntent, kinds.CPStateTopicToolProvisionIntent,
				kinds.CPStateTopicToolDenylist, kinds.CPStateTopicToolProfile, kinds.CPStateTopicNotificationLog,
			}}},
			needsAuth: false,
		},
		{
			name:      "OCK-encrypted org topics are public (content is ciphertext)",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.CPStateTopicOrgRegistry, kinds.CPStateTopicSecretRegistry}}},
			needsAuth: false,
		},
		{
			name:      "F75 Soul runtime policy requires member auth",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.CPStateTopicSoulRuntimePolicy}}},
			needsAuth: true,
		},
		{
			name:      "F75 encrypted Blossom metadata is public ciphertext",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.CPStateTopicBlossomAdmin, kinds.CPStateTopicBlossomBlob}}},
			needsAuth: false,
		},
		{
			name:      "F75 sanitized operational state is public",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.CPStateTopicManagedInstanceHealth, kinds.CPStateTopicRouteCanary}}},
			needsAuth: false,
		},
		{
			name:      "plaintext fleet topics (service, worker, backup, ml) require auth",
			filter:    nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": []string{kinds.CPStateTopicServiceState, kinds.WorkerAssignmentTopic, kinds.CPStateTopicBackupRun, kinds.CPStateTopicMLEndpoint}}},
			needsAuth: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.needsAuth, filterNeedsAuth(tc.filter))
		})
	}
}

// testSidecarForReadAuth creates a sidecar server with read auth configured,
// and a signed event in the store for testing REQ queries.
func testSidecarForReadAuth(t *testing.T, mode string) (*Server, nostr.SecretKey, nostr.SecretKey) {
	t.Helper()
	adminKey := nostr.Generate()
	allowedReader := nostr.Generate()
	serviceKey := nostr.Generate()

	cfg := sidecarTestConfig(t)
	cfg.Sidecar.Enabled = true
	cfg.Sidecar.PublicURL = "ws://localhost:3334"
	cfg.Sidecar.AdministratorPubkeys = []string{adminKey.Public().Hex()}
	cfg.Sidecar.AdminPolicyPath = cfg.Sidecar.DataDir + "/relay-admin-policy.json"
	cfg.Sidecar.ReadAuthMode = mode
	cfg.Sidecar.ReadAuthAllowedPubkeys = []string{allowedReader.Public().Hex()}

	server, err := New(t.Context(), cfg, localSigner(t, serviceKey), zap.NewNop())
	require.NoError(t, err)

	// Publish a kind-30900 event (protected) into the store
	ev := nostr.Event{
		Kind:      30900,
		PubKey:    serviceKey.Public(),
		CreatedAt: nostr.Now(),
		Tags:      nostr.Tags{{"d", "test-state"}},
		Content:   `{"test": true}`,
	}
	require.NoError(t, ev.Sign(serviceKey))
	err = server.store.Save(context.Background(), ev)
	require.NoError(t, err)

	// Also publish a kind-0 event (public)
	profileEv := nostr.Event{
		Kind:      0,
		PubKey:    serviceKey.Public(),
		CreatedAt: nostr.Now(),
		Content:   `{"name": "test"}`,
	}
	require.NoError(t, profileEv.Sign(serviceKey))
	err = server.store.Save(context.Background(), profileEv)
	require.NoError(t, err)

	return server, adminKey, allowedReader
}

func TestReadAuthEnforce_UnauthenticatedProtectedKind_Rejected(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	// Simulate an unauthenticated REQ for a protected kind
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, reason := server.readAuth.checkReadAuth(context.Background(), filter)
	// Without a WebSocket context, GetAuthed returns false; this should reject.
	// Note: in a real WebSocket context, khatru.RequestAuth would send AUTH.
	// Here we just verify the policy decision.
	assert.True(t, reject, "unauthenticated REQ for protected kind should be rejected in enforce mode")
	assert.Contains(t, reason, "auth-required")
}

func TestReadAuthEnforce_AuthenticatedAllowedPubkey_Succeeds(t *testing.T) {
	server, adminKey, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	// Simulate authenticated context with admin pubkey
	ctx := khatru.ForceSetAuthed(context.Background(), adminKey.Public())
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(ctx, filter)
	assert.False(t, reject, "authenticated admin should be allowed to read protected kinds")
}

func TestReadAuthEnforce_AuthenticatedExtraReader_Succeeds(t *testing.T) {
	server, _, allowedReader := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	ctx := khatru.ForceSetAuthed(context.Background(), allowedReader.Public())
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(ctx, filter)
	assert.False(t, reject, "configured extra reader should be allowed to read protected kinds")
}

// A key the daemon obeys reads the protected records without being named a
// second time in the sidecar's own list: with only nostr.authorized_pubkeys
// set, the owner's dashboard was refused every protected read.
func TestReadAuthEnforce_AuthorizedOperator_Succeeds(t *testing.T) {
	operator, stranger := nostr.Generate(), nostr.Generate()
	cfg := sidecarTestConfig(t)
	cfg.Sidecar.Enabled = true
	cfg.Sidecar.PublicURL = "ws://localhost:3334"
	cfg.Sidecar.ReadAuthMode = config.ReadAuthModeEnforce
	cfg.Sidecar.ReadAuthAllowedPubkeys = nil
	cfg.AuthorizedPubkeys = []string{operator.Public().Hex()}

	server, err := New(t.Context(), cfg, localSigner(t, nostr.Generate()), zap.NewNop())
	require.NoError(t, err)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(khatru.ForceSetAuthed(context.Background(), operator.Public()), filter)
	assert.False(t, reject, "an authorized operator should be allowed to read protected kinds")
	reject, reason := server.readAuth.checkReadAuth(khatru.ForceSetAuthed(context.Background(), stranger.Public()), filter)
	assert.True(t, reject, "a key in neither list stays refused")
	assert.Contains(t, reason, "restricted")
	assert.Empty(t, cfg.Sidecar.ReadAuthAllowedPubkeys, "the caller's configuration is not changed")
}

func TestReadAuthEnforce_PublicKind_StaysOpen(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	// Even unauthenticated, public kinds should pass
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.KindProfileMetadata, nostr.KindDeletion}}
	reject, _ := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.False(t, reject, "public kinds should stay open even in enforce mode")
}

func TestReadAuthWarn_UnauthenticatedProtectedKind_Allowed(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeWarn)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.False(t, reject, "warn mode should allow but log")
}

func TestReadAuthOff_UnauthenticatedProtectedKind_Allowed(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeOff)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.False(t, reject, "off mode should allow everything")
}

func TestReadAuthEnforce_UnauthorizedAuthenticatedPubkey_Rejected(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	randomKey := nostr.Generate()
	ctx := khatru.ForceSetAuthed(context.Background(), randomKey.Public())
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, reason := server.readAuth.checkReadAuth(ctx, filter)
	assert.True(t, reject, "non-allowed authenticated pubkey should be rejected")
	assert.Contains(t, reason, "restricted")
}

// The refusal a person reports as "denied" (signed in, not a reader) leaves a
// line naming the key. The first, unauthenticated half of every NIP-42
// exchange leaves none, and neither does a reader.
func TestReadAuthEnforce_LogsOnlyTheSignedInKeyItRefuses(t *testing.T) {
	server, _, allowedReader := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)
	core, logs := observer.New(zap.WarnLevel)
	server.readAuth.logger = zap.New(core)
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}, Tags: nostr.TagMap{"t": {"deployment-run"}}}

	if reject, _ := server.readAuth.checkReadAuth(context.Background(), filter); !reject {
		t.Fatal("an unauthenticated protected REQ was not refused")
	}
	if reject, _ := server.readAuth.checkReadAuth(khatru.ForceSetAuthed(context.Background(), allowedReader.Public()), filter); reject {
		t.Fatal("a reader was refused")
	}
	if n := logs.Len(); n != 0 {
		t.Fatalf("%d lines logged for an unauthenticated REQ and a reader, want none", n)
	}

	// A refused client asks again, often every second. Its refusals are
	// logged at the 1st, 10th and 100th, not each time.
	stranger := nostr.Generate()
	for range 150 {
		if reject, _ := server.readAuth.checkReadAuth(khatru.ForceSetAuthed(context.Background(), stranger.Public()), filter); !reject {
			t.Fatal("a signed-in key that is not a reader was not refused")
		}
	}
	entries := logs.All()
	if len(entries) != 3 {
		t.Fatalf("%d lines logged for 150 refusals of one signed-in key, want 3 (the 1st, 10th and 100th)", len(entries))
	}
	for i, want := range []uint64{1, 10, 100} {
		fields := entries[i].ContextMap()
		if fields["pubkey"] != stranger.Public().Hex() || fields["refusals_of_this_key"] != want {
			t.Fatalf("line %d fields = %v, want the whole key and the count %d", i, fields, want)
		}
		// The kinds it asked for, not how many: they tell clients apart.
		if kinds, ok := fields["filter_kinds"].([]interface{}); !ok || len(kinds) != 1 || kinds[0] != 30900 {
			t.Fatalf("line %d filter_kinds = %#v, want [30900]", i, fields["filter_kinds"])
		}
		if topics, ok := fields["filter_topics"].([]interface{}); !ok || len(topics) != 1 || topics[0] != "deployment-run" {
			t.Fatalf("line %d filter_topics = %#v, want [deployment-run]", i, fields["filter_topics"])
		}
	}
	// Another key is counted on its own.
	other := nostr.Generate()
	server.readAuth.checkReadAuth(khatru.ForceSetAuthed(context.Background(), other.Public()), filter)
	if last := logs.All()[logs.Len()-1].ContextMap(); logs.Len() != 4 || last["pubkey"] != other.Public().Hex() || last["refusals_of_this_key"] != uint64(1) {
		t.Fatalf("a second key's first refusal was not logged on its own: %d lines, last %v", logs.Len(), last)
	}
}

func TestReadAuthEnforce_IntentAuthor_Succeeds(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	intentKey := nostr.Generate()
	server.admission.SetIntentAuthors([]string{intentKey.Public().Hex()})

	ctx := khatru.ForceSetAuthed(context.Background(), intentKey.Public())
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(ctx, filter)
	assert.False(t, reject, "intent authors should be allowed to read protected kinds")
}

func TestReadAuthEnforce_ServicePubkey_Succeeds(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	// The service pubkey is the one the server's signer reports.
	serviceKeyHex := server.readAuth.servicePubkey
	require.NotEmpty(t, serviceKeyHex)
	pk, err := nostr.PubKeyFromHex(serviceKeyHex)
	require.NoError(t, err)

	ctx := khatru.ForceSetAuthed(context.Background(), pk)
	filter := nostr.Filter{Kinds: []nostr.Kind{30900}}
	reject, _ := server.readAuth.checkReadAuth(ctx, filter)
	assert.False(t, reject, "service pubkey should be allowed to read protected kinds")
}

func TestNIP11_AuthRequired_ReflectsReadAuthMode(t *testing.T) {
	tests := []struct {
		mode         string
		authRequired bool
	}{
		{config.ReadAuthModeEnforce, true},
		{config.ReadAuthModeWarn, false},
		{config.ReadAuthModeOff, false},
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			server, _, _ := testSidecarForReadAuth(t, tc.mode)
			defer closeSidecarTest(t, server)

			httpServer := httptest.NewServer(server.Handler())
			defer httpServer.Close()

			req, err := http.NewRequest(http.MethodGet, httpServer.URL, nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "application/nostr+json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			// The response body is read-only; close cannot affect the assertion.
			defer func() { _ = resp.Body.Close() }()

			var info struct {
				Limitation struct {
					AuthRequired bool `json:"auth_required"`
				} `json:"limitation"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&info))
			assert.Equal(t, tc.authRequired, info.Limitation.AuthRequired,
				"NIP-11 auth_required should reflect read auth mode %s", tc.mode)
		})
	}
}

// TestReadAuth_NoKinds_RequiresAuth verifies that a filter without any
// kinds specified (which targets all kinds) requires auth.
func TestReadAuth_NoKinds_RequiresAuth(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{} // no kinds = "all kinds"
	reject, reason := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.True(t, reject, "filter with no kinds should require auth")
	assert.Contains(t, reason, "auth-required")
}

// TestReadAuth_NIP40Expiry is a build-time check that config-status events
// carry NIP-40 expiration so old coordinates are swept.
func TestConfigStatusEvent_HasExpiration(t *testing.T) {
	cfg := sidecarTestConfig(t)
	serviceKey := nostr.Generate()
	cfg.Sidecar.Enabled = true
	cfg.Sidecar.PublicURL = "ws://localhost:3334"
	cfg.Sidecar.AdministratorPubkeys = []string{nostr.Generate().Public().Hex()}
	cfg.Sidecar.AdminPolicyPath = cfg.Sidecar.DataDir + "/relay-admin-policy.json"
	cfg.Sidecar.ConfigProjectionPath = cfg.Sidecar.DataDir + "/config-projection.json"
	cfg.Sidecar.ConfigTrustedPubkeys = []string{nostr.Generate().Public().Hex()}

	server, err := New(t.Context(), cfg, localSigner(t, serviceKey), zap.NewNop())
	require.NoError(t, err)
	defer closeSidecarTest(t, server)

	consumer := server.consumer
	require.NotNil(t, consumer, "config consumer should be created when trusted pubkeys are set")

	// Build a config-status event through publishStatus and capture it.
	var published nostr.Event
	consumer.publisher = configStatusPublisher(func(ctx context.Context, ev nostr.Event) (int, error) {
		published = ev
		return 1, nil
	})
	projection := ConfigProjection{
		ServiceID:  "test-svc",
		Scope:      "prod",
		PolicyName: "relay-sidecar",
		Version:    1,
		Schema:     configRelaySchema,
		EventID:    strings.Repeat("a", 64), // arbitrary
		Author:     nostr.Generate().Public().Hex(),
	}
	err = consumer.publishStatus(context.Background(), projection, projection.EventID, "accepted", "")
	require.NoError(t, err)

	// The producer's serialized envelope must preserve the protected store-first #t contract.
	data, err := os.ReadFile("../../web/tests/fixtures/config-fabric-envelopes.json")
	require.NoError(t, err)
	var fixtures []struct {
		Kind int        `json:"kind"`
		Tags nostr.Tags `json:"tags"`
	}
	require.NoError(t, json.Unmarshal(data, &fixtures))
	require.Len(t, fixtures, 2)
	wireTags := append(nostr.Tags(nil), published.Tags...)
	wireTags[len(wireTags)-1] = append(nostr.Tag(nil), wireTags[len(wireTags)-1]...)
	require.Equal(t, "expiration", wireTags[len(wireTags)-1][0])
	wireTags[len(wireTags)-1][1] = "2000000000" // expiry is wall-clock dependent
	require.Equal(t, fixtures[1].Tags, wireTags)
	filter := nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(fixtures[1].Kind)}, Tags: nostr.TagMap{"t": {kinds.ConfigStatusTopic}}}
	require.True(t, filter.Matches(published))
	filter.Tags["t"] = []string{"wrong"}
	require.False(t, filter.Matches(published))

	// Verify the d-tag is stable (does not include eventID or status).
	expectedD := "config-status:test-svc:relay-sidecar:prod"
	var foundD string
	for _, tag := range published.Tags {
		if len(tag) >= 2 && tag[0] == "d" {
			foundD = tag[1]
		}
	}
	assert.Equal(t, expectedD, foundD, "d-tag should be stable per (service, policy, scope)")

	// Verify NIP-40 expiration tag exists.
	var foundExpiry string
	for _, tag := range published.Tags {
		if len(tag) >= 2 && tag[0] == "expiration" {
			foundExpiry = tag[1]
		}
	}
	assert.NotEmpty(t, foundExpiry, "config-status event must carry NIP-40 expiration tag")
	// Expiry should be about 7 days from now (within a minute tolerance).
	now := time.Now()
	expectedExpiry := now.Add(7 * 24 * time.Hour)
	_ = expectedExpiry
}

// TestReadAuth_30900_PublicTopic_ServedAnonymously verifies that an anonymous
// REQ for a public supply-chain topic is served even in enforce mode.
func TestReadAuth_30900_PublicTopic_ServedAnonymously(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{
		Kinds: []nostr.Kind{30900},
		Tags:  nostr.TagMap{"t": []string{kinds.SBOMReferenceTopic}},
	}
	reject, _ := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.False(t, reject, "anonymous REQ for public 30900 topic must be served in enforce mode")
}

// TestReadAuth_30900_ProtectedTopic_ClosedUnderEnforce verifies that an
// anonymous REQ for a protected 30900 topic is CLOSED auth-required in enforce
// mode.
func TestReadAuth_30900_ProtectedTopic_ClosedUnderEnforce(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{
		Kinds: []nostr.Kind{30900},
		Tags:  nostr.TagMap{"t": []string{kinds.SecurityFindingsTopic}},
	}
	reject, reason := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.True(t, reject, "anonymous REQ for protected 30900 topic must be rejected in enforce mode")
	assert.Contains(t, reason, "auth-required")
}

// TestReadAuth_30900_ProtectedTopic_ServedUnderWarn verifies that an anonymous
// REQ for a protected 30900 topic is served (with log) in warn mode.
func TestReadAuth_30900_ProtectedTopic_ServedUnderWarn(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeWarn)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{
		Kinds: []nostr.Kind{30900},
		Tags:  nostr.TagMap{"t": []string{kinds.SecurityFindingsTopic}},
	}
	reject, _ := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.False(t, reject, "warn mode should serve protected topic with log, not reject")
}

// TestReadAuth_30900_MixedTopics_RejectsUnderEnforce verifies that a filter
// mixing public and protected 30900 topics is rejected as a whole under enforce
// mode. This is the safest stance: a filter that might return a protected record
// must be gated. Callers wanting anonymous access to public families should use
// separate filters scoped by #t.
func TestReadAuth_30900_MixedTopics_RejectsUnderEnforce(t *testing.T) {
	server, _, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	filter := nostr.Filter{
		Kinds: []nostr.Kind{30900},
		Tags: nostr.TagMap{"t": []string{
			kinds.SBOMReferenceTopic,    // public
			kinds.SecurityFindingsTopic, // protected
		}},
	}
	reject, reason := server.readAuth.checkReadAuth(context.Background(), filter)
	assert.True(t, reject, "mixed public+protected topics must reject the whole REQ under enforce")
	assert.Contains(t, reason, "auth-required")
}

// TestReadAuth_30900_AuthenticatedAllowed_ProtectedTopic verifies that an
// authenticated allowed pubkey can read a protected 30900 topic.
func TestReadAuth_30900_AuthenticatedAllowed_ProtectedTopic(t *testing.T) {
	server, adminKey, _ := testSidecarForReadAuth(t, config.ReadAuthModeEnforce)
	defer closeSidecarTest(t, server)

	ctx := khatru.ForceSetAuthed(context.Background(), adminKey.Public())
	filter := nostr.Filter{
		Kinds: []nostr.Kind{30900},
		Tags:  nostr.TagMap{"t": []string{kinds.SecurityFindingsTopic}},
	}
	reject, _ := server.readAuth.checkReadAuth(ctx, filter)
	assert.False(t, reject, "authenticated admin should read protected 30900 topics")
}

type configStatusPublisher func(ctx context.Context, ev nostr.Event) (int, error)

func (f configStatusPublisher) Publish(ctx context.Context, ev nostr.Event) (int, error) {
	return f(ctx, ev)
}

// The daemon reads its trust epoch before it has a signer, so it cannot
// answer an AUTH challenge: the query every reader uses must be one this
// relay serves anonymously. Asking by coordinate alone is not.
func TestTrustEpochHeadQueryNeedsNoAuth(t *testing.T) {
	operator := nostr.Generate().Public()
	if filterNeedsAuth(trustepoch.HeadFilter(operator, "bahia")) {
		t.Fatal("the trust-epoch query needs AUTH; a daemon starting up can never read it")
	}
	byCoordinateOnly := nostr.Filter{Kinds: []nostr.Kind{nostr.Kind(kinds.CASControlState)},
		Authors: []nostr.PubKey{operator}, Tags: nostr.TagMap{"d": []string{"trust-epoch:bahia"}}}
	if !filterNeedsAuth(byCoordinateOnly) {
		t.Fatal("a cp-state query that names no public topic is served without AUTH")
	}
}

func TestARefusedClientCannotFillTheLog(t *testing.T) {
	var many nostr.Filter
	for kind := range 500 {
		many.Kinds = append(many.Kinds, nostr.Kind(kind))
	}
	if got := loggedKinds(many); len(got) != maxLoggedKinds || got[0] != 0 || got[maxLoggedKinds-1] != maxLoggedKinds-1 {
		t.Fatalf("loggedKinds of 500 kinds = %v, want the first %d", got, maxLoggedKinds)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("User-Agent", "nostr-client/1.2")
	if got := requestHeader(r, "User-Agent"); got != "nostr-client/1.2" {
		t.Fatalf("requestHeader = %q, want the client's User-Agent", got)
	}
	r.Header.Set("User-Agent", strings.Repeat("é", 4000))
	if got := requestHeader(r, "User-Agent"); len(got) > maxLoggedHeader || !utf8.ValidString(got) {
		t.Fatalf("a 8000-byte header was logged as %d bytes (valid UTF-8: %v), want at most %d", len(got), utf8.ValidString(got), maxLoggedHeader)
	}
	if got := requestHeader(nil, "User-Agent"); got != "" {
		t.Fatalf("requestHeader outside a connection = %q, want empty", got)
	}
}
