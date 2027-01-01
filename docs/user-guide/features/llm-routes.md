# LLM Routes

**LLM** (`/llm`) manages model-serving routes, immutable releases, environment deployments, approvals, rollback, and observed serving state. Enable the feature with `llm.enabled` and configure its adapter and protected credentials.

## Routes and releases

A route names the stable inference endpoint and its routing policy. A release pins the model reference and serving configuration used by a deployment. Secret-backed request headers are stored as secret references; values are resolved only at apply time and are not published in route records.

MCP provides:

- Routes: `bahia_llm_list_routes`, `bahia_llm_create_route`, `bahia_llm_update_route`
- Releases: `bahia_llm_register_release`, `bahia_llm_list_releases`
- Operations: `bahia_llm_deploy`, `bahia_llm_approve_deployment`, `bahia_llm_reject_deployment`, `bahia_llm_rollback`
- Assistant receipts: `bahia_assistant_llm_deploy`, `bahia_assistant_llm_approve_deployment`, `bahia_assistant_llm_rollback`

The web controls publish signed LLM intents and follow bounded intent status plus canonical route, release, deployment, and observation records.

**Unsigned release/lifecycle tools remain paused.** MCP/assistant lifecycle
calls refuse before submitting an intent because a transport principal is not
an operator signature. Genuine operator-signed relay intents use the encrypted
canonical release/deployment controller and retained relay receipts. Provisioning
requires a current authorized snapshot, restart-safe effect and ownership fences,
exact-version Signet credentials and authoritative backend observations. An old
SQL deployment row or local-only request event never authorizes provisioning.

## Deployment

Create a route, register a release with an immutable model reference, select an
environment, submit a signed deployment, approve it when required, and follow
canonical serving state and drift. The HTTP client supports the companion's
namespace witness contract; execution remains fail-closed without deployment of
the approved pinned LiteLLM extension/companion and actual credential grants.
Client support is not evidence of deployed provisioning or real backend acceptance.

An accepted request is not proof that the gateway serves the release. Confirm the canonical deployment state and an observation from the configured adapter. Rollback selects a known release for the same route and environment.

## Gateway credentials

Canonical administration requires `secret_store.backend: signet` and an exact
system credential reference; static `auth_token` and `auth_token_file` are not
canonical credentials:

```yaml
llm:
  default_gateway_ref: fleet
  gateways:
    fleet:
      type: http
      base_url: https://gateway-admin.example
      timeout: 10s
      admin_credential:
        key_id: fleet
        credential_id: cred_<64 lowercase hex>
        version: 1
```

The Signet owner, management pubkey, relay allowlist and dedicated requester key
are configured under `secret_store.signet`. An authorized operator must import
this bearer under the exact label `bahia-system/gateway-admin/fleet` and grant
the requester owner-wide delivery. Bahia additionally enforces the exact label;
configuration does not mint a grant or provide server-side per-label restriction.
Each HTTP request resolves the configured version; rotation, denial, expiry,
wrong owner/label or missing credentials fail closed before gateway HTTP.
Changing the version or requester identity changes snapshot authority and requires
fresh authorization; no cached or latest-version fallback is used.

Do not place tokens or provider keys in route content, release metadata or browser
configuration. Both namespace inspection and route calls resolve a fresh credential
through the same transport boundary. Configuration alone cannot enable provisioning:
the compatible companion and approved pinned LiteLLM extension must be deployed,
and actual Signet authorization/backend witness require separate acceptance.

## Troubleshooting

- **No routes:** verify `llm.enabled` and relay catch-up.
- **Deployment pending:** check approval and adapter connectivity.
- **Drift:** compare desired release with the observed route state.
- **Unauthorized:** confirm fleet/operator and organization permissions for the route's environment.

## Related

- [Environments](environments.md)
- [ML Models](ml-models.md)
- [Policies](policies.md)

## Physical resource ownership

The gateway route keeps its existing route UUID name. It belongs to exactly one
route/environment binding in one physical gateway namespace, including its
public-model and path aliases. A second environment cannot take over the same
route; a different route cannot reuse an active public alias. Namespace locking
precedes environment locking, including admission, so differently named gateway
references do not bypass the physical fence. Ownership grants no approval or
execution authority.

Legacy resources and changed public keys require explicit local operator
inspection/adoption/retirement with the daemon stopped. Bahia never silently
renames, deletes or adopts them. The HTTP adapter requests authenticated
`GET /api/v1/namespace`, requiring `namespace_id`, `complete: true` and an explicit
full `routes` array including unmanaged aliases. Missing or partial evidence,
malformed identities, duplicate JSON object keys, unknown fields and trailing
JSON refuse inspection; 404 is unsupported, not an empty gateway. Duplicate
resource entries remain collision evidence. The actual backend witness and
Signet-pinned admin credentials are required, with no static-token bypass. See the [ownership runbook](../../runbooks/llm-gateway-ownership.md)
for actual prerequisites, protected state handling and transition commands.
