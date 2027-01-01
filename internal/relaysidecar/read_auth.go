package relaysidecar

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"github.com/openagentsinc/bahia/internal/config"
	"github.com/openagentsinc/bahia/internal/kinds"
	"go.uber.org/zap"
)

// readAuthPolicy implements NIP-42 read-side authentication for the sidecar
// relay. Non-public kinds — and protected cp-state topics within kind
// 30900 — require the requester to have authenticated via NIP-42 and be in the
// allowed reader set.
//
// Kind 30900 (CASControlState) is shared by many families. The policy classifies
// 30900 reads by the single-letter "t" topic tag in the filter, not by kind
// alone. Filters that include a public #t topic are served anonymously; those
// targeting protected topics require auth. A 30900 filter with no #t is treated
// as protected (it could return any family).
//
// Allowed readers:
//   - admin allowlist pubkeys (NIP-86)
//   - intent authors (TrustSet-derived, from setintentauthors)
//   - the daemon's service pubkey
//   - configured ReadAuthAllowedPubkeys (fleet operators)
//   - the daemon's authorized operators (nostr.authorized_pubkeys)
//
// The mode controls behaviour:
//   - "enforce": CLOSED auth-required for unauthenticated protected-kind REQs
//     and COUNTs; NIP-11 advertises auth_required (the default)
//   - "warn":    log but allow (explicit migration opt-out)
//   - "off":     no read-side auth
//
// Readers that only need public topics (FIPS bridge, DNS agent zone reads,
// the web's pre-login bootstrap) are unaffected by enforce. CLI fleet reads
// authenticate with the configured operator signer.
// Every reader of a protected topic or non-public kind must answer the NIP-42
// challenge with a pubkey in the allowed set above: the daemon with its
// service key, operators and org members through the intent-authors sync
// (NIP-86 setintentauthors from the daemon's TrustSet), and every other
// service key (SoulFactory controller, pinned runtimes, loom workers, HiveCI
// runner) through read_auth_allowed_pubkeys or the NIP-86 allowed list. See
// docs/relay-sidecar.md "Upgrade note" and the per-topic classification in
// publicCPStateTopics.
type readAuthPolicy struct {
	mode          string // enforce | warn | off
	servicePubkey string
	admission     *policy // shares intent authors and admin policy
	logger        *zap.Logger

	// extraReaders are additional pubkeys allowed to read protected kinds,
	// beyond the admin and intent-author sets. Populated from config at init.
	extraReadersMu sync.RWMutex
	extraReaders   map[string]bool

	// denied counts the refusals of each signed-in key since start.
	deniedMu sync.Mutex
	denied   map[string]uint64
}

// withAuthorizedOperatorsAsReaders returns the sidecar settings with the
// daemon's authorized operators (nostr.authorized_pubkeys) added to the
// reader list. A key the daemon obeys may read what the daemon publishes.
// Without this the two lists are kept by hand in the same file, and a
// rewrite that fills one and leaves the other empty locks the owner out of
// the dashboard while the daemon still takes his intents.
func withAuthorizedOperatorsAsReaders(nostrCfg config.NostrConfig) config.RelaySidecarConfig {
	cfg := nostrCfg.Sidecar
	readers := make([]string, 0, len(cfg.ReadAuthAllowedPubkeys)+len(nostrCfg.AuthorizedPubkeys))
	readers = append(readers, cfg.ReadAuthAllowedPubkeys...)
	cfg.ReadAuthAllowedPubkeys = append(readers, nostrCfg.AuthorizedPubkeys...)
	return cfg
}

func newReadAuthPolicy(cfg config.RelaySidecarConfig, admission *policy, logger *zap.Logger) *readAuthPolicy {
	extra := make(map[string]bool, len(cfg.ReadAuthAllowedPubkeys))
	for _, pk := range cfg.ReadAuthAllowedPubkeys {
		pk = strings.ToLower(strings.TrimSpace(pk))
		if pk != "" {
			extra[pk] = true
		}
	}
	return &readAuthPolicy{
		mode:          cfg.NormalizedReadAuthMode(),
		servicePubkey: admission.servicePubkey,
		admission:     admission,
		logger:        logger,
		extraReaders:  extra,
	}
}

// publicKinds are non-30900 kinds that remain readable without authentication.
// These are standard Nostr discovery/profile/status kinds and open interop
// kinds. Anything else (30078 app data, 4903 audit, 1059 gift wraps, the
// SoulFactory and loom families, ...) requires NIP-42 regardless of topic.
var publicKinds = func() []nostr.Kind {
	return []nostr.Kind{
		nostr.KindProfileMetadata,           // 0: profiles
		nostr.KindFollowList,                // 3: follow lists
		nostr.KindDeletion,                  // 5: deletion requests
		nostr.KindRelayListMetadata,         // 10002: NIP-65 relay lists
		nostr.KindDMRelayList,               // 10050: NIP-17 inbox relay lists
		nostr.Kind(kinds.RelaySetDiscovery), // 30002: relay set discovery (bootstrap)
		nostr.Kind(kinds.NIP38Status),       // 30315: NIP-38 operational status (worker/assistant health)
		nostr.KindRelayDiscovery,            // 30166: relay discovery
		nostr.KindRepositoryAnnouncement,    // 30617: NIP-34 git repos
		nostr.KindRepositoryState,           // 30618: NIP-34 git state
		nostr.KindClientAuthentication,      // 22242: NIP-42 auth events
	}
}()

// publicKindRanges are ranges of kinds that are always public.
// NIP-34 collaboration kinds (1617-1633) are open interop.
var publicKindRanges = [][2]nostr.Kind{
	{1617, 1633}, // NIP-34: patches, PRs, issues, status
}

// publicCPStateTopics are cp-state 30900 topics readable without NIP-42 auth.
//
// Classification rationale — a topic is public when:
//   - an anonymous reader needs it (FIPS bridge, CLI NostrClient, web bootstrap), OR
//   - the content is always encrypted (OCK), so relay-level read auth is redundant, OR
//   - it is a supply-chain attestation consumed by external verifiers.
//
// A topic is protected when:
//   - it contains sensitive operational detail (security findings, secrets), OR
//   - it is operator-only config (relay-settings, config-status), OR
//   - it contains private conversation content (assistant transcripts).
//
// Per-topic decisions:
//
//	dns-endpoint, dns-zone, dns-zone-sync, dns-policy, dns-backend — PUBLIC:
//	  FIPS bridge reads anonymously; pkg/discovery WithAuthSigner is optional;
//	  web pre-login bootstrap reads these for the DNS dashboard; the DNS agent
//	  applies dns-zone-sync with a key the sidecar need not admit.
//
//	service-state, service-registry, environment-registry — PROTECTED:
//	  Plaintext fleet inventory requires an admitted NIP-42 reader.
//
//	artifact-registry, build-registry, deployment-intent, deployment-run,
//	policy-registry, package-repository, package-artifact, package-promotion — PROTECTED:
//	  These are plaintext fleet state.
//
//	worker-state, worker-assignment, worker-drain, worker-eligibility,
//	worker-cleanup — PROTECTED:
//	  Worker placement and lifecycle are plaintext fleet state; separate loom
//	  advertisements remain open interop.
//
//	sbom-reference, sbom-availability — PUBLIC (as 30900 topics):
//	  Supply-chain attestations consumed by the security scanner and external verifiers.
//	  The 30078/30004 SBOM documents stay behind kind-level auth because 30078
//	  also carries operator config documents.
//
//	security-scan-status, security-summary — PUBLIC:
//	  Observable security posture, no detailed vulnerability data.
//
//	assistant-status — PUBLIC (and kind 30315 NIP-38 status is a public kind):
//	  Worker health/adverts; web pre-login reads these.
//
//	continuity-heartbeat — PUBLIC:
//	  Monitoring observable, web pre-login bootstrap.
//
//	org-registry, org-member, org-invite, org-key-envelope — PUBLIC:
//	  Content is OCK-encrypted; the ciphertext envelope is not sensitive.
//	  Relay-level read auth is redundant for encrypted content.
//
//	secret-registry, notification-channel — PUBLIC:
//	  Content is OCK-encrypted; same rationale as org families.
//
//	llm-route, llm-state — PUBLIC:
//	  Web pre-login bootstrap reads LLM routing state.
//
//	backup-*, ml-* — PROTECTED:
//	  Backup and model pipeline records are plaintext fleet state.
//
//	security-findings, security-audit — PROTECTED:
//	  Detailed vulnerability data and audit logs; sensitive.
//
//	assistant-transcript — PROTECTED:
//	  Private conversation content.
//
//	relay-settings — PROTECTED:
//	  Operator relay policy, admin-only.
//
//	config-status — PROTECTED:
//	  Config-fabric operator state, admin-only.
//
//	assistant-session — PROTECTED:
//	  Session recovery data, private.
var publicCPStateTopics = map[string]bool{
	"trust-epoch": true, // operator-root-signed bootstrap trust transition
	// DNS — anonymous readers (FIPS bridge, pkg/discovery). dns-zone-sync is
	// the per-zone record set the DNS agent subscribes to with its own key
	// (cmd/bahia-dns-agent, dns_canonical_publisher.PublishZoneSync); it
	// carries the same records as the public dns-zone/dns-endpoint topics.
	kinds.DNSZoneTopic:     true,
	kinds.DNSEndpointTopic: true,
	kinds.DNSPolicyTopic:   true,
	kinds.DNSBackendTopic:  true,
	"dns-zone-sync":        true,

	// SBOM — supply-chain attestations, external verifiers.
	kinds.SBOMReferenceTopic:    true,
	kinds.SBOMAvailabilityTopic: true,

	// Security observable — posture summary, no detailed findings.
	kinds.SecurityScanStatusTopic: true,
	kinds.SecuritySummaryTopic:    true,

	// Monitoring — assistant health, continuity heartbeat.
	kinds.AssistantStatusTopic:     true,
	kinds.ContinuityHeartbeatTopic: true,

	// OCK-encrypted families — content is ciphertext; read auth is redundant.
	kinds.CPStateTopicOrgRegistry:                 true,
	kinds.CPStateTopicOrgMemberRegistry:           true,
	kinds.CPStateTopicOrgInviteRegistry:           true,
	kinds.CPStateTopicOrgKeyEnvelope:              true,
	kinds.CPStateTopicSecretRegistry:              true,
	kinds.CPStateTopicNotificationChannelRegistry: true,

	// B2 families: payment records and security findings/
	// schedules/finding-details are OCK-encrypted (fleet scope); ciphertext only.
	kinds.CPStateTopicPaymentRecord:         true,
	kinds.CPStateTopicSecurityFinding:       true,
	kinds.CPStateTopicSecuritySchedule:      true,
	kinds.CPStateTopicSecurityFindingDetail: true,
	// Attribution payloads are org-OCK ciphertext; the signed coordinate carries
	// only org, subject type and a content digest.
	kinds.CPStateTopicSecurityAttribution: true,
	// Supply-chain records are public to external verifiers; release payloads
	// are OCK ciphertext. Runtime observations remain protected fleet state.
	kinds.CPStateTopicLLMRelease:        true,
	kinds.CPStateTopicArtifactSignature: true,
	kinds.CPStateTopicArtifactSBOM:      true,
	kinds.CPStateTopicSBOMPackage:       true,
	// Runtime observables are sanitized before publication.
	kinds.CPStateTopicManagedInstanceHealth: true,
	kinds.CPStateTopicRouteCanary:           true,
	// Blossom records are OCK ciphertext; relay-level auth is redundant.
	kinds.CPStateTopicBlossomAdmin:        true,
	kinds.CPStateTopicBlossomBlob:         true,
	kinds.CPStateTopicPackageIntent:       true,
	kinds.CPStateTopicToolProvisionIntent: true,
	kinds.CPStateTopicToolDenylist:        true,
	kinds.CPStateTopicToolProfile:         true,
	kinds.CPStateTopicNotificationLog:     true,

	// Protected topics (NOT in this map):
	//   plaintext service, artifact, deployment, policy, package, worker,
	//   backup, ML and LLM fleet state
	//   security-findings, security-audit — detailed vulnerability data
	//   assistant-transcript — private conversation content
	//   assistant-session — session recovery data
	//   soul-factory-saga-run — governed provisioning saga progress
	//   soul-factory-adapter-ledger — governed provisioning adapter ledger,
	//     fleet-OCK ciphertext
	//   soul-factory-runtime-policy — plaintext controller and pinned runtime
	//     pubkeys
	//   runtime-observation — runtime observations (F74a)
	//   relay-settings — operator relay policy
	//   config-status — config-fabric state (admin-only)
}

// isPublicKind reports whether the kind is always readable without auth.
// Kind 30900 (CASControlState) is NOT public by kind alone; it is classified
// by the #t topic tags in the filter (see filterNeedsAuth).
func isPublicKind(kind nostr.Kind) bool {
	if slices.Contains(publicKinds, kind) {
		return true
	}
	for _, r := range publicKindRanges {
		if kind >= r[0] && kind <= r[1] {
			return true
		}
	}
	return false
}

// filterNeedsAuth reports whether a filter targets any non-public kind or
// any protected cp-state topic.
//
// Decision for mixed public/protected in a single filter: if any topic in the
// filter is protected (or no #t is specified for a 30900 filter), the entire
// filter requires auth. This is the safest stance — a filter that might return
// a protected record must be gated. Callers that want anonymous access to
// public 30900 families should use separate filters scoped by #t.
func filterNeedsAuth(filter nostr.Filter) bool {
	if len(filter.Kinds) == 0 {
		// No kind filter means "all kinds" which includes protected ones.
		return true
	}
	for _, kind := range filter.Kinds {
		if kind == nostr.Kind(kinds.CASControlState) {
			// Kind 30900: classify by #t topic tags, not by kind alone.
			topics := filter.Tags["t"]
			if len(topics) == 0 {
				// No topic scoping — could return any family including protected ones.
				return true
			}
			for _, topic := range topics {
				if !publicCPStateTopics[topic] {
					return true
				}
			}
			continue
		}
		if !isPublicKind(kind) {
			return true
		}
	}
	return false
}

// checkReadAuth enforces NIP-42 read-side auth for a REQ filter.
// Returns (reject, reason) like khatru's OnRequest hook.
func (r *readAuthPolicy) checkReadAuth(ctx context.Context, filter nostr.Filter) (bool, string) {
	if r.mode == config.ReadAuthModeOff {
		return false, ""
	}
	if !filterNeedsAuth(filter) {
		return false, ""
	}

	authedPubkey, isAuthed := khatru.GetAuthed(ctx)
	if isAuthed && r.isAllowedReader(authedPubkey.Hex()) {
		return false, ""
	}

	reason := "auth-required: this relay requires NIP-42 authentication to read fleet state"
	if isAuthed {
		// Authenticated but not in the allowed set.
		reason = fmt.Sprintf("restricted: pubkey %s is not authorized to read protected kinds", authedPubkey.Hex()[:16])
	}

	if r.mode == config.ReadAuthModeWarn {
		r.logger.Warn("read auth would reject REQ (warn mode)",
			zap.Bool("authenticated", isAuthed),
			zap.String("reason", reason))
		return false, ""
	}

	// enforce mode. Khatru issues the NIP-42 challenge itself for every
	// "auth-required:" refusal (REQ, COUNT and NEG-OPEN), so the policy only
	// returns the reason.
	if isAuthed {
		// A signed-in key that is not a reader is the one refusal a person
		// sees as "denied" and reports; it was not in the log at all. (An
		// unauthenticated REQ is the first half of every NIP-42 exchange and
		// is not logged.)
		//
		// A client that is refused asks again, some of them every second:
		// the first version of this line was written 2586 times in fifteen
		// minutes for one key. A key's refusals are logged at the 1st, 10th,
		// 100th and so on, with the count.
		if count, say := r.noteDeniedReader(authedPubkey.Hex()); say {
			r.logger.Warn("read auth refused a signed-in key that is not a reader",
				zap.String("pubkey", authedPubkey.Hex()),
				zap.String("remote_ip", khatru.GetIP(ctx)),
				zap.Ints("filter_kinds", loggedKinds(filter)),
				zap.Strings("filter_topics", loggedTopics(filter)),
				zap.String("user_agent", requestHeader(khatru.GetRequest(ctx), "User-Agent")),
				zap.String("origin", requestHeader(khatru.GetRequest(ctx), "Origin")),
				zap.Uint64("refusals_of_this_key", count))
		}
	}
	return true, reason
}

// maxLoggedKinds and maxLoggedHeader bound what a refused client can put in
// the log: it chooses both its filter and its headers.
const (
	maxLoggedKinds  = 8
	maxLoggedHeader = 120
)

// loggedKinds is the kinds a refused filter asked for. The kinds, with the
// client's User-Agent, are what tells one unknown client from another; the
// first version of the line logged only how many there were.
func loggedKinds(filter nostr.Filter) []int {
	kinds := make([]int, 0, min(len(filter.Kinds), maxLoggedKinds))
	for _, kind := range filter.Kinds {
		if len(kinds) == maxLoggedKinds {
			break
		}
		kinds = append(kinds, int(kind))
	}
	return kinds
}

// loggedTopics is the "t" tags a refused filter asked for: kind 30900 state
// is told apart by topic, not by kind.
func loggedTopics(filter nostr.Filter) []string {
	topics := make([]string, 0, min(len(filter.Tags["t"]), maxLoggedKinds))
	for _, topic := range filter.Tags["t"] {
		if len(topics) == maxLoggedKinds {
			break
		}
		topic = strings.ToValidUTF8(topic, "?")
		if len(topic) > maxLoggedHeader {
			topic = strings.ToValidUTF8(topic[:maxLoggedHeader], "")
		}
		topics = append(topics, topic)
	}
	return topics
}

// requestHeader is one header of the refused connection's opening request,
// cut to a length fit for a log line. r is nil outside a connection.
func requestHeader(r *http.Request, name string) string {
	if r == nil {
		return ""
	}
	value := strings.ToValidUTF8(r.Header.Get(name), "?")
	if len(value) > maxLoggedHeader {
		value = strings.ToValidUTF8(value[:maxLoggedHeader], "")
	}
	return value
}

// maxDeniedReaders bounds the keys whose refusals are counted. Any key can
// authenticate, so the set is not left to grow: when it is full it starts
// again, and a key still being refused is logged once more.
const maxDeniedReaders = 1024

// noteDeniedReader counts one refusal of key and says whether to log it: at
// the 1st, 10th, 100th, ... refusal.
func (r *readAuthPolicy) noteDeniedReader(key string) (uint64, bool) {
	r.deniedMu.Lock()
	defer r.deniedMu.Unlock()
	if r.denied == nil || (len(r.denied) >= maxDeniedReaders && r.denied[key] == 0) {
		r.denied = make(map[string]uint64)
	}
	r.denied[key]++
	count := r.denied[key]
	for n := count; ; n /= 10 {
		if n == 1 {
			return count, true
		}
		if n%10 != 0 {
			return count, false
		}
	}
}

// isAllowedReader reports whether pubkey is permitted to read protected kinds.
// Unlike the write-side admin.admits() which is open when the allowlist is
// empty, read auth requires the pubkey to be explicitly listed in one of the
// allowed sets.
func (r *readAuthPolicy) isAllowedReader(pubkey string) bool {
	if r.admission.trust != nil {
		if r.admission.trust.isPoisoned() {
			return false
		}
		if known, allowed := r.admission.trust.readDecision(pubkey); known {
			return allowed
		}
	}
	// Service pubkey is always allowed.
	if r.servicePubkey != "" && pubkey == r.servicePubkey && r.admission.trust == nil {
		return true
	}
	// Admin/operator: administrators and explicitly allowed pubkeys.
	if r.admission.admin != nil && r.isAdminOrAllowed(pubkey) {
		return true
	}
	// Intent authors (TrustSet-derived).
	if r.admission.admitsIntentAuthor(pubkey) {
		return true
	}
	// Extra configured readers (fleet operators).
	r.extraReadersMu.RLock()
	defer r.extraReadersMu.RUnlock()
	return r.extraReaders[pubkey]
}

// isAdminOrAllowed checks if the pubkey is an administrator or in the explicit
// allowed pubkey list. Unlike admin.admits(), this does NOT open to all when
// the allowlist is empty — read auth is deny-by-default.
func (r *readAuthPolicy) isAdminOrAllowed(pubkey string) bool {
	r.admission.admin.mu.RLock()
	defer r.admission.admin.mu.RUnlock()
	for _, admin := range r.admission.admin.state.Administrators {
		if admin == pubkey {
			return true
		}
	}
	for _, entry := range r.admission.admin.state.AllowedPubkeys {
		if entry.Pubkey == pubkey {
			return true
		}
	}
	return false
}

// ReadAuthHook returns a khatru OnRequest/OnCount hook that applies the
// sidecar's NIP-42 read policy outside a full sidecar: the given mode, the
// service pubkey, and an explicit reader allowlist. The Playwright test relay
// (cmd/bahia-test-relay) uses it so the web harness exercises the production
// default (enforce) against the same topic classification the sidecar ships.
func ReadAuthHook(mode, servicePubkey string, allowedReaders []string, logger *zap.Logger) func(ctx context.Context, filter nostr.Filter) (bool, string) {
	if logger == nil {
		logger = zap.NewNop()
	}
	cfg := config.RelaySidecarConfig{ReadAuthMode: mode, ReadAuthAllowedPubkeys: allowedReaders}
	admission := &policy{now: nostr.Now, servicePubkey: strings.ToLower(strings.TrimSpace(servicePubkey))}
	return newReadAuthPolicy(cfg, admission, logger).checkReadAuth
}
