# CLI Reference

The `bahia` CLI reads canonical state from relays and publishes signed intents. It never talks to the daemon over HTTP.

## Installation

```bash
go install github.com/openagentsinc/bahia/cmd/cli@latest
# or
make build && ./bin/bahia --help
```

## Signer and relays

Every command needs a relay and, for writes and protected reads, a signer.
Fleet-state reads (`services`, `environments`, `state`, `policies`, `workers`, `builds`, and `artifacts`) require an admitted operator signer for NIP-42 relay AUTH. Without one, the CLI refuses the read rather than treating an auth-required `CLOSED` as an empty or fresh result.

| Flag | Environment | Purpose |
|------|-------------|---------|
| `--nostr-key-file` | `BAHIA_NOSTR_KEY_FILE`, `BAHIA_NOSTR_NSEC`, `BAHIA_NOSTR_PRIVATE_KEY` | Local private key (`-` reads stdin) |
| `--nostr-bunker-file` | `BAHIA_NOSTR_BUNKER_FILE`, `BAHIA_NOSTR_BUNKER_URI` | NIP-46 bunker URI |
| `--nostr-bunker-relay` | `BAHIA_NOSTR_BUNKER_RELAYS` | Signer relay when not in the bunker URI (repeatable) |
| `--nostr-client-key-file` | `BAHIA_NOSTR_CLIENT_KEY_FILE`, `BAHIA_NOSTR_CLIENT_PRIVATE_KEY` | Persistent NIP-46 client key |
| `--relay` | `BAHIA_NOSTR_RELAYS` | Relay URL (repeatable; highest priority) |
| `--bootstrap-relay` | `BAHIA_NOSTR_BOOTSTRAP_RELAYS` | Bootstrap relay for discovery when no `--relay` is given |
| `--service-pubkey` | `BAHIA_NOSTR_SERVICE_PUBKEY` | Bahia service pubkey (status subscription, run-log fetch, single-service discovery trust) |
| `--service-id` | `BAHIA_NOSTR_SERVICE_ID` | Stable deployment identity for trust-epoch reads |
| `--operator-root-pubkey` | `BAHIA_NOSTR_OPERATOR_ROOT_PUBKEY` | Independent operator root that signs trust epochs; never the service key |
| `--trusted-service-pubkey` | `BAHIA_NOSTR_TRUSTED_SERVICE_PUBKEYS` | Trusted service pubkeys for bootstrap discovery (repeatable) |
| `--org` | `BAHIA_ORG_ID` | Organization UUID for organization-scoped intents |
| `--eose-timeout` | `BAHIA_EOSE_TIMEOUT` | Wait for relay EOSE on reads (default `5s`) |
| `--result-timeout` | `BAHIA_RESULT_TIMEOUT` | Wait for an intent status or ContextVM result (default `30s`) |
| `--result-retries` | — | `logs run` republish attempts after a timeout (default `2`) |
| `--encrypted` | — | Gift-wrap the `logs run` request (requires `--service-pubkey`) |
| `-o, --output` | — | `table` (default), `json`, `yaml` |

The CLI refuses a configuration that sets both a local key and a bunker, and never generates a throwaway NIP-46 identity. `bahia auth inspect` prints the configured signer's pubkey and npub.

Relay resolution is ordered: `--relay`, then `BAHIA_NOSTR_RELAYS`, then trusted bootstrap discovery, which needs at least one bootstrap relay and one trusted service pubkey (`--trusted-service-pubkey` or `--service-pubkey`).
With `--service-id` and `--operator-root-pubkey`, pass explicit `--relay` URLs
or `BAHIA_NOSTR_RELAYS`; old-key relay discovery is refused. The CLI verifies
the root-signed trust epoch and persists the accepted high-water mark before
subscribing to service-authored fleet state. A missing or invalid head after an
accepted epoch, or a trust query that does not complete, fails closed.

## How reads work

Reads subscribe to the service's canonical `30900` records, keep a local event store under `$BAHIA_DATA_DIR/store/<service-pubkey>/` (or `$XDG_DATA_HOME/bahia/store/<service-pubkey>/`), and wait up to `--eose-timeout` for every relay to reach EOSE. When no relay reaches EOSE the command prints a stale-data warning on stderr and still exits 0 with the local result.

Confidential families (organizations, members, secrets metadata, notification channels) are OCK-encrypted on the relay; the CLI unwraps the key envelope with the signer. A non-member sees `not readable with this key` with exit code 0.

## How writes work

Mutations are signed kind `30900` intents (see [Nostr Integration](nostr-integration.md#intents)). The CLI:

1. builds and signs the intent with a UUIDv7 `intent_id` (`--idempotency-key` to supply your own),
2. gift-wraps it when the domain is `org`, `secret`, `notification`, or `hiveci-policy` (a NIP-44-capable signer is required),
3. stores the signed event in its local outbox (`$XDG_DATA_HOME/bahia/outbox.bolt` or `~/.local/share/bahia/outbox.bolt`),
4. subscribes for the status, publishes, and requires at least one relay `OK`,
5. waits up to `--result-timeout` for the daemon's `30315` intent status.

Exit codes: `0` accepted, `1` rejected or conflict, `2` published but no status received (the command prints `intent_id` and `event_id`; inspect with `bahia outbox list`), `3` no relay accepted the event. Retry a timed-out intent with the same `--idempotency-key` rather than minting a new one.

### Hive-CI pipeline policies

Legacy SQL-only policies can be reviewed as unsigned drafts with `bahia-migrate --export-dir /absolute/new/dir export`; see the [legacy SQL cutover runbook](../runbooks/legacy-sql-cutover.md#operator-re-assertion-review). The `bahia` CLI, not the migration tool, signs approved drafts with the operator key.

```bash
bahia --relay wss://operator-relay.example --nostr-key-file operator.key \
  --service-pubkey "$BAHIA_NOSTR_SERVICE_PUBKEY" \
  hiveci-policy apply --file policy.json --op create --idempotency-key <attempt-uuidv7>
bahia hiveci-policy apply --file policy.json --op update \
  --expected-updated-at 2026-10-11T12:00:00Z --idempotency-key <new-attempt-uuidv7>
bahia hiveci-policy delete --id <policy-uuidv7> \
  --expected-updated-at 2026-10-11T12:00:00Z --idempotency-key <new-attempt-uuidv7>
```

The JSON file contains a stable, operator-minted UUIDv7 `id`, repository and
workflow selectors, service/environment UUIDs, `enabled`, and `metadata`.
The CLI adds `intent_id`, signs the `30900` intent, publishes through its
outbox, and waits for `30315`. The schema and exact tags are in the
[event spec](../event-spec.md#3-intents-30900-tbahia-intent). Reuse the same
`--idempotency-key` and identical file/revision on retry. This command is
fleet-scoped; it does not need `--org`.

Updates carry the record's canonical `updated_at` as `expected_updated_at`; on a stale revision the daemon answers `conflict`, so re-read and retry deliberately.

Three fields decide where a build goes; check each when you write a policy from another one:

- `branch_pattern` must match the repository's branch (`main` is not `master`).
- `metadata.staging_environment`, when present, is an environment **name**, and a deployment follows it. It must name the same environment as `environment_id`: the daemon refuses a policy where the two differ or the name matches no environment, and says which. Leave it out unless you need it. Policies stored before this check are not re-examined until they are applied again.
- `service_id` and `environment_id` name the service's own service and environment.

A deployment that never succeeded in an environment leaves the service out of that environment's later deployments; a wrong target is corrected by fixing the policy and deploying again.

Two operations are confidential request/response calls instead of intents: `logs run` (`deployments/run-logs-get`) and secret reveal (`services/secrets-reveal`, used by the web app). `logs run` waits for its reply subscription to reach EOSE before publishing, then republishes the same keyed request up to `--result-retries` times after each timeout so the daemon can replay its cached response.

## Operator identity recovery

`bahia-recover` is a separate operator tool, not a daemon subcommand. It uses a remote operator-root signer, controlled relays, and a dedicated recovery ledger. See the [identity recovery runbook](../runbooks/identity-compromise-recovery.md) for configuration, phase confirmations, and the forward-only cutover rule. `contain` verifies the daemon's durable kill-switch marker; `--confirm-daemon-unreachable` records an explicit operator assertion only when that marker is absent because the old daemon is already dead. `rotation-inventory` is available only when `rotate-external-secrets` is next; it persists and prints identifier-only credential references without resolving values or publishing a phase receipt. `rotate-external-secrets` reads identifier-only operator evidence from `--rotation-updates FILE`. `attest-readiness` requires `--consumer` and `--evidence-ids`; waivers additionally require `--waiver-reason consumer_disabled|consumer_isolated|consumer_decommissioned`. `attest-ack` is available for CLI, web, Loom, HiveCI, SoulFactory, and pinned runtimes under the operator authority. The production consumer-ack reader feeds `verify`, but SoulFactory and pinned runtimes remain pending and block live completion.

## Commands

### auth

```bash
bahia auth inspect
```

### services

```bash
bahia services list
bahia services get <service-id>
bahia services create --org "$ORG" --name payment-api --artifact-repo ghcr.io/acme/payment-api \
  --repo-source gitea --repo-coordinate acme/payment-api --clone-url https://git.example/acme/payment-api.git \
  --ci-provider hiveci --ci-workflow .hive/ci.yaml --runtime-type compose
bahia services update --org "$ORG" --service <service-id> --name payment-api-v2
bahia services update --org "$ORG" --service <service-id> --set-env LOG_LEVEL=debug --unset-env OLD_FLAG   # adopted services

# Direct runtime actions (also `bahia services actions deploy|restart|stop`)
bahia services deploy  --org "$ORG" --service <service-id> --environment <env-id> [--artifact <artifact-id>]
bahia services restart --org "$ORG" --service <service-id> --environment <env-id>
bahia services stop    --org "$ORG" --service <service-id> --environment <env-id>
```

`create` accepts `--id` to pin a client-minted UUID so a retried create is idempotent. Direct actions are `runtime` intents authorized by the `deployments:write` role in the organization; the daemon must have `direct_runtime_actions.enabled`.

`--set-env KEY=VALUE` and `--unset-env KEY` (both repeatable) change plain environment values of an **adopted** service and leave everything else that was adopted as it is. The change is recorded on the service and reaches the container with its next deployment (`bahia services deploy`, or the next build its pipeline policy deploys). Values that are secrets are not set this way: use `bahia secrets set`. A managed service takes its environment from `--managed-runtime-config-file`. Importing the same container again with `bahia adopt` replaces the recorded values with the container's.

`--set-restart POLICY` (`no`, `always`, `unless-stopped`, `on-failure`) and `--set-healthcheck-cmd COMMAND` replace the restart policy and the health check of an **adopted** service, for a container that was adopted without them. The command runs in the container's shell; `--healthcheck-interval`, `--healthcheck-timeout`, `--healthcheck-start-period` and `--healthcheck-retries` set its timings and otherwise Docker's defaults apply. Like `--set-env`, both reach the container with the service's next deployment.

`--set-stop-grace DURATION` (whole seconds, such as `45s`) replaces the time an adopted service's container is given to stop before it is killed. Adoption records the running container's own stop timeout; use the flag for a service adopted before Bahia kept it, or to change it. Without a recorded time a recreated container gets Docker's ten seconds.

```bash
bahia services update --org "$ORG" --service <service-id> --set-restart unless-stopped \
  --set-healthcheck-cmd 'curl -f http://127.0.0.1:3337/health' --healthcheck-interval 30s --healthcheck-retries 3
```

### app

```bash
bahia app onboard --org "$ORG" --name payment-api --artifact-repo ghcr.io/acme/payment-api \
  --repo-coordinate acme/payment-api --clone-url https://git.example/acme/payment-api.git \
  --environment production [--policy require-sbom] [--strategy replace] [--runtime-type compose]
```

Creates the service, its environment, and an optional pipeline policy binding in one workflow; pass `--idempotency-key` to retry after inspecting partial results.

### environments

```bash
bahia environments list
bahia environments get <environment-id>            # includes deployment units
bahia environments create --org "$ORG" --name production --units-file units.json
bahia environments update <environment-id> --units-file units.json --expected-updated-at <rfc3339>
bahia environments units list   <environment-id>
bahia environments units create <environment-id> --file unit.json [--default-unit-key max]
bahia environments units update <environment-id> <key> --file unit.json
```

`--units-file` replaces the complete explicit unit set (`[]` returns to the implicit default); omitting it on update leaves units unchanged. Unit flags (`--unit-key`, `--unit-runtime-type`, `--unit-endpoint-ref`, `--unit-compose-dir`, `--unit-reconcile-mode`, …) describe a single unit inline. Unit `runtime_type` accepts `docker`, `compose`, `kubernetes`, `podman`, `vm-firecracker`, or `vm-qemu`; the domain validator is authoritative. Environment-level flags cover `--strategy` (`replace`, `blue_green`, `canary`), `--reconcile-mode` and `--default-reconcile-mode` (`observe_only`, `auto_apply`, `approval_required`, `disabled`), `--protected`, `--secret-scope-mode` (`service`, `environment`, `unit`), `--failure-domain-label`, `--runtime-config-file`, and `--loom-worker-selector-file`.

### builds and artifacts

```bash
bahia builds request --org "$ORG" --service <service-id> --git-ref <branch|tag|sha> \
  --credential-ref <repository-credential-secret-id> --artifact-repo <registered-repo> \
  [--idempotency-key <uuidv7>] --result-timeout 120s
bahia builds list --service <service-id> [--limit 20 --offset 0]
bahia builds get --build <build-id>

bahia artifacts list --service <service-id> [--limit 50 --offset 0]
bahia artifacts get --artifact <artifact-id>
bahia artifacts register --service <service-id> --build <build-id> --image-repo <repo> --image-tag <tag> --image-digest sha256:… [--id <uuid>] [--sbom-url …] [--signature-ref …] [--scan-status …] [--metadata-file …]
bahia artifacts import-observed --service <service-id> --environment <env-id> [--deployment-unit <unit-id>] \
  --image-repo <repo> --image-tag <tag> --image-digest sha256:<observed-digest>
```

`builds request` queues a Hive-CI run through the daemon's mirror initiator (`hiveci.initiator.enabled`); the accepted status `data` carries the build ID, and the daemon registers the resulting artifact from signed Hive-CI evidence. The organization is derived from the service; a supplied `--org` must match. First-time mirroring can exceed 30 seconds, so raise `--result-timeout`. `--build-arg` is accepted by the parser but the fleet-local dispatch contract has no build-argument field, so a request with build arguments is rejected before any side effect.

`import-observed` registers an image that is already running and that the daemon itself observes (digest and `bahia.*` container labels must match) as governed lineage. It is gated by `hiveci.allow_live_artifact_import` (default `false`) and never changes desired state; follow it with a reviewed deployment.

### deployments

```bash
bahia deployments preview --service <service-id> --environment <env-id> --artifact <artifact-id> \
  [--managed-runtime-config-file runtime.json] [--compact]
bahia deploy   --org "$ORG" --service <service-id> --environment <env-id> --artifact <artifact-id> \
  [--deployment-unit <unit-id>] [--expected-desired-state-hash <hash-from-preview>]
bahia rollback --org "$ORG" --service <service-id> --environment <env-id> --deployment-unit <unit-id> \
  --target-artifact <prior-artifact-id> --supersedes-intent <current-intent-id>
bahia deployments approve --org "$ORG" --intent <intent-id> --expected-updated-at <rfc3339>
bahia deployments reject  --org "$ORG" --intent <intent-id> --expected-updated-at <rfc3339>
bahia deployments route-attach --service <service-id> --environment <env-id> --deployment-unit <unit-id> \
  --hostname api.example.com --upstream-port 8080 --health-path /healthz [--internal=false]
```

`bahia deploy` and `bahia rollback` are shorthand for `bahia deployments deploy|rollback`. `preview` returns the authoritative desired-state hash and a bounded plan in the accepted status; `--compact` returns only the hash and a structural summary (environment variable *names* only). `route-attach` plans and applies managed HTTPS routing for the current artifact without redeploying it; internal HTTPS is attached automatically when configured unless `--internal=false`.

### state

```bash
bahia state list
bahia state drifted        # records whose drift_status is exactly "drifted"
```

### adopt

```bash
bahia adopt scan --target prod=prod-docker [--environment prod=production] [--offset 0 --limit 20]
bahia adopt import --org "$ORG" --target prod=prod-docker \
  --select prod/<container-id>=payment-api \
  --environment-id prod=<environment-uuidv7> \
  --service-id prod/<container-id>=<service-uuidv7> \
  --idempotency-key <attempt-uuidv7> \
  [--non-secret-env PASSWORD_MIN_LENGTH] [--secret-ref DB_PASSWORD=cred_<id>:1]
```

Targets are server-managed endpoint references (`alias=endpointRef`); raw Docker
hosts are forbidden. A signed import requires explicit selections and one
UUIDv7 `--environment-id` per target plus one UUIDv7 `--service-id` per
selection. `--all` is rejected. Keep all IDs fixed on retries. `scan` returns
a redacted findings page; `import` returns an intent ID and candidate count.
Both require the signer in `adoption.allowed_pubkeys`. `--secret-ref` binds an
inline environment key to an active Signet credential labelled
`<org-id>/<service-id>/<name>`; the intent carries only references.

### dns

```bash
bahia dns zone-create --name prod.example --visibility external --backend-ref powerdns-prod --ttl 300 [--authoritative]
bahia dns zone-update   --file zone.json
bahia dns zone-delete   --name prod.example --expected-updated-at <rfc3339>
bahia dns endpoint-create|endpoint-update --file endpoint.json
bahia dns endpoint-delete --coordinate <id> --expected-updated-at <rfc3339>
bahia dns backend-create|backend-update --file backend.json
bahia dns backend-delete --ref <id> --expected-updated-at <rfc3339>
bahia dns policy-apply  --file dns-policy.json
bahia dns policy-update --file dns-policy.json
bahia dns policy-delete --id <id> --expected-updated-at <rfc3339>
bahia dns record-set --zone prod.example --name api --type A --value 192.0.2.10 --ttl 60 \
  --reason "incident pin" [--expires-at 2026-09-04T12:00:00Z]
bahia dns override-retire --override-id <uuid> --reason "projection is authoritative"
bahia dns drift-remediate [--zone prod.example]
```

DNS is fleet-scoped: no `--org` is needed, and the signer must be a fleet operator. `record-set` pins a record as an override; `override-retire` expires it (the row remains as audit and retrying is idempotent). Zone visibility is `internal`, `external`, `edge`, or `mesh`; record types are `A`, `AAAA`, `CNAME`, `SRV`. See [DNS](features/dns.md).

### workers

```bash
bahia workers list
bahia workers show <worker-pubkey>
bahia workers cordon|uncordon|drain|undrain|maintenance-enter|maintenance-exit <worker-pubkey> [--reason …]
bahia workers labels-update <worker-pubkey> --labels '{"gpu":"a100"}'
bahia workers cleanup <worker-pubkey> [--mode reclaimable_only|aggressive] [--reason …]
bahia workers cleanup-orphans [--apply]      # dry-run by default
```

### logs

```bash
bahia logs run <run-id> [--tail 100] [--stream stdout|stderr|merged] [--encrypted]
```

### policies

```bash
bahia policies list
bahia policies get <policy-id>
bahia policies create --name require-sbom --rules '[{"type":"require_sbom"}]' --enforcement block [--environment <env-id>]
```

Policy mutations are fleet-scoped; `--enforcement` is `warn` or `block`.

### config

```bash
bahia --relay wss://relay.example --service-pubkey <daemon-pubkey> config publish --file config-request.json
bahia --relay wss://relay.example --service-pubkey <daemon-pubkey> config drift
bahia --relay wss://relay.example --service-pubkey <daemon-pubkey> config rollback <desired-event-id>
```

Config fabric desired state is published directly to relays as NIP-51/NIP-78 events signed by the operator; the daemon answers with `config-status:<service>:<policy>:<scope>` records. `publish` and `rollback` wait for EOSE from every relay before choosing the next version; `drift` compares desired versions with applied, rejected, and withdrawn status and can report stale local data with a warning. `--outbox-path` overrides the CLI outbox used for per-relay OK tracking.

### secrets

```bash
bahia secrets list <service-id>                                     # metadata only
bahia secrets set  <service-id> DATABASE_URL --credential-id cred_<64 hex> --credential-version 2 [--environment <env-id>]
bahia secrets delete <service-id> <secret-id>
```

Secret values live only in the daemon's secret store (Signet). Import the value first, labelled `<org-id>/<service-id>/<name>` (`signetctl import-credential <owner> --type credential --label <org-id>/<service-id>/DATABASE_URL --stdin`), then set the secret with `--credential-id` and `--credential-version`, both required: the intent carries only the reference, never a value. After rotating the credential in Signet, run the same command with the new version. A daemon without a secret store refuses the intent. The CLI never prints values; reveal is available in the web app. See [Secret store](../architecture/secret-store.md) and the [runbook](../runbooks/signet-secret-store.md).

### orgs

```bash
bahia orgs list
bahia orgs get <id-or-name>
bahia orgs create <name> [--display-name "ACME Corporation"]
bahia orgs delete <org-id>
bahia orgs members list <org-id>
bahia orgs members add    <org-id> <pubkey> --role viewer|deployer|admin|owner
bahia orgs members remove <org-id> <pubkey>
bahia orgs invites create <org-id> <pubkey> [--role viewer] [--expires-in 72]
bahia orgs invites delete <org-id> <invite-id>
```

Creating an organization requires a fleet operator or the organization's configured bootstrap owner.

### notifications

```bash
bahia notifications channels list
bahia notifications channels get <channel-id>
bahia notifications channels create --file channel.json     # full document, including confidential config
bahia notifications channels update --file channel.json
bahia notifications channels delete <channel-id>
```

Reads omit webhook URLs and credentials.

### package

```bash
bahia package repo apply --name libs --format npm --backend-type nexus --backend-ref nexus-main [--policy '{…}'] [--config '{…}']
bahia package repo delete --name libs [--force] [--reason …]
bahia package upload  --repository libs --package widgets --version 1.0.0 --file ./dist/widgets-1.0.0.tgz
bahia package promote --source-repository libs --target-repository production --package widgets --version 1.0.0 --filename widgets-1.0.0.tgz
bahia package yank    --repository production --package widgets --version 1.0.0 --filename widgets-1.0.0.tgz --reason "security issue" [--deprecated]
bahia package drift   --repository production [--include-artifacts]
```

Formats: `npm`, `pypi`, `conan`, `deb`, `rpm`, `pub`, `go_modules`, `gradle`. Backends: `nexus`, `pulp`, `filesystem_mock`. Repositories may be addressed by `--repository-id` instead of name.

### souls

```bash
bahia souls list [--status active|suspended|revoked] [--limit 50]
bahia souls get <agent-id>
bahia souls provision <agent-id> --template "31950:<pubkey>:<identifier>" [--tier lightweight|standard|heavy] [--brief …|--brief-file …] [--follow]
bahia souls await <request-id>
bahia souls suspend|resume|redeploy <agent-id>
bahia souls revoke <agent-id> --reason "…" [--force]
bahia souls regenerate <agent-id> --brief "…"
bahia souls templates list [--tier …]
bahia souls templates get <identifier>
bahia souls templates seed-fleet-roles <skills-checkout>
```

`souls` speaks the SoulFactory event contract directly (`5950` requests, `6950`/`7950` progress and results, `1950` actions, `31950`/`31951` templates and Souls) and needs `soul_factory.enabled` on the daemon. `--reply-timeout` (`BAHIA_SOUL_FACTORY_REPLY_TIMEOUT`, default 15m) bounds the wait for a terminal result.

### outbox

```bash
bahia outbox counts
bahia outbox list [--state pending|failed|published|all] [--limit 50]
bahia outbox retry <event-id> | --all
bahia outbox prune [--max-age 168h] [--confirm]     # dry run without --confirm
bahia outbox --daemon counts                          # daemon outbox, read-only
```

`--daemon` reads the daemon's outbox at `$BAHIA_DATA_DIR/nostr-cache/outbox.bolt`; `--outbox-path` overrides either location. Use `retry` on entries the daemon has abandoned (the `/health` check `canonical_delivery` lists them).

## Operator tools outside the CLI

- `bahia-deploy-edge preflight --base-file <host-compose.yml>` resolves the host project and checks Bahia/web images, the read-only release docs mount and required web bootstrap seed without applying. `apply --base-file <path> --receipt <current.json> --tag github-<7-hex> --release-dir <release-path> --backend-image <sha256-id-or-repo-digest> --web-image <sha256-id-or-repo-digest>` pins the typed project, waits for Bahia/web through the Compose SDK and atomically records the applied project. `snapshot --base-file <path> --receipt <backup.json>` captures a pre-deploy project; `--legacy-override <path>` is only for the first transition. `snapshot --source-receipt <backup.json> --receipt <safe.json> --safe-backend-image <admitted-digest>` prepares the rollback artifact. `rollback --receipt <safe.json> --current-receipt <current.json>` re-applies that exact project through the SDK and updates the current receipt only after successful wait. Receipts are private JSON artifacts, not Compose layering files; see the [edge runbook](../push-to-deploy-and-hiveci-runbook.md).
- `bahia-migrate` (`--config config.yaml`) manages the optional PostgreSQL index: `status` (exit 2 when migrations are pending), `up`, and `down --confirm [--to <stem>] [--force]`. `bahia-migrate nostr [--dry-run] [--relays …] [--relay-backfill]` converts event records stored under non-canonical event kinds in `nostr_events` into canonical events and publishes them; it is resumable and idempotent. `make migrate MIGRATE_CONFIG=… MIGRATE_ACTION=status` wraps the same binary.
- `bahia-migrate f74a-census --config <path> [--cutoff <RFC3339>] [--f74a-timeout 30m]` reads a repeatable-read PostgreSQL snapshot and reports F74a observation, package, and publication counts without changing data or the mounted configuration. `bahia-migrate f74a-compact --config <path> --cutoff <past-RFC3339> [--f74a-timeout 30m]` is also **read-only**. Its `hot_suppressible_observations_before_cutoff` is the exact count of old, unlinked, no-op observations still physically hot in that snapshot; `suppressible_observations_before_cutoff` also includes already archived history. `bahia-migrate f74a-restore-preflight --config <path> --cutoff <past-RFC3339> [--f74a-timeout 30m]` emits a bounded, unauthenticated inventory digest for source/isolated-restore comparison. It always reports `deletion_authorized false`; a matching inventory is not backup provenance or a trusted restore receipt. `bahia-migrate f74a-verify-receipt --config <path> --f74a-receipt <signed-json-path> [--f74a-verify-object] [--f74a-timeout 30m]` verifies an independently Ed25519-signed same-database backup/isolated-restore claim against the configured `db.f74a_backup_attestor_public_key` and current SQL inventory. With `--f74a-verify-object`, it also streams and hashes the exact signed local `file://` backup object (non-local schemes fail closed); neither check proves independent retention or revocation. It remains read-only and always prints `deletion_authorized false`. The default deadline is 30 minutes (`--f74a-timeout` accepts 1 second through 24 hours); timeout cancels the snapshot. Counts can change after the snapshot. `f74a-compact --confirm` is explicitly disabled: signed receipt verification lacks live backup-object retention/revocation, credential-recovery, and per-batch deletion admission proof. See the [F74a compaction runbook](../runbooks/f74a-backfill-and-compaction.md).
- `bahia-policy-census --config <path> --relays <url,...> [--max-rows 1000]` audits legacy SQL deployment-policy coordinates against an operator-supplied relay set using complete per-relay EOSE. Opt-in `--page-size <1..1000>` provides a bounded keyset dry-run; resumed pages require `--expected-policy-head <signed-event-id> --after-id <UUID>`, and each page has its own SQL snapshot. It reports relay-present conflicts without signing or publishing; coordinates with no valid relay event fail closed rather than receiving an absence verdict. The supplied set must match the signed canonical relay policy after sidecar precedence and be confirmed by EOSE on all configured, durable-projection-hinted, and signed-policy-expanded discovery relays plus effective relays; this read-only binding is **not** import authorization or a writer fence. Any unavailable, refusing, or truncated relay aborts with no partial report. See the [policy census runbook](../runbooks/legacy-policy-census.md).
- `bahia-migrate legacy-cutover --config <path>` emits one read-only JSON census of the legacy SQL families and pending/failed signed SQL outbox. Its `blockers` list identifies every nonempty source and exact row count; it exits nonzero on any blocker or incomplete census. `--confirm-quiesced --outbox-path <absolute-daemon-outbox>` can seal only a fully empty census in the stopped daemon's existing local outbox. Neither mode imports SQL rows or proves relay delivery. See the [offline cutover procedure](../runbooks/legacy-sql-cutover.md).
- `bahia-migrate outbox-transfer --target default|control-plane --config <path> [--after <token>] [--max-rows 1000]` is a **read-only inventory** of pending legacy PostgreSQL signed-outbox rows. It validates each event ID and signature and reports rows with recorded relay attempts as conflicts. Each page reads at most 10,000 rows in bounded SQL batches and emits `next_after` for the following page; the token carries the cumulative conflict count so a later clean page cannot hide an earlier conflict. Save and reuse the token verbatim across restarts, but treat it as a moving keyset position, not a snapshot: concurrent inserts or updates behind it can be missed. Quiesce SQL writers for an exhaustive census; otherwise repeat a full census from the beginning and reconcile changes. `next_after` empty only ends that pass. Every intact zero-recorded-attempt row reports `prior_relay_acceptance=unknown`; a relay may already have accepted it. The command never enqueues, re-targets, signs, or publishes rows. `--apply` explicitly fails before database access: no enforceable old-publisher fence, cross-store activation, or effective durable relay-policy proof is available. See the [transfer safety boundary](../runbooks/nostr-event-store-lifecycle.md#transfer-activation-safety-boundary).
- `soulfactory-legacy-adoption-report -input <snapshot.json>` writes a deterministic report from a sanitized snapshot of running agent containers; it contacts nothing and exits 3 when an agent has conflicting Soul identity evidence.

## Related

- [Getting Started](getting-started.md)
- [MCP Tools](mcp-tools.md)
- [Nostr Integration](nostr-integration.md)

### Offline gateway ownership

`bahia llm-gateway-ownership inspect --config /etc/bahia/config.yaml` reads
protected local bindings and retained effect receipts, and requests authoritative
physical namespace evidence. Stop the daemon first; inspection opens the journal
read-only and transitions require its exclusive storage lock without creating,
repairing, replacing or quarantining it. Empty/corrupt authority journals are a
hold. An unsupported adapter prints the retained evidence and
returns an inspection-unavailable error, not proof of absence. When an exact
`llm.gateways.<ref>.admin_credential` is configured, the command opens the dedicated
Signet requester using the same protected-file bootstrap as the daemon, after
installing configured outbound admission and the durable containment fence.
Only configured Signet relays may be contacted, never control-plane relays or the
service signer. An explicit `nostr.public_key` pin is required to establish that
the requester is not the service identity, including local-signer configurations;
a missing pin or identical requester is refused before Signet relay contact.
Config is validated even when `llm.enabled` is false. Static
admin tokens/files are refused; no token is loaded from them. Credential support
does not substitute for backend evidence. The HTTP adapter makes authenticated
`GET /api/v1/namespace` through the same per-request Signet/lease/timeout boundary
as route operations. A compatible companion and deployed approved pinned LiteLLM
extension must provide complete physical inventory; unsupported, partial or
malformed witness responses fail closed. Local protocol tests do not establish
real pinned-backend or deployed acceptance.

`bahia llm-gateway-ownership adopt --config /etc/bahia/config.yaml --namespace PHYSICAL_ID --route ROUTE_UUID --environment ENV_UUID --config-hash EXACT_HASH --exclusive-writer --confirm`
binds a legacy resource only after its exact inspected configuration and aliases
are confirmed. `--config-hash absent` enrolls an authoritatively absent candidate.

`bahia llm-gateway-ownership retire --config /etc/bahia/config.yaml --namespace PHYSICAL_ID --route ROUTE_UUID --environment ENV_UUID --config-hash absent --exclusive-writer --confirm`
retains a revisioned tombstone only after the old route and public aliases are
proven absent. These operations never delete resources or publish deployment
success. They require caller ownership (or root access) and non-symlinked,
non-group/world-writable configuration and daemon state. See the
[gateway ownership runbook](../runbooks/llm-gateway-ownership.md).
