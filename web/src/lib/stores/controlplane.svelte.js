import { boot, getEventStore, getPool, getRelayUrls, getServicePubkey, onStoreRefresh } from '../nostr/boot.js';
import { toWebSocketUrl } from '../nostr/pool-utils.js';
import { initStoreFirstSubscriptions, teardownStoreFirstSubscriptions } from './collections/store-first-subscriptions.js';
import { markConnecting, markDisconnected, markError, markEventIngested, markRelayEose, markSyncing, resetSyncStatus } from './sync-status.svelte.js';

export {
  services, environments, states, llmRoutes, llmRouteStates, artifacts, builds,
  deploymentIntents, deploymentRuns, policies, packageRepositories, packageArtifacts,
  packagePromotions, workers, workerAssignments, workerDrainStatuses,
  workerEligibilityPreviews, workerCleanupExecutions, workerJobs, operations,
  events, sbomRefs, sbomAvailability, sbomRefsByArtifact, getSBOMRefsForArtifact,
  hasSBOMForArtifact, sbomArtifactIds, backupRepositories, backupPolicies,
  backupRecipes, backupDefinitions, backupRuns, backupVerifications, backupRestores,
  backupRetentionRuns, backupRuntimeObservations, backupAttestations, mlModels,
  mlModelVersions, mlEndpoints, mlEndpointStates, upsertServiceProjection
} from './collections/index.svelte.js';

export const controlplaneConnection = $state({
  status: 'idle',
  connected: false,
  ready: false,
  bootstrapComplete: false,
  relays: [],
  servicePubkey: '',
  lastError: null,
  lastEoseAt: null,
  lastEventAt: null,
  reconnects: 0,
  /** The protected (NIP-42) bootstrap REQ reached EOSE for this session. */
  protectedReadsReady: false,
  /** Last CLOSED reason of the protected bootstrap REQ (e.g. `restricted:`). */
  protectedReadError: null
});

let bootstrapPromise = null;
let stopConnectionStatus = null;
let stopIdentityRefresh = null;
let completedRelays = new Set();

function observeConnections(pool) {
  stopConnectionStatus?.();
  stopConnectionStatus = pool.onConnectionStatus?.((_relay, status) => {
    const wasConnected = controlplaneConnection.connected;
    controlplaneConnection.connected = pool.getConnectedRelays(controlplaneConnection.relays).length > 0;
    if (wasConnected && !controlplaneConnection.connected) {
      controlplaneConnection.status = 'disconnected';
      markDisconnected();
    } else if (!wasConnected && controlplaneConnection.connected) {
      if (controlplaneConnection.ready) controlplaneConnection.reconnects++;
      controlplaneConnection.status = controlplaneConnection.bootstrapComplete ? 'live' : 'syncing';
    }
  }) || null;
}

export async function bootstrapControlplane({ force = false } = {}) {
  if (bootstrapPromise && !force) return bootstrapPromise;
  if (controlplaneConnection.ready && !force) return { ok: true };
  bootstrapPromise = (async () => {
    try {
      await boot();
      const store = getEventStore();
      const pool = getPool();
      const relays = [...new Set(getRelayUrls().map(toWebSocketUrl).filter(Boolean))];
      const servicePubkey = getServicePubkey();
      if (!store || !pool || !servicePubkey) throw new Error('Bahia event store requires a trusted deployment service pubkey');
      if (!relays.length) throw new Error('No browser Nostr relays configured by deployment bootstrap');
      if (force) teardownStoreFirstSubscriptions();
      controlplaneConnection.relays = relays;
      controlplaneConnection.servicePubkey = servicePubkey;
      controlplaneConnection.status = 'syncing';
      controlplaneConnection.ready = true;
      controlplaneConnection.bootstrapComplete = false;
      controlplaneConnection.lastError = null;
      completedRelays = new Set();
      controlplaneConnection.protectedReadsReady = false;
      controlplaneConnection.protectedReadError = null;
      markConnecting(relays);
      markSyncing();
      observeConnections(pool);
      const handlers = {
        onEvent: () => {
          controlplaneConnection.lastEventAt = new Date().toISOString();
          markEventIngested();
        },
        onEose: (relay, scope) => {
          controlplaneConnection.lastEoseAt = new Date().toISOString();
          // Bootstrap completes on the public REQ: the protected REQ only
          // reaches EOSE after NIP-42 AUTH, which a signed-out page never does.
          if (scope === 'protected') {
            controlplaneConnection.protectedReadsReady = true;
            controlplaneConnection.protectedReadError = null;
            return;
          }
          const key = toWebSocketUrl(relay);
          if (completedRelays.has(key)) return;
          completedRelays.add(key);
          markRelayEose();
          if (completedRelays.size >= relays.length) {
            controlplaneConnection.bootstrapComplete = true;
            controlplaneConnection.status = 'live';
          }
        },
        onClosed: (reason, relay, _meta, scope) => {
          if (scope === 'protected') {
            // A dropped connection is not a refusal. The socket reopens and
            // replays the REQ, and the relay refuses then if it is going to;
            // connection state is reported on its own (observeConnections).
            if (_meta?.disconnected) return;
            // `restricted:` — authenticated but not admitted by the sidecar's
            // read policy; `auth-required:` only surfaces once AUTH failed.
            controlplaneConnection.protectedReadsReady = false;
            controlplaneConnection.protectedReadError = `${relay}: ${reason || 'relay closed'}`;
            return;
          }
          controlplaneConnection.lastError = `${relay}: ${reason || 'relay closed'}`;
          if (!controlplaneConnection.bootstrapComplete) controlplaneConnection.status = 'disconnected';
        }
      };
      initStoreFirstSubscriptions(handlers);
      stopIdentityRefresh?.();
      stopIdentityRefresh = onStoreRefresh(() => {
        const current = getServicePubkey();
        if (!current || current === controlplaneConnection.servicePubkey) return;
        teardownStoreFirstSubscriptions();
        controlplaneConnection.servicePubkey = current;
        controlplaneConnection.bootstrapComplete = false;
        controlplaneConnection.protectedReadsReady = false;
        controlplaneConnection.protectedReadError = null;
        controlplaneConnection.status = 'syncing';
        completedRelays = new Set();
        markSyncing();
        initStoreFirstSubscriptions(handlers);
      });
      return { ok: true };
    } catch (error) {
      controlplaneConnection.status = 'error';
      controlplaneConnection.ready = false;
      controlplaneConnection.lastError = error?.message || String(error);
      markError(controlplaneConnection.lastError);
      return { ok: false, reason: controlplaneConnection.lastError };
    } finally {
      bootstrapPromise = null;
    }
  })();
  return bootstrapPromise;
}

export function manualRetry() { return bootstrapControlplane({ force: true }); }

export function disconnectControlplane() {
  teardownStoreFirstSubscriptions();
  stopIdentityRefresh?.();
  stopIdentityRefresh = null;
  stopConnectionStatus?.();
  stopConnectionStatus = null;
  controlplaneConnection.status = 'disconnected';
  controlplaneConnection.connected = false;
  controlplaneConnection.ready = false;
  controlplaneConnection.bootstrapComplete = false;
  controlplaneConnection.protectedReadsReady = false;
  controlplaneConnection.protectedReadError = null;
  completedRelays.clear();
  markDisconnected();
}

export function resetControlplaneStore() {
  disconnectControlplane();
  controlplaneConnection.ready = false;
  controlplaneConnection.bootstrapComplete = false;
  controlplaneConnection.status = 'idle';
  controlplaneConnection.relays = [];
  controlplaneConnection.servicePubkey = '';
  controlplaneConnection.lastError = null;
  controlplaneConnection.lastEoseAt = null;
  controlplaneConnection.lastEventAt = null;
  controlplaneConnection.reconnects = 0;
  completedRelays.clear();
  resetSyncStatus();
}
