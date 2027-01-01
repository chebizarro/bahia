import { describe, it, expect, beforeEach, vi } from 'vitest';

const authMock = vi.hoisted(() => ({
  authState: { status: 'authenticated', pubkey: 'a'.repeat(64), relays: {} },
  signWithAuth: vi.fn(),
  updateAuthProfile: vi.fn((profile) => profile)
}));

vi.mock('$lib/stores/auth.js', () => authMock);
vi.mock('../../src/lib/stores/auth.js', () => authMock);

const pubkey = 'a'.repeat(64);

function createPool() {
  const pool = {
    options: null,
    unsubscribe: vi.fn(),
    subscribe: vi.fn((options) => { pool.options = options; return { unsubscribe: pool.unsubscribe }; })
  };
  return pool;
}

function kind0(content, created_at, author = pubkey) {
  return { kind: 0, pubkey: author, created_at, content: typeof content === 'string' ? content : JSON.stringify(content), tags: [] };
}

describe('session profile', () => {
  let profile;

  beforeEach(async () => {
    vi.resetModules();
    vi.clearAllMocks();
    profile = await import('../../src/lib/nostr/profile.js');
  });

  it('asks the relays the signer reads for the operator\'s own kind 0', () => {
    const pool = createPool();
    profile.followSessionProfile({
      pool, pubkey,
      relays: [...profile.profileReadRelayUrls({
        'wss://read.example': { read: true, write: false },
        'wss://write-only.example': { read: false, write: true }
      }), 'https://deployment.example/relay']
    });
    expect(pool.options.relays).toEqual(['wss://read.example/', 'wss://deployment.example/relay']);
    expect(pool.options.filters).toEqual([{ kinds: [0], authors: [pubkey], limit: 1 }]);
  });

  it('keeps the newest profile whichever relay answers first', () => {
    const pool = createPool();
    const onProfile = vi.fn();
    profile.followSessionProfile({ pool, pubkey, relays: ['wss://one.example', 'wss://two.example'], onProfile });
    pool.options.onEvent(kind0({ display_name: 'Newer' }, 200), 'wss://one.example');
    pool.options.onEvent(kind0({ display_name: 'Older' }, 100), 'wss://two.example');
    pool.options.onEvent(kind0({ display_name: 'Newest' }, 300), 'wss://two.example');
    expect(onProfile.mock.calls.map(([metadata]) => metadata.display_name)).toEqual(['Newer', 'Newest']);
  });

  it('ignores another author, another kind and content that is not a profile', () => {
    const pool = createPool();
    const onProfile = vi.fn();
    profile.followSessionProfile({ pool, pubkey, relays: ['wss://one.example'], onProfile });
    pool.options.onEvent(kind0({ name: 'impostor' }, 500, 'b'.repeat(64)));
    pool.options.onEvent({ ...kind0({ name: 'note' }, 500), kind: 1 });
    pool.options.onEvent(kind0('not json', 500));
    pool.options.onEvent(kind0('[1,2]', 500));
    expect(onProfile).not.toHaveBeenCalled();
    pool.options.onEvent(kind0({ name: 'biz' }, 100));
    expect(onProfile).toHaveBeenCalledOnce();
  });

  it('updates the session by default and stops when asked', () => {
    const pool = createPool();
    const stop = profile.followSessionProfile({ pool, pubkey, relays: ['wss://one.example'] });
    pool.options.onEvent(kind0({ display_name: 'Biz', picture: 'https://example.com/a.png' }, 100));
    expect(authMock.updateAuthProfile).toHaveBeenCalledWith({ display_name: 'Biz', picture: 'https://example.com/a.png' });
    stop();
    expect(pool.unsubscribe).toHaveBeenCalledOnce();
  });

  it('reads the deployment\'s profile relays from an injected seed only', () => {
    globalThis.window = { __BAHIA_BOOTSTRAP__: { profile_relay_urls: ['wss://people.example', 'https://not-a-relay.example', 7] } };
    try {
      expect(profile.deploymentProfileRelayUrls()).toEqual(['wss://people.example/']);
      globalThis.window.__BAHIA_BOOTSTRAP__ = { relay_urls: ['wss://fleet.example'] };
      expect(profile.deploymentProfileRelayUrls()).toEqual([]);
    } finally {
      delete globalThis.window.__BAHIA_BOOTSTRAP__;
    }
  });

  it('asks nothing without relays or a pool', () => {
    const pool = createPool();
    profile.followSessionProfile({ pool, pubkey, relays: [] })();
    profile.followSessionProfile({ pool: null, pubkey, relays: ['wss://one.example'] })();
    expect(pool.subscribe).not.toHaveBeenCalled();
  });
});
