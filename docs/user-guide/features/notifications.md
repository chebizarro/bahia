# Notifications

**Notifications** (`/notifications`) manages organization-scoped delivery channels. The delivery log is available at `/notifications/log`.

## Channels

Supported channel types include webhook and Nostr DM delivery. A channel defines its organization, event filters, destination configuration, enabled state, and retry policy.

Create and edit channels in the web app or with the CLI:

```bash
bahia notifications channels list
bahia notifications channels get <channel-id>
bahia notifications channels create --file channel.json
bahia notifications channels update --file channel.json
bahia notifications channels delete <channel-id>
```

MCP provides list/get/create/update/delete/test tools under `bahia_*_notification_channel` names. Channel responses redact webhook URLs, tokens, and other credentials.

## Authorization and encryption

Channel records are encrypted with the organization's OCK. The signer must be able to unwrap that key and hold the organization permission required by the action. Service-only delivery credentials remain inside the encrypted service payload and are never returned to a browser, CLI, or MCP caller.

External MCP calls pass through the platform authorization gate in addition to organization checks. Treat an externally exposed MCP endpoint as an administrative surface.

## Filters and delivery

Filters select normalized event types such as deployment, policy, security, backup, route, or runtime alerts. A channel test uses the stored configuration without revealing it.

Delivery uses the daemon's retained service-signed, encrypted channel records and
canonical delivery windows, without PostgreSQL. SQL rows never supply fallback
channels or delivery authority. A missing signer, local state, confidential
encryptor, or resolved confidential-dedupe system key makes delivery explicitly
unavailable; readiness failures for missing system keys or fleet-operator
configuration remain refusals.

Each channel has one encrypted canonical window with at most 50 attempts, within
both the 60 KiB plaintext budget and the local store's 65,535-byte encoded-content
limit. This window is the only delivery authority; there is no SQL archive behind
it. Every pending or retrying attempt retains its ID and full original payload.
Only `sent` and `failed` outcomes are terminal and reclaimable. Terminal history
may be shortened and its payloads summarized to make room.

Admission reserves all unresolved attempts and the current mutation target before
reclaiming terminal history. If they cannot fit, the mutation reports explicit
retention-capacity backpressure without changing the accepted window or sending
HTTP. An update never succeeds by trimming its own target. A recorded terminal
outcome can release capacity for a subsequent attempt; read acknowledgments do
not prove completion and cannot release capacity.

Channel deletion is held while any retained attempt is unresolved, including an
HTTP request that has started but has not recorded its outcome. The channel and
window remain intact during the hold. Retention does not cancel or mark uncertain
effects complete to make deletion or admission succeed.

Webhook failures expose HTTP status or a stable transport error, never destination
URLs or response bodies that might reflect credentials. MCP exposes
`bahia_list_notifications` and `bahia_get_notification`. Both
`bahia_mark_notification_read` and `bahia_dismiss_notification` report unsupported
mutations: delivery status is not a UI read flag.

## Troubleshooting

- Confirm the signer can read the organization and channel record.
- Verify the event type matches the channel filter.
- Use **Test** to separate destination credentials from event matching.
- Inspect the delivery log and daemon readiness rather than assuming relay acceptance means delivery.

## Related

- [Organizations](organizations.md)
- [Deployments](deployments.md)
- [Security](security.md)
- [Route Canaries](route-canaries.md)
