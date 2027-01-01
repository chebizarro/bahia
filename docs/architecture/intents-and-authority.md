# Intents, trust and the daemon's reaction

Every control-plane mutation in Bahia is a **signed intent event** published by
the operator or user; the daemon subscribes to intents, validates and authorizes
them, applies side effects, and publishes the **canonical state** under its own
service key. Postgres, when configured, is a derived index written after the
canonical event and never required by any path described here.

Related pages: [outbox delivery](outbox-delivery.md) (how canonical events reach
relays), [confidential state](confidential-state.md) (encrypted domains),
[entity identity](entity-identity.md) (who mints ids), [web](web-store-first.md)
and [CLI/MCP](cli-and-mcp.md) (how clients produce intents).

## 1. Intent events

### 1.1 Kind and coordinate

An intent is a **kind `30900`** addressable event signed by the operator, with
`d` = the entity coordinate. The daemon's canonical state for the same entity is
also kind `30900`, signed by the **service pubkey**. The relay keeps the latest
event per `(kind, pubkey, d)`, so operator intents and daemon state occupy
separate coordinate spaces and never collide:

- `(30900, operator-pubkey, d=<coordinate>)` — desired state.
- `(30900, service-pubkey, d=<coordinate>)` — confirmed state.

### Service signing identity

The daemon opens one service signer at startup and injects it everywhere
([service-signer.md](service-signer.md), [service-identity.md](service-identity.md)).
The same signer signs control-plane events, projection and status events,
publisher-owned audit events, relay NIP-42 AUTH, and notification DMs. The
signer is selected by `nostr.signer.method`: `local` (the key in process),
`nip46` (any NIP-46 bunker, through a dedicated client key) or `nip55l` (a
desktop D-Bus signer). Startup verifies that the signer reports the configured
service pubkey (`nostr.public_key`) and refuses to start otherwise; the signer
supplies the pubkey used to scope canonical history. A signing refusal fails
the operation rather than falling back to a second signing key or a raw key.

Single-writer enforcement belongs to the signer, not to Bahia: Bahia sends
only standard NIP-46 requests and never calls signer-specific or management
methods for its own identity (for example a bunker may authorize exactly one
client key as writer). Bahia has no epoch, lease or cross-process fence
protocol of its own.

Event signing is separate from operations requiring raw key material. Secret
values belong in the [secret store](secret-store.md), reached with a separate
requester identity, never the service key. O1 org-state reads still derive
from the raw service key. Without in-process key material they fail closed
with `ErrServiceKeyMaterialRequired` (never silently skipped); their migration
is tracked in bahia-cd0wr.4.x. Assistant transcripts and the confidential-state
dedupe HMAC use [system credentials](secret-store.md#system-credentials) held
in Signet.

SBOM attestations are standard Nostr events: the exact canonical in-toto
statement is the content of a `4903` (`CAS_AUDIT`, `domain=sbom`,
`type=attestation`) event whose tags repeat the subject and SBOM digests
([event spec](../event-spec.md)). Any service signer signs it with standard
`sign_event`. Historical DSSE envelopes remain verifiable with the service
pubkey alone and are never produced again.

### 1.2 Level-triggered desired state

The relay keeps only the newest intent per author and coordinate, so a daemon
that was offline may see an update or a delete without ever having seen the
create. The processor therefore **reconciles the entity toward the newest trusted
intent's complete desired state**; it does not replay an operation log.

- `op` (`create`, `update`, `delete`, plus domain verbs such as `deploy`,
  `rollback`, `approve`) is **advisory**: it selects error messages and the
  side-effect path, never a precondition on earlier ops.
- Create and update content is the **complete desired state**, not a diff.
- Delete content is `{"deleted": true, "id": "<entity-id>"}`. The daemon runs
  cleanup side effects and publishes a `30900` tombstone (`deleted: true`) under
  the service key. NIP-09 is not used for entity deletion: the tombstone is the
  record that the entity was removed deliberately.

### 1.3 Tag grammar

```json
{
  "kind": 30900,
  "tags": [
    ["d", "<entity-coordinate>"],
    ["domain", "service"],
    ["schema", "bahia.intent.service.v1"],
    ["t", "bahia-intent"],
    ["t", "service-registry"],
    ["op", "create"],
    ["org", "<org-uuid>"],
    ["intent_id", "<uuidv7>"]
  ],
  "content": "{\"id\":\"<entity-uuid>\",\"name\":\"api\",...}"
}
```

- `d` — entity coordinate per `docs/event-spec.md` (`<service-id>`,
  `service:<sid>:environment:<eid>`, `artifact:<id>`, ...).
- `domain` — the handler family (see §3.4 for the registered list).
- `schema` — `bahia.intent.<domain>.v1`; the daemon's state schema is
  `bahia.cp-state.v1`.
- `t` — `bahia-intent` plus the domain topic. **Relays index only
  single-letter tags**; every REQ filter scopes by `#t`, never by `#domain` or
  `#schema` (the `TestNoNewMultiLetterREQFilters` ratchet enforces this).
- `org` — the org the entity belongs to; fleet-only domains (DNS, ML, worker,
  relay, tool) omit it and authorize against the fleet operator list.
- `intent_id` — UUIDv7 minted by the client per attempt, carried in tags and
  content. It is for **idempotency and correlation only**; it never affects
  ordering or conflict resolution.
- `expected_updated_at` (content, updates only) — the canonical record's
  `updated_at` RFC3339/RFC3339Nano string copied by the client. Numeric values
  are rejected; comparison is at microsecond precision.

Parseable wire examples for the deployment-operation domains live in
`web/tests/fixtures/deployment-intents.json`; the Go/JS cross-language fixtures
are in `pkg/client/intent_cross_language_fixture_test.go`.

### 1.4 Ordering and conflicts

The **newest intent by `(created_at, lowest event id)` across all trusted
authors** for a coordinate wins. If the winner carries `expected_updated_at` and
it does not match the canonical record, the daemon publishes a `conflict` status
(§3.3) and applies nothing; the client re-reads, re-merges and re-signs. A
create without `expected_updated_at` is latest-wins unconditionally. Processed
`intent_id`s are stored in the daemon's local bbolt store, so a retry, a relay
replay after restart, or the in-process MCP path never applies an intent twice.

### 1.5 Encrypted intents

Org membership, secrets, notification channels and Hive-CI pipeline policies are sensitive. Their intents
are `30900` rumors, NIP-44-encrypted to the service pubkey and
published as a **NIP-59 gift wrap (kind `1059`)** tagged `p=<service-pubkey>`.
The daemon unwraps, verifies the operator-signed seal, and then checks the inner
author against the trust set. How the resulting canonical records are
encrypted for members is described in [confidential state](confidential-state.md).

### 1.6 Secret intents

A secret intent (`domain=secret`, `schema=bahia.intent.secret.v1`,
`d=<secret-uuid>`) names the value in the daemon's
[secret store](secret-store.md) (`secret_store.backend=signet`); it never
carries the value:

```json
{
  "id": "<secret-uuid>",
  "service_id": "<service-uuid>",
  "environment_id": "<environment-uuid, optional>",
  "name": "DATABASE_URL",
  "credential_ref": {"store": "signet", "credential_id": "cred_<64 hex>", "version": 2},
  "expected_updated_at": "<RFC 3339, updates only>"
}
```

The operator imports the value into Signet first, labelled
`<org-id>/<service-id>/<name>`; the intent carries only the reference. The
handler reconciles against the current canonical record read from the local
event store (no PostgreSQL), requires the service's canonical org to be the
intent's `org` (a secret's `service_id` never changes), then asks the store
for the credential's metadata in that org and service: it rejects the intent
unless the credential's label is in `<org-id>/<service-id>/`, and it exists,
is active and is at exactly the pinned version. It then publishes the record
with the reference; a failed canonical publish fails the intent, the record
being the secret's only home. With PostgreSQL configured, the secret's index
row first becomes a value-less marker (every retained legacy ciphertext of
that id scrubbed), so PostgreSQL consumers refuse it rather than omit it. Signet being
unreachable rejects the intent with the reason (fail closed); re-send it
once Signet answers.

An intent carrying `encrypted_value` or `value` is rejected, as is a create
or update without `credential_ref`. Without a configured store every create
and update is rejected with `secret store is not configured`; deletes still
apply (tombstone, and the PostgreSQL index row when configured).

An adoption `import` intent selects each workload explicitly. Each target carries
an author-minted UUIDv7 `environment_id`, and each selection carries a
`service_id` UUIDv7; the daemon uses these on create, without deriving a new
service or environment ID. `import_all` cannot fix IDs for unknown discoveries
and is rejected. An existing UUIDv5-identified adoption is read and retained
rather than rekeyed. The operator keeps the same IDs and `intent_id` on retries.

An adoption `import` intent may likewise carry `secret_refs`, mapping inline
environment key names to `{store:"signet",credential_id,version}`. It carries
no values. Adoption checks each credential against the exact
`<org-id>/<service-id>/<name>` label and pinned active version, then publishes
reference-only service secrets. An inline key without a reference or an
explicit `non_secret_env_keys` exemption refuses the candidate by key name.

## 2. Authority and trust

### 2.1 `TrustSet`

`internal/controlplane/trust_set.go` resolves `HasPermission(orgID, pubkey,
permission)` through two sources, in priority order:

1. **Relay membership** — org-member cp-state records the daemon itself
   publishes (hydrated into the trust set as they are processed). When any exist
   for an org they are used exclusively.
2. **Config `bootstrap_owners`** — `nostr.bootstrap_owners: {"<org-uuid>":
   "<hex-pubkey>"}` grants owner-level permission for an org that has no relay
   members. PostgreSQL `org_members` rows never authorize intents.

Roles are `viewer < deployer < admin < owner`; permissions are the
`domain.Permission` constants (`services:write`, `deployments:approve`, ...).

**Fleet operators are never implicit org members.** `nostr.authorized_pubkeys`
authorizes only fleet-scoped domains (DNS, LLM, ML, workers, backups, relay
settings, tools, policy evaluation, saga recovery) through `FleetOperatorGate`;
a handler opts into that gate by implementing `FleetScopedHandler`. Operator
allowlists are also published as encrypted records so browsers can trust
operator-authored documents — see [confidential state](confidential-state.md#operator-allowlists).

### Signed delegation grants

A signer that claims a separate human requester for ML rollback or a
service-signed backup command needs a current operator-signed NIP-51 kind
`30000` list at `d=agent:<signer-pubkey>:delegation`. Each `p` tag grants one
human pubkey; an empty replacement list revokes that author's grants. The
daemon REQs with `authors=nostr.authorized_pubkeys`, kind `30000`, and exact
`#d` coordinates for its known agent signers. It validates NIP-01 ID,
signature, author and tags, persists the latest event per `(kind, author, d)`
and per-relay since cursors, and keeps the REQ open after EOSE. Claims are
denied until all configured relays complete catch-up; cached state alone is
not authority. Grants from different trusted list authors are independent.

`nostr.authorized_pubkeys` remains the bootstrap trust root for list authors
and direct operator commands, not a fallback delegation grant. Adding a
human `p` tag needs no daemon config change. Before using an existing
delegated workflow, publish its complete signed list and confirm the
`delegation_lists` health check is passing; without a list, the claim is
refused. See the [delegation runbook](../runbooks/delegation-lists.md).

### 2.2 Untrusted authors

The intent subscription is **author-scoped** (`authors` = the trust set's
current pubkeys, re-issued when the set changes), so relays are never asked for
unknown authors' events. An intent that still arrives from an untrusted pubkey
is **dropped silently** — the daemon never signs a rejection for an unknown
author, which would let anyone force daemon-signed output. Rejection statuses
are published only for a **known principal** that lacks the permission or whose
intent fails validation.

## 3. Daemon reaction

### 3.1 Subscriptions

One long-lived REQ per input class against the relay pool, each with a
per-(relay, filter) cursor in the local store:

```go
// Plaintext intents from trusted authors.
nostr.Filter{Kinds: {30900}, Authors: trustSet.AuthorPubkeys(), Tags: {"#t": {"bahia-intent"}}, Since: cursor}
// Encrypted intents: the outer 1059 has an ephemeral author, so scope by #p and
// check the inner signer after unwrapping.
nostr.Filter{Kinds: {1059}, Tags: {"#p": {servicePubkey}}, Since: cursor}
```

`IntentAuthorsSyncer` closes and re-opens the plaintext subscription with the
new `authors` list when membership changes.

### 3.2 Pipeline

`IntentProcessor` (`internal/controlplane/intent_processor.go`) runs the same
pipeline for relay intents (`ProcessRelayIntent`) and in-process intents from
MCP (`ProcessInProcess`), sharing one idempotency store:

1. **Deduplicate** by `intent_id`.
2. **Validate** structure, tags, content schema, entity id format
   (UUIDv7; v4 accepted), completeness, and `expected_updated_at`.
3. **Authorize** via `TrustSet` (or `FleetOperatorGate` for fleet-scoped
   handlers). Untrusted author → drop; known principal without permission →
   rejection status.
4. **Select the winning intent** for the coordinate (§1.4).
5. **Reconcile** toward the desired state through the domain handler: no
   current state → create (whatever `op` says); newer intent → update;
   `deleted: true` → cleanup side effects.
6. **Record** the processed `intent_id` locally; upsert the optional Postgres
   index (its failure never fails the pipeline).
7. **Publish canonical state**: build the `30900` record through
   `internal/adapters/nostr/control_state_contract.go`, skip if the fingerprint
   equals the latest stored output for the coordinate, otherwise sign and publish
   through the [outbox](outbox-delivery.md).

### 3.3 Intent status events

Processing outcome is a **kind `30315`** (NIP-38 status) event from the service
key. Ordinary outcomes use `d = intent-status:<requester-pubkey>:<entity-coordinate>`
(one replaceable record per requester and entity). Secret outcomes and rejected
or conflicted outcomes in confidential tenant domains use
`d = intent-status:<requester-pubkey>:<domain>:<intent-id>` instead, so the
public envelope does not reveal the entity coordinate. Readers of those
outcomes subscribe to both coordinates for the request. Tags: `domain=intent`,
`status`, `t=intent-status`, `e=<intent-event-id>` when available,
`p=<requester>`, `intent_id`, and normally a NIP-40 `expiration` of
`created_at + 7 days` (the sidecar sweeps expired events). Durable backup-run
accepted and refused outcomes do not expire. Ordinary content includes
`{"intent_id","coordinate","result"}`; confidential outcomes omit `coordinate`.

Status values: `accepted`, `rejected` (authorization or validation failure for
a trusted author), `conflict` (stale `expected_updated_at`), `superseded` (a
newer intent from another trusted author won).

### 3.4 Domain handlers

A handler implements `DomainHandler`:

```go
type DomainHandler interface {
    HandleIntent(ctx context.Context, intent *Intent) error // level-triggered; non-nil error → rejection status
    PermissionFor(op string) domain.Permission
}
```

and optionally `FleetScopedHandler` (fleet-operator authorization instead of org
RBAC). Registration is in `internal/app/app.go` (`RegisterHandler("<domain>",
handler)`), and the domain name must be added to
`controlplane.RegisteredIntentDomains`; the app test compares the two sets so a
handler cannot be left out of default-on processing. Registered domains:
`service`, `environment`, `policy`, `hiveci-policy`, `package`, `backup`, `llm`, `ml`, `dns`,
`worker`, `deployment`, `runtime`, `org`, `secret`, `notification`, `artifact`,
`adoption`, `build`, `tool`, `security`, `sbom`, `relay`, `hostname`. Every registered
domain is processed by default; `nostr.intent_domains_disabled` opts specific
domains out.

`hiveci-policy` is fleet-scoped and accepts only configured fleet operators.
Its `d` coordinate is `hiveci:policy:<policy-uuidv7>`; `op=create|update` carries
the complete selectors, service/environment UUIDs, enabled flag and metadata,
while `op=delete` carries `id` and `deleted=true`. The client mints the policy
UUIDv7 once and uses it on every revision. `intent_id` is a separate UUIDv7 in
the tag and content, and retries reuse the exact id and content. A stale
`expected_updated_at` produces a `conflict` status before publication. The
handler calls the Hive-CI canonical repository, which signs an encrypted
`hiveci-policy` cp-state record or tombstone at the stable ID coordinate through
the outbox, then optionally mirrors PostgreSQL. The inner `30900` rumor is
authenticated by the operator-signed NIP-59 seal. Configuration never seeds this
canonical policy family; `hiveci.policies` remains a separate fleet build-
dependency dispatch allowlist.

The bounded canonical tool path accepts a fleet-operator-signed `30900`
`tool/request` and a separate operator-signed `tool/approval-response`. The
decision must name the exact request event ID at `tool-approval:<request-id>`;
both normal `30315` acceptance statuses require retained target/quorum relay
proof before any effect. A local outbox-side admission binds the decision-time
canonical Docker service, environment, deployment-intent and artifact winners,
denied-package winners, and Signet credential/version pins. Build and deploy
use separate filesystem-fenced effect/checkpoint receipts. Denial is a signed
terminal status with no effect. SQL provisioning rows and MCP's constructed
event identity are never authority. Legacy ContextVM tool requests, unsigned
MCP tool provisioning, and non-Docker or public-route effects remain paused
(`bahia-4f10q.2.1`).

Side effects must be idempotent, because a crash between the side effect and
step 6 replays the intent on restart: creates resolve by id
(`resolveCreateByID`), deployments compare the runtime's desired hash, DNS
applies by serial, backup job ids are UUIDv7.

**Backup run admission is currently paused in production.** The async
history/ACK/status code below is a non-admitting prerequisite exercised by
tests, not a live intake promise: `backupRunAsyncIntakeEnabled` is false and
The direct `StageRunAdmission` path refuses: only the live relay-history
proof callback may stage a run. New async intake is off by default and
requires `backup_run.async_intake_enabled: true` plus startup checks for a
remote signer, Signet, writable original bbolt ledger, Kopia, relay sets,
and the runtime effect fence. The single active service-key writer remains
the signer's responsibility (see §1.1); Bahia does not manufacture a
cross-process signer fence. With intake disabled, a new signed request does
not stage a run or return `pending`/`accepted`. Existing ledger requests are re-examined on run-coordinate
relay EVENT/EOSE, a wake, or their bounded retry/expiration deadline. An
expired request or a definitive same-coordinate history conflict becomes a
local refusal, then the reconciler signs one non-expiring `30315` `rejected`
status at `intent-status:<requester>:backup:<intent-id>` with the exact
signed request ID in `e`, and commits it with an
operator-relay outbox row. Its timestamp is strictly above the durable internal run-coordinate floor
of earlier service statuses, without exposing that coordinate in the status envelope. A refused or partial relay
round leaves the same signed event pinned for outbox retry; replay reports
terminal rejection only after exact operator-relay quorum proof, including
after ordinary settled-row pruning. An already-admitted, fully ACKed historical record may
still be recognized by exact-ID replay.

When admission is enabled, the protocol accepts only
a fresh, complete operator-signed run intent with an author-minted UUIDv7 and
an exact, immutable execution snapshot. Before staging a run, it verifies
that each referenced service-signed recipe, repository, and policy version has
its own control-plane relay quorum
ACK. The service then signs a queued kind-30900 `backup-run` state
(`legacy_kind=31996`) and commits it with the request ID, intent ID, and run
coordinate in one outbox transaction. The request remains **pending**, not
accepted, until the outbox records quorum delivery with an accepted relay.
The durable admission record retains the exact signed event and relay-policy
quorum proof after the settled delivery row is pruned; a separate
processed-intent cache marker never substitutes for it. The delivery callback
wakes a status reconciler, which moves the pending ledger record to accepted
and signs and durably queues one kind-30315
`accepted` result only after that run-state ACK. The accepted status remains
pinned for same-ID retry until its own operator-relay quorum ACK; MCP
replay reports `accepted` only after both proofs. Startup reconciliation
covers a crash between settlement and status staging; provisional pending
relay statuses are not emitted. Outbox exhaustion is not proof that no relay
holds the staged event: a failed row remains pinned, emits no false refusal,
and can retry the same signed event ID. Replay of the same signed request is idempotent, while another
request using its intent ID or run coordinate is rejected without replacing
the first request's status. The accepted status uses a durable internal run-coordinate timestamp floor
above any earlier service rejection, even though rejection and acceptance
have different public NIP-01 coordinates. The refusal also has its own
request-correlated replacement floor. Generic
backup-run status publication reserves its timestamp before operator-relay I/O
under the same admission lock used to stage the run; a relay success followed
by outbox failure cannot escape the timestamp floor, and a later rejection
cannot race past an admitted coordinate. The single-snapshot executor starts
only after both exact quorum proofs. Its bbolt receipt binds intent ID,
credential reference, step ID, and nonsecret Kopia arguments before the
external effect. Kopia's run/step tags decide restart recovery: a complete
tagged snapshot finishes the checkpoint without re-running; a successful
empty list permits retry; an incomplete or failed list requires operator
recovery under `bahia-cd0wr`. Signed, non-expiring step `30315` and terminal
run-state/status events are retained before outbox publication and replayed
by event ID. Multi-step, filtered, policy/verification, and non-Kopia runs
remain fail-closed under `bahia-cd0wr`.

MCP
`request_backup_run` does not mint an unsigned in-process intent: it requires
the complete NIP-01 operator-signed event with a NIP-40 expiration no more
than 15 minutes after creation, and observes that exact event in the local
relay-synced event store before handing it to the intent processor. Local
observation is not a relay `OK`, delivery quorum, or acceptance receipt.
The signed payload binds run UUIDv7, owning org UUID (equal to the signed
`org` tag), definition UUID and its `backup-definition:<uuid>` coordinate,
recipe, repository, policy, backend, target, verification mode, immutable
service-signed configuration event IDs,
and the exact configuration snapshot. Repositories with a credential profile
also require a pinned Signet `{credential_id, version}` reference in the
snapshot; the former `credential_version_id` field is rejected. Kopia
config/password are resolved at execution with `expected_version`, materialized
only in a private ephemeral invocation, and never enter durable events or
receipts. When intake is enabled, MCP reports `pending` during staged delivery,
with no provisional pending relay status. After run-state quorum delivery,
the reconciler stages the accepted status without requiring a request replay.
MCP reports
acceptance only after that status also reaches relay quorum; the canonical
queued run state is independently observable on relays. None of this is
the response to a new production request while intake is paused.

The bounded canonical LLM lifecycle accepts only valid fleet-operator-signed,
locally observed `30900` `release-register`, `deploy`, `rollback`, `approve`,
and `reject` intents. The actor, UUIDv7 idempotency key, route/environment/
release selection or decision target, content, and coordinate must agree with
the signed envelope. A local request alone is neither a relay ACK nor effect
authority: exact service-signed accepted `30315` statuses must have historical
target/quorum relay-OK receipts. Release registration publishes an encrypted
canonical release event and verifies its own quorum receipt before reporting
success; a SQL row or route update is not a release receipt. The SQL-based LLM
coordinator is not started by the app. The external-API route effect uses the
same local-store receipt and filesystem fence as auto-apply; its snapshot binds
canonical route/release/environment revisions, request/decision events,
versioned Signet credential references, and the gateway admin endpoint
revision. Approval-gated requests have no effect until an operator decision;
denials have signed terminal statuses. Runtime-managed model provisioning and
unversioned gateway-admin auth remain paused with `bahia-4f10q.2.2`. MCP and
assistant LLM release/lifecycle tools still refuse before dispatch rather than
manufacturing unsigned intents from a transport principal; operators submit
the signed Nostr intent directly.

### 3.5 Canonical state and who signs it

The **daemon signs canonical state**; the client's intent is a request. The
canonical record carries the fields only the daemon knows (observation
metadata, deployment-unit ids, applied runtime state) and references the intent
with `e=<intent-event-id>` and `intent_id` tags. Record families inside the
`30900` envelope are discriminated by the `legacy_kind` tag whose values are
`kinds.CPStateFamily` constants — see [architecture ratchets](ratchets.md#cpstatefamily-allocation)
for how a new family is allocated.

### 3.6 Readiness

The daemon is `ready` when every registered intent-subscription filter has
completed its first catch-up: EOSE from at least one relay and NIP-77
reconciliation finished (`controlplane.ReadinessTracker`). `GET /ready` returns
503 while any readiness check fails — `intent_readiness` reports "filters
syncing" until then, alongside `relay_quorum`, `bootstrap_ready` and
`background_runners` — and 200 once all pass. Postgres availability does not affect
readiness. The optional connection and migration probe has a configurable
two-second startup budget (`db.startup_probe_timeout`, capped at five seconds);
if it does not finish, the daemon starts in relay-first reduced mode
and a non-required background runner retries PostgreSQL migration without
restarting the process. SQL-backed capabilities attach on a subsequent daemon
start when the cache is promptly available. Historical assistant sessions are
resolved from validated relay events on demand, not from PostgreSQL rows. A
cancelled PostgreSQL query may leave pgx transport cleanup running for up to
15 seconds in the background; startup and recovery probes skip while that
cleanup is pending. `postgres_index` reports this without failing readiness. A
daemon that holds committed state no relay has accepted stays ready but reports
`canonical_delivery = warn` — see
[outbox delivery](outbox-delivery.md).

## 4. Config-fabric events

Fleet configuration is not an intent domain. Operators sign NIP-51 kind `30000`
membership lists and NIP-78 kind `30078` policy documents directly
(`bahia config publish`); the relay sidecar's config consumer applies them and
publishes schema-v3 config-status `30900` records at
`config-status:<service>:<policy>:<scope>`. Only `nostr.authorized_pubkeys`
and the sidecar's explicit config-trusted pubkeys may author these two kinds.

### Public hostname ownership

The `hostname` intent handler is organization-scoped (`deployments:write`). It
reads service-signed service, environment, and hostname records from the local
relay-synced event store, never PostgreSQL. It waits for the initial canonical
catch-up before accepting a mutation. Its `set`, `preserve`, and `remove`
operations and recovery receipts are specified in the [event spec](../event-spec.md#public-hostname-reservations).
The signer is the sole service-identity writer; no database lease is involved.

### Safe canonical operational retries

Canonical tool/LLM controllers use post-commit local-store/outbox notifications
and local lock-release wakes, subscribed before initial admission discovery.
Intent-keyed exponential backoff retries only explicitly typed safe operational
failures; unknown errors, malformed canonical data and permanent secret-access
denials wait without a deadline or a newly signed refusal. It is not relay
completion polling. Exact acceptance proofs and final checkpoint proofs
wait for delivery events. Terminal/refused/recovery-required effects retain their
exact checkpoints; retry never resets a failed outbox entry or repeats an
uncertain effect. See the [gateway recovery runbook](../runbooks/llm-gateway-ownership.md).
