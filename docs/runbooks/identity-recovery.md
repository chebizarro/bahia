# Operator identity recovery

`bahia-recover` is an offline operator process. It never runs in the Bahia daemon and its bbolt ledger must not be the daemon's event store or outbox. Stop the daemon before the inventory phase so the operator can inspect the local event store. Controlled relays and that durable store are the canonical sources; PostgreSQL is not an inventory source. Cleanup relays are historical audit/deletion targets, not canonical publish or quorum targets.

Configure `nostr.service_id` as a stable deployment identifier (default `bahia-service-v1`). It must not change when the service pubkey rotates. The `identity_recovery` block requires a separate ledger path, the old pubkey, a machine-readable reason code, controlled relay URLs, cleanup relay URLs (including every controlled relay and any historical public relay), the complete consumer roster and per-consumer acknowledgment authorities, a reviewed list of accepted pre-compromise event IDs, and distinct operator and new-identity signers. The operator signer is NIP-46 or NIP-55L only. Mount NIP-46 client keys as files; do not put key material in YAML or command arguments. The new identity may use any `servicesigner` custody method with its required production transport and fencing. An optional old signer is permitted only through the delete-and-purge phase's quarantined NIP-09/decryption wrapper.

```yaml
nostr:
  service_id: bahia-service-v1
  sidecar:
    ack_signer:
      public_key: <dedicated-relay-ack-pubkey-hex>
      method: nip46
      bunker_uri: <sidecar-ack-bunker-uri-in-protected-config>
      client_secret_key_file: /run/secrets/sidecar-ack-client
  local_store:
    path: /var/lib/bahia/daemon.bolt
identity_recovery:
  ledger_path: /var/lib/bahia-recovery/incident.bolt
  old_pubkey: <old-pubkey-hex>
  reason_code: compromised
  controlled_relays: [wss://controlled.example]
  cleanup_relays: [wss://controlled.example, wss://relay.damus.io]
  consumer_roster: [daemon, sidecar, web, cli, dns, loom, soulfactory, hiveci, pinned-runtimes]
  acknowledgment_authorities:
    daemon: <new-service-pubkey-hex>
    sidecar: <dedicated-relay-ack-pubkey-hex>
    web: <operator-root-pubkey-hex>
    cli: <operator-root-pubkey-hex>
    dns: <dns-agent-pubkey-hex>
    loom: <operator-root-pubkey-hex>
    soulfactory: <operator-root-pubkey-hex>
    hiveci: <operator-root-pubkey-hex>
    pinned-runtimes: <operator-root-pubkey-hex>
  accepted_event_ids: [<reviewed-event-id-hex>]
  operator:
    public_key: <operator-root-pubkey-hex>
    signer:
      method: nip46
      bunker_uri: <bunker-uri>
      client_secret_key_file: /run/secrets/recovery-operator-client
  new_identity:
    public_key: <new-service-pubkey-hex>
    signer:
      method: nip55l
```

The sidecar acknowledgment identity is remote-signer-held in staging and
production; never export its private key. Pin the same public key in
`nostr.sidecar.ack_signer.public_key` and
`identity_recovery.acknowledgment_authorities.sidecar`. A NIP-55L deployment
may use `method: nip55l` (and its `nip55l` settings) instead. Do not combine
`ack_signer` with the legacy `ack_private_key_file`, which is retained only
for local development. The sidecar readiness output reports `ack_signer` as
`configured`, `unavailable`, or `ok`. A signer or local publication failure
degrades readiness; a publication error can leave a durably stored
acknowledgment even when its result was uncertain. Do not put bunker URLs or
client secrets in argv or logs.

### Retry the sidecar acknowledgment locally

After restoring the configured NIP-46/NIP-55L signer, send `SIGUSR1` to the
**bahia-relay process**, not the daemon or a container supervisor:

```bash
# Use the PID recorded by your sidecar service manager, in its PID namespace.
kill -USR1 "$SIDECAR_PID"
```

This is local administration authorized by the operating system's signal
permissions, not a remote user feature. Run the sidecar under its own dedicated
service account: only that account and root/privileged administrators may send
this control signal. Do not share its UID with untrusted workloads or grant
other workloads signal privileges (such as Linux `CAP_KILL`). The application
does not authenticate a separate operator identity from the signal; OS isolation
is the authorization boundary. A deployment that cannot enforce that boundary
must not expose process control to untrusted callers.

The signal coalesces one retry in the existing worker. It does not reload
configuration (`SIGHUP`), restart the process, poll signer health, scan relay
history, or clear poisoned trust. The worker reads the current nonpoisoned head,
reopens a failed signer session, verifies its configured public-key pin, and
reuses an existing valid acknowledgment for that exact head and authority.
Otherwise it signs and inserts one acknowledgment through the sidecar's normal
relay admission/persistence path. Repeated signals do not sign replacement
receipts for an already acknowledged head. A head change during signing cannot
make readiness report the new head acknowledged. Shutdown cancels in-flight
open/sign work and closes the signer session.

Inspect the sidecar's `/ready` output after the attempt: `ack_signer: ok` means
current-head evidence is retained locally and the signer health check succeeds;
`configured` means no completed current-head acknowledgment, and `unavailable`
requires checking signer custody/connectivity, the public-key pin, protected
state, and trust-epoch integrity before another explicit retry. Missing signer
configuration still requires a configuration reload or restart. Poisoned trust
requires evidence repair under the recovery procedure; `SIGUSR1` never resets
it or changes bootstrap authorization.

Local success is **not** controlled-relay quorum or fleet recovery acceptance.
Verify the exact current-head receipt using the recovery reader on every
required controlled relay; a mirror backlog or disconnected external relay can
still leave remote evidence missing. There is no new REST endpoint or remote
intent for this operation. On systems without Unix `SIGUSR1`, this process
control action is unavailable.

`accepted_event_ids` is an operator-reviewed allowlist from pre-compromise evidence, not an automatic trust decision based on old-key signatures or timestamps. The inventory scans old-key events on every cleanup relay through bounded, overlapping `until` pages and a final empty verification page, then merges the local store. EOSE closes one page, not the full audit. The ledger and signed receipt record each relay's page count, unique ID count, covered timestamp range, page limit, advertised NIP-11 limit, and final-empty termination proof. The signed receipt identifies relays by URL digest, not URL. Event IDs are deduplicated; a reviewed ID absent from the scan and local store gets a direct by-ID relay fetch before the engine reports a count and sample of missing IDs and refuses completion. A timestamp boundary that cannot be paged without a possible gap remains incomplete. The approved inventory digest is SHA-256 of the newline-joined, lexicographically sorted approved IDs. An empty reviewed list is represented by `accepted_event_ids: []`.

```bash
bahia-recover plan --config /etc/bahia/config.yaml
bahia-recover apply --config /etc/bahia/config.yaml --confirm-phase declare
bahia-recover status --config /etc/bahia/config.yaml
bahia-recover resume --config /etc/bahia/config.yaml --confirm-phase declare
bahia-recover abort --config /etc/bahia/config.yaml --confirm-abort
bahia-recover attest-readiness --config /etc/bahia/config.yaml --consumer dns --evidence-ids <verified-event-id>
bahia-recover attest-readiness --config /etc/bahia/config.yaml --consumer pinned-runtimes --evidence-ids <isolation-attestation-event-id> --waiver-reason consumer_isolated
bahia-recover attest-ack --config /etc/bahia/config.yaml --consumer web
bahia-recover attest-ack --config /etc/bahia/config.yaml --consumer loom
```

`plan` and `status` do not create a ledger or contact signers or relays. `apply` and `resume` require the exact next phase; a pending signed event is republished unchanged after interruption. Every controlled relay must acknowledge canonical publication. The quarantined old-key kind-5 e-tag deletion alone is sent to cleanup relays; every cleanup relay must return an OK (or protocol duplicate) for each deletion batch. OK-false, unresolved AUTH/CLOSED, and unreachable relays remain incomplete in the ledger and block phase completion. EOSE proves only that a relay finished its stored-event answer, never that old-key events were absent. Aborting is refused once an activated trust transition has been signed or observed, even if its phase receipt was interrupted. After cutover the workflow is forward-only.

Containment, domain reassertion, canonical credential rotation, and purge receipts have registered production adapters, and the production acknowledgment reader feeds verify and the activation gate. Each consumer still needs an independently verified signed readiness/acknowledgment record (or an explicit operator waiver recorded in the cut receipt); without them the relevant phase fails closed and no completion receipt is emitted. A waiver requires one or more event IDs proving the consumer is disabled, isolated, or decommissioned; `--waiver-reason` accepts only `consumer_disabled`, `consumer_isolated`, or `consumer_decommissioned`. The signed cut receipt carries each waived consumer, reason, and evidence IDs. Use `--confirm-daemon-unreachable` only when the old daemon has already died and its containment marker is absent; the receipt records an operator assertion, not observed containment. Supply `--rotation-updates FILE` with identifier-only source evidence or waivers. The operator must not interpret a signed `started` or `failed` receipt as completion. A `verify` failure lists consumers whose acknowledgment evidence or production enforcement is missing; signed acknowledgments do not waive a pending enforcement status. Inspect signed receipts and the activated trust-epoch head before retirement.

For the phase-by-phase operator checklist, purge evidence file, staging rehearsal, and live promotion gates, see [identity-compromise recovery](identity-compromise-recovery.md).
