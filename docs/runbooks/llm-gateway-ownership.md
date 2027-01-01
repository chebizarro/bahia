# Physical LLM gateway ownership

A physical gateway namespace has exactly one authorized Bahia writer, using one
protected durable journal. Separate references, DNS names, or admin revisions
are not separate namespaces. Independent journals are not coordinated by the
local filesystem fence. Restrict gateway administration to this writer; stop
all older or parallel writers before enrollment. A gateway administrator outside
that fence can invalidate its evidence and must not mutate resources concurrently.

The HTTP manager requests authenticated `GET /api/v1/namespace` from the
configured companion (`fleet-routstr-gateway`'s LiteLLM adapter, not the Routstr
provider SDK). It consumes the existing inventory shape:

```json
{"namespace_id":"backend-issued-physical-id","complete":true,"routes":[]}
```

Every resource in `routes` carries `public_model` and its actual `path`, with
`route_name` and `managed_config_hash` when available. The inventory must include
unmanaged aliases. Bahia preserves all entries, including duplicates, for
collision checks; it never normalizes namespace/model/path identities or deduces
physical identity from configuration. Only an explicit complete empty array can
establish absence. A 404, other unsuccessful status, HTTP partial response,
missing/null array, incomplete inventory, duplicate JSON object key, unknown
field (including pagination flags), trailing data or malformed identity refuses
inspection. A per-route GET or upstream model list is not an inventory witness.

Namespace and route requests share fresh exact-version Signet resolution,
lease/timeout bounds, redirect refusal, a 1 MiB response limit and redacted
errors. No inspector override or opt-in bypass grants authority. Successful
route acknowledgments and observations still require the exact managed hash;
configuration metadata stamps do not prove effective target, credentials or
path dispatch.

This client capability requires deployment of the approved pinned LiteLLM
extension and compatible companion, with actual backend identity/full-alias
witness and effective route observation. Stock LiteLLM or a companion without
that witness remains fail-closed. Source tests and local HTTP/Signet protocol
fixtures are not real pinned-backend or deployed provisioning acceptance.

Static `auth_token` / `auth_token_file` endpoints are excluded from canonical
execution. Configure the Signet exact-version `admin_credential` described in
[LLM routes](../user-guide/features/llm-routes.md#gateway-credentials) and the
[secret-store contract](../architecture/secret-store.md#gateway-administration-credentials).
Operators supply actual owner, requester, credential and grant independently;
configuring a label does not authorize delivery. Credentials alone do not establish backend witness availability or
production provisioning readiness. Do not turn upstream errors,
partial inventories or unsupported endpoints into proof of an empty namespace.

## Inspect before changing ownership

1. Stop the daemon and any other writer. Preserve the event store, outbox,
   adjacent trust/containment state, receipts and runtime-lock directory together.
   Run as the daemon account or root with the actual protected configuration.
2. Run `bahia llm-gateway-ownership inspect --config /etc/bahia/config.yaml`.
   Read the retained bindings/receipts and authoritative inventory. Unsupported,
   incomplete, conflicting or ambiguous evidence is a hold, not an empty gateway.
   Mutating commands strictly open an existing nonempty journal; corrupt or empty
   files fail without initialization, replacement or quarantine. Preserve the
   evidence and use the protected durability recovery procedure, not a fresh file.
3. Verify the exact service-signed local route/environment, physical namespace,
   effective public model/path, managed configuration hash and sole-writer policy.
   An unresolved started/observed/recovery-required receipt blocks transitions;
   an absent resource does not prove its effect never happened.

## Explicit transition

For an unbound legacy resource, run the documented `adopt` command with the
exact namespace, route/environment and inspected configuration hash, plus
`--exclusive-writer --confirm`. This binds ownership only; it does not approve,
deploy, replay an uncertain operation, or mint a success checkpoint. An ambiguous
resource or alias cannot be adopted. For a verified absent resource the explicit
hash is `absent`.

Active claims freeze route name, owner environment, public model and path. Public
model names must already have no leading/trailing whitespace, matching the
managed-hash key. Noncanonical signed inputs need a corrected signed revision;
noncanonical retained claims or inventory are an attention hold, never silently
trimmed or adopted. Path keys use the adapter's canonical path. To change public
keys or move ownership, explicitly remove the old gateway resource
and every alias using the gateway administrator, verify their absence with the
complete adapter inventory, then run `retire --config-hash absent`. Bahia never
deletes, renames or silently adopts resources. Retired claims retain tombstones.
Adopt the new exact binding and submit a fresh signed request/approval. Moving a
configured reference to another physical namespace also requires retirement of
its old namespace's active claims and explicit adoption. Keep an old reference
configured until retirement can inspect the old namespace.

Ownership revisions invalidate unstarted old snapshots. Old snapshots without
ownership pins retain their original digest and cannot start effects. Started
or uncertain receipts stay recovery-required, never automatically "unapplied".
Terminal/refused/superseded/recovery-required receipts remain final: replay repairs
only their exact signed, target-bound checkpoint through the existing outbox.
Failed delivery requires explicit operator outbox retry; automatic recovery never
reopens a failed entry. Do not delete journals or run older binaries to bypass a
hold. Restoring a compatible pre-upgrade state requires stopping all writers and
restoring the whole protected durability set, not individual files.

## Operational recovery

Tool and LLM controllers subscribe before initial admission discovery. Canonical
record changes, committed outbox proof/state changes, accepted decisions and
local apply-lock release wake pending work. Only positively typed operational
failures (lock contention, transport/storage availability, secret-store
unavailability and temporary signer disconnection) get automatic retry deadlines,
by intent with one earliest-deadline timer: exponential one-second backoff,
bounded jitter and a 60-second cap, reset on retained journal progress. There is
no relay history/completion polling and no periodic admission scan. Waiting for
an acceptance/final proof needs a real delivery change. Malformed decrypted
canonical data, permanent secret-access denials, missing configuration and
unclassified errors have no timer and do not authorize a refusal. They wait for
relevant canonical/delivery changes or operator action. Corrupt journals,
definitively moved decisions, unsupported inspection and uncertain effects need
attention, not blind replay. Shutdown cancels the loop and removes subscriptions.

Gateway GET reads retain a redacted retry classification only for positively
identified connection refusal/reset, EOF/truncation and request/socket timeouts,
as well as the existing transient HTTP status allowlist. Each resumed attempt
resolves the exact-version admin credential again; the HTTP manager does not
retry the operation internally. Caller cancellation/deadline, TLS/auth/config
errors, malformed/oversized responses and unknown transport errors remain holds.
No transport outcome authorizes PUT/DELETE replay: an interrupted write or a
failed observation after an effect stays recovery-required.

Tests establish local adapter contracts, fencing, journal finality and controller
wakes. They do not establish live gateway migration, relay quorum, Signet or
production serving acceptance.

## Managed hash interoperability

`internal/adapters/llm/testdata/gateway-hash-goldens.json` contains Go-generated
input specs, exact `canonical_json` bytes and SHA-256 digests; the Go regression
replays every fixture through the production encoder. Preserve the existing Go
hash, not recursively sorted outer JSON:

- Outer fields are emitted in struct order: `route_name`, `public_model`, `path`,
  `target_url`, then nonzero `timeout_seconds`, nonempty `headers`, nonempty
  `metadata`. There is no whitespace or trailing newline in hashed bytes.
- Route/model are trimmed; path uses `CanonicalPath`; target is trimmed and all
  trailing `/` characters removed. Empty/default path is `/v1/models/<name>`.
- Header names are trimmed/lowercased and emitted as sorted `[name,value]` pairs;
  values are unchanged. Names colliding after normalization are invalid, never
  nondeterministically overwritten. Empty header and metadata maps are omitted.
- Go JSON sorts string map keys recursively (including metadata), not struct
  fields. It escapes `<`, `>`, `&`, U+2028 and U+2029, uses JSON string/control
  escaping, and otherwise emits UTF-8. Numeric formatting must match Go's JSON
  encoding; goldens include exponent boundaries and nested arrays/maps. Nonfinite
  or malformed/unencodable metadata is invalid and has no managed hash.

The minimal fixture hash is
`1a4cf3e65fcf762fc550998472637275c24c1152904d8ab368a43218561c5bf0`.
A matching stored stamp alone is not proof of live observed configuration. Old
TypeScript stamps must not silently be promoted into verified observed hashes;
use a separately agreed observed-configuration witness and explicit ownership
inspection/adoption, never relabel historical metadata to bypass the hold.
