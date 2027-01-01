# Outbox delivery and abandonment

Every canonical event the daemon signs goes through the **local outbox**
(`internal/adapters/nostr/localstore`, bbolt) before any relay attempt. The
outbox is what makes "the daemon published X" durable across crashes, and this
page is the contract for what happens when a relay quorum can no longer be
reached. It binds every domain that publishes through the outbox, not only
payments and security.

## Durable publish

- `Publisher.PublishProjection` writes the signed event to the outbox first;
  per-relay `OK` tracking is persisted, so a publish interrupted mid-delivery
  resumes exactly where it stopped after a restart.
- Relay-settings `30900` state, `4903` audit facts, and service `10050` DM
  relay lists use the service publisher's outbox and current service write
  relays. A queued policy change may reconfigure those relays before its
  next delivery round; the pending event then retries against the new set.
- The caller-facing publish calls (`PublishSignedEventWithResults`,
  `PublishProjection`, `publishCanonicalFirst`) run one delivery round inline
  and return:
  - `nil` — the quorum accepted the event;
  - `ErrPublishIncomplete` — fewer relays than the quorum accepted, the event is
    durably queued and the outbox runner keeps delivering it;
  - `ErrPublishAbandoned` — the quorum became unreachable in this round.
- The outbox runner abandons an entry when the quorum is unreachable
  (permanent `blocked:` / `invalid:` / `pow:` rejections) or when the bounded
  attempt budget is spent. Abandoned entries are terminal `failed` rows,
  retained for `failedOutboxRetention` (7 days) with their reason.
- The currently disabled backup-run admission path would stage its initial
  service-signed state and immutable request keys in one outbox transaction.
  Its separate admission record keeps the exact state event ID and quorum-ACK
  result after a settled entry is pruned. A pending or failed entry does not produce an accepted run intent;
  the same signed request can be replayed after delivery to report acceptance.

For service-signed backup recipe, repository, policy, and run-state `30900` events,
and deployment-policy registry `30900` events, the outbox also records a
non-prunable delivery proof in the same transaction as
the publisher's verified quorum-reaching round. `PublishProjection` and
`EnqueueBackupRun` admit exact signed events before relay I/O.
`PublishBeforeCommit` makes its relay attempt before admission and is not
suitable for a crash-safe import; a policy proof therefore does not imply
outbox-first admission. Verified quorum outcomes are committed before success
is reported; a crash before commit leaves a retryable row without acceptance
proof. Generic enqueue and round calls cannot mint a proof.
It pins the exact signed event, publish target, configured write-relay set,
required quorum, and each relay's accepted `OK`. Backup execution-snapshot
validation requires this proof and checks the signed event retained in it;
the prunable published row and a bare `Delivered` flag are insufficient.
Older rows without policy provenance are not promoted into proofs and refuse
backup acceptance even if their event cache entry remains. The proof's signed
event also preserves a pinned older config version when the replaceable local
event cache has moved to a newer version.
For a run staged by the tested admission path or before the production pause,
the publisher's verified quorum round also updates the durable admission
record. The final signed accepted intent status is
enqueued in a separate atomic transaction after that outcome; a startup pass
repairs a crash between the two transactions without signing a second status.
Both the run state and accepted status remain pinned through ordinary pruning
until the status itself has an exact operator-relay publisher-quorum proof. Failed rows
can retry the same signed event ID. Exhaustion alone never signs a rejection
because one relay may already hold the event; MCP reports acceptance only
after both the run and final-status proofs exist.

A pre-admission backup request retained in the local pending ledger may expire
or meet a definitive run-coordinate conflict. Its `rejected` kind-30315
terminal status is staged atomically with an operator-relay outbox row. The
ledger keeps that exact status ID and, once the publisher records quorum OK,
the durable proof. Partial OK, `CLOSED`, and `blocked:`/`invalid:`/
`auth-required:` refusal cannot mark it delivered. Failed rows stay pinned
for same-ID retry, and settled rows may be pruned only after the proof is
recorded. The ledger remains the replay authority; PostgreSQL is not involved.
Active retry/expiry deadlines and unstaged refusals have separate keyset
indexes, so relay history visits only eligible pending work
and status repair visits only live refusals. Once a refusal status is
staged, or an accepted run's terminal status has exact publisher-quorum proof,
the local admission row discards the operator request body and tags. It retains
the exact request ID, actor and
signature, immutable intent and coordinate bindings, terminal reason and
timestamps, and the signed status reference. Refusal delivery still requires
the exact publisher-quorum proof. Existing outboxes rebuild the live indexes
and compact settled rows once when opened; subsequent compaction happens in
the existing atomic status write, without a retention timer or relay inbox.

## Inline replay and canonical effect checkpoints

Durable admission returns the stored entry before a delivery tracker is created.
Inline replay and runner discovery hydrate the same tracker from that entry:
accepted relays, permanent rejections and consumed rounds survive restart.
A shared per-entry guard excludes overlapping inline/runner rounds, including
publishers sharing an outbox during application reload. Every actual round
still reads the effective write-relay policy. Published replay performs no
redundant relay I/O; failed replay returns `ErrPublishAbandoned` until explicit
operator `Retry` resets the same signed event's delivery budget.

Canonical auto-apply, tool build/deploy/decision and LLM-route receipts retain
an exact signed checkpoint before outbox admission. Dedicated lifecycle
admission verifies the retained receipt's intent, phase, sequence and snapshot
hash, the configured service publisher authority, and its immutable delivery
target. It atomically stores that event and lifecycle provenance; generic
`Enqueue`, control-record writes and unverified round calls cannot mint proof.
Only the publisher's verified quorum-reaching round creates the non-prunable
exact-event, target-bound proof with that provenance.

Canonical LLM releases and operator-acceptance checks use the service publisher's
exact configured target, including the empty-string default target. An empty
target is not a missing publisher or proof store, and does not select the
control-plane publisher. Release, acceptance and lifecycle proofs still bind
the exact signed event, target, historical write-relay policy and accepted ACK
quorum; a proof for another target or an unACKed outbox row grants no authority.

Checkpoint publication distinguishes **queued**, **proven**, **failed** and
**error**. Pending admission is queued, never proven. Internal effect journaling
can continue after durable checkpoint admission; ordinary operator-request
acceptance proofs remain mandatory before effects. Final receipt recovery
reports incomplete delivery while the checkpoint is queued, and requires
explicit operator outbox retry after terminal delivery failure. The one-shot
startup receipt runner treats queued publication as a healthy wait without
claiming proof; failed delivery and receipt-integrity errors still fail that pass.
Final refused or superseded tool steps also repair their decision-level refusal
without repeating effects. Recovery-required steps retain their operator-recovery
error alongside any checkpoint-publication error.

Receipt phase `terminal` means the effect completed and its signed checkpoint
was retained, not that relays accepted it. Recovery of `terminal`, `refused`,
`superseded` and `recovery_required` repairs only that exact checkpoint before
reading mutable canonical inputs. It neither repeats effects nor signs a
replacement result. Unproven lifecycle entries, including failed final
checkpoints, cannot be pruned or purged. Once proven, the settled row may be
pruned; its proof and receipt remain, and repair does not recreate a delivery.

Receipts without `delivery_target` bind only to the independently configured
service publisher target, outside the snapshot digest. Their exact event and
phase remain unchanged. Historical `Delivered` flags, published rows and relay
counters are not proof: a new eligible verification round must establish
quorum for that same event. Failed legacy rows still require explicit retry.
Unverifiable authority, target or receipt bindings hold publication for
operator repair without replaying an effect.

## Write relays and quorum

A publisher's **write relays** are the relays each delivery round targets and
counts `nostr.publish_quorum` against; they are read every round, so a relay
policy change applies to pending entries on their next round. The service
publisher's write relays are the service write relays of the effective relay
policy (`NostrConfig.ServiceWriteRelays`: the canonical service relays once
received, the static ones until then; the sidecar counted once, by its
backend URL). Loom relays share the service pool but are never write relays,
so they can neither receive service publications nor satisfy the quorum. A
quorum above 1 needs at least that many service write relays: configuration
with fewer fails validation and canonical relay settings with fewer are
refused ([relay configuration](../runbooks/relay-configuration.md)).

Every relay pool also refuses to write a service-signed control-plane event
(and, on control-plane pools, a gift wrap) to a relay outside
`nostr.controlled_relays`; that relay's result is a local
`blocked:` rejection, permanent for the entry like a relay-sent one. With the
effective policy validated against the same set, the guard does not fire for
a publisher's own write relays.

## Coordinate candidates and committed heads

Admission stages service-signed replaceable/addressable events in the local
store's durable **candidate barrier**, not in its canonical event index. Thus
an in-flight proposal cannot replace the previously committed head, and inbound
own echoes cannot install it before the publisher decides its outcome. Existing
subscriber duplicate handling remains unchanged: side-effect handlers skip
those echoes; idempotent observers still see validated duplicate events.

An explicit queued admission (`Enqueue`/`EnqueueSignedEvent`), an inline round
that remains durably queued (`ErrPublishIncomplete`), or recorded quorum
acceptance may commit the candidate. Queued commitment is **not delivery proof**.
The shared per-entry outbox guard spans explicit queued admission through local
head commitment, so a runner cannot fail and retire the candidate in between.
An overlapping inline caller joins the owner's durable outcome without another
relay attempt or round-budget charge. A pending outcome is committed under that
same guard before returning `ErrPublishIncomplete`; a failed outcome remains an
abandonment, never a queued acknowledgment. Runner-only contention remains a
nonblocking skip, not a caller-facing queued acknowledgment.

A fresh relay-first owner holds that guard from admission through receipt and
local-head completion. Its same-publisher joiners observe the complete owner's
result, not its provisional OK metadata; other publishers wait on the shared
guard. `EnqueuePublisherDelivery` deliberately leaves `publisher_round_committed`
false even after real quorum. Only a successful `CommitPublisherRound` sets this
local completion marker, atomically with its round and any eligible receipt.
Generic enqueue/bookkeeping cannot mint it. The marker is **not** a retained
canonical/lifecycle `DeliveryProof` and grants no proof eligibility.

After a receipt-write failure/crash, retained admission metadata stays unproven:
no producer success, head promotion, extra relay attempt, or round-budget change
is inferred from it. Recovery requires verified historical quorum **and** either
the committed-round marker or a genuine retained exact receipt. Legacy metadata
without either fails closed for operator repair; it is not backfilled from
counters or a `Delivered` bit. Ordinary undelivered queued rows remain healthy
waits. This is bounded local recovery, not creation of a durable delivery proof.

Head replacement, extended tag indexes, old-marker retirement and candidate
retirement use one bbolt transaction under the store's shared write lock. A
validation or write failure leaves the predecessor intact and returns an actual
error, not success or a queued acknowledgment. NIP-01 ordering (including the
lower-ID timestamp tie-break) preserves any concurrently accepted newer head.
No event kind, signed bytes, tag, relay quorum or outbox budget changes.

First-round permanent rejection retires only the candidate and durably suppresses
its event ID; it never deletes the predecessor. This refusal tombstone survives
outbox pruning so a late echo cannot resurrect a refused proposal. Only a new
eligible publication outcome can retire it; re-enqueue of a retained `failed`
row still requires explicit `Retry`, with no relay I/O or budget reset on replay.
Rejection after a queued commitment instead retains that head and its payload
with an undelivered marker, as below.

On startup, a staged candidate with a matching-target, nonfailed, delivered
outbox row can finish head installation without another relay attempt only after
validating its historical relay policy and the accepted relay set against that
quorum. A `Delivered` bit or round count alone is not evidence. Missing or invalid
quorum metadata fails closed with an integrity error; recovery never synthesizes
a receipt or lifecycle proof. Recovery uses the shared disposition guard as well.
A failed row retires the candidate; unknown, other-target or unproven rows cannot
establish acceptance. Unresolved candidates remain suppressed for the existing runner or
operator repair. Preserve the event store and outbox together: a failed row alone
cannot reconstruct whether a lost local head had been committed or refused.
Regular immutable events retain their existing pre-publish dedupe/deletion
behavior; this candidate/head distinction applies to coordinate replacement.

## Abandonment: two cases, decided by who was told

1. **Abandoned in the caller's round.** The caller receives
   `ErrPublishAbandoned`, treats the operation as failed and commits nothing
   derived from it (no SQL index row, no "queued" producer state). The outbox
   entry is `failed`. A coordinate candidate is rejected without changing the
   **previously committed canonical head or its active payload**; a regular
   immutable event is removed from the local event store. The refused proposal
   is not the daemon's output.
2. **Abandoned after the caller was told "queued".** The call returned `nil` or
   `ErrPublishIncomplete`, derived state may already exist, and the runner gives
   up later. This must never be a silent drop:
   - The outbox entry stays `failed` with the abandonment reason.
   - The event **stays in the local event store** as committed state, and the
     store records an **undelivered marker** on its coordinate
     (`localstore.Undelivered`: `<kind>:<pubkey>:<d>` for replaceable and
     addressable events, the event id otherwise) with the event id, reason and
     time. Canonical reads keep answering with that state, so a SQL index written
     after the queued publish agrees with the canonical read.
   - Readers can expose the flag: the local event repository reports the record
     with `PublishState = failed`, which also stops the projector's dedupe cache
     from treating the abandoned content as published (its `created_at` still
     floors the coordinate, so a replacement is strictly newer everywhere).
   - The failure is **surfaced on readiness**: the `canonical_delivery` health
     check turns `warn` (daemon `degraded`, still `ready`) with the count, the
     coordinates and the oldest failure. The outbox's failed count stays on the
     metrics/alert path.
   - Redelivery happens on **explicit operator action** — the MCP tool
     `bahia_outbox_retry` (platform admin) moves the daemon's entry back to
     `pending` for the runner's next pass — **or on the next publish of the same
     coordinate**: a
     canonical-first producer re-asserts state on its next mutation and the
     projector re-signs on its next trigger or repair; the replacement is
     strictly newer than the flagged event.
   - The marker is **cleared** when a quorum accepts the flagged event (retry)
     or when a newer version is saved on the coordinate — produced by the daemon
     (its own delivery then decides) or served by a relay (the coordinate moved
     on without this daemon). A late abandonment report for an older version
     never re-flags a coordinate that has moved on.
   - When the runner starts, the publisher re-marks retained failed entries
     whose output is still committed locally. The local store is not disposable:
     assistant checkpoint chains may no longer exist on relays, so a damaged
     store fails startup rather than being silently replaced.

What is deliberately not done: the marker is not a second retry loop (no
ticker; the runner and the next publish of the coordinate are the only
redelivery paths), and a flagged coordinate does not make the daemon unready —
the state is committed and served locally, and operators need the daemon up to
act on it.

## Outbound admission

Every delivery round crosses the process-wide outbound admission controller
(`internal/nostrout`; [runbook](../runbooks/nostr-outbound-admission.md))
before relay I/O. Admission refusal — a lane, aggregate, or per-relay wire
budget, the shared rate-limit circuit breaker, the operator kill switch, or
controller capacity — **skips** the round:

- A skipped round does not count against the bounded attempt budget, does not
  write per-relay state, and cannot abandon the entry or set an undelivered
  marker. Admission is back-pressure, not abandonment: a kill switch left on
  for a day leaves entries pending for a day, and delivery resumes where it
  stopped when the gate lifts.
- The round is rescheduled about one second out, jittered, so a restart's
  hydration of a large pending outbox cannot resynchronize into a burst when
  capacity returns.
- A process-wide gate (kill switch, open circuit, exhausted capacity) stops
  the whole redelivery pass at the first refusal; a lane budget refusal only
  skips the affected entries, because another lane may still have capacity.

Startup NIP-23 docs sync paces one changed topic at a time through the bulk
lane. Its outbox redelivery stays bulk; assistant checkpoints, session
projections and statuses use the reserved priority lane and relay-wire share.
- `PublishBeforeCommit` keeps its reversed order: a refused round queues
  nothing, the caller gets an error, and the producer commits nothing.

Abandonment therefore still means exactly what it always meant — permanent
relay rejections or a spent attempt budget — and both remain relay-reported
outcomes, never controller-side ones.

## Operator surfaces

| Surface | Purpose |
|---|---|
| `bahia outbox list [--failed\|--pending] [--daemon]` | List entries of the CLI outbox (`$XDG_DATA_HOME/bahia/outbox.bolt`, fallback `~/.local/share/bahia/outbox.bolt`) or, with `--daemon`, the daemon's outbox read-only |
| `bahia outbox counts` | Pending/failed totals |
| `bahia outbox retry <event-id>` / `--all` | Re-enqueue failed entries of the CLI outbox (the daemon's outbox is read-only from the CLI) |
| `bahia outbox prune` | Remove settled entries |
| MCP `bahia_outbox_status` | Counts by default; `include_details` for authorized callers |
| MCP `bahia_outbox_retry` | Platform-admin re-enqueue of a failed daemon entry |
| `GET /ready` → `canonical_delivery` | Warn with undelivered coordinates |

The CLI's own intents (see [CLI and MCP](cli-and-mcp.md)) use the same outbox
code with a separate file, so a CLI publish is durable before the first relay
attempt and resumes per-relay delivery on retry.
