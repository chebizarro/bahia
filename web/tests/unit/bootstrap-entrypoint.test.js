// @vitest-environment node
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';

const script = resolve('docker-entrypoint.d/40-bahia-bootstrap-env.sh');
let dir;
let output;

function run(relays, pubkeys, widgets, trust = {}) {
  return spawnSync('sh', [script], {
    encoding: 'utf8',
    env: {
      PATH: process.env.PATH,
      BAHIA_BOOTSTRAP_SCRIPT_PATH: output,
      PUBLIC_BAHIA_BOOTSTRAP_RELAYS: relays,
      PUBLIC_BAHIA_SERVICE_PUBKEYS: pubkeys,
      ...(widgets !== undefined ? { PUBLIC_WHEELHOUSE_ALLOWED_PUBKEYS: widgets } : {}),
      ...(trust.profileRelays !== undefined ? { PUBLIC_BAHIA_PROFILE_RELAYS: trust.profileRelays } : {}),
      ...(trust.serviceID ? { PUBLIC_BAHIA_SERVICE_ID: trust.serviceID } : {}),
      ...(trust.root ? { PUBLIC_BAHIA_OPERATOR_ROOT_PUBKEY: trust.root } : {}),
      ...(trust.inventoryIDs ? { PUBLIC_BAHIA_ACCEPTED_INVENTORY_IDS: trust.inventoryIDs } : {})
    }
  });
}

beforeEach(() => {
  dir = mkdtempSync(join(tmpdir(), 'bahia-seed-'));
  output = join(dir, 'bahia-bootstrap.js');
  writeFileSync(output, '// old build output\n');
});
afterEach(() => rmSync(dir, { recursive: true, force: true }));

describe('web runtime bootstrap entrypoint', () => {
  it('replaces any existing seed with validated runtime roots', () => {
    const result = run('wss://relay.example/nostr,ws://localhost:3334/relay', `${'a'.repeat(64)},${'b'.repeat(64)}`);
    expect(result.status, result.stderr).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain('relay_urls:["wss://relay.example/nostr","ws://localhost:3334/relay"]');
    expect(readFileSync(output, 'utf8')).toContain(`service_pubkeys:["${'a'.repeat(64)}","${'b'.repeat(64)}"]`);
    expect(readFileSync(output, 'utf8')).not.toContain('old build output');
  });

  it('names profile relays only when the deployment sets them, and validates them as relays', () => {
    expect(run('wss://relay.example', 'a'.repeat(64)).status).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain('profile_relay_urls:[]');
    expect(run('wss://relay.example', 'a'.repeat(64), undefined, { profileRelays: 'wss://people.example, wss://more.example/x' }).status).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain('profile_relay_urls:["wss://people.example","wss://more.example/x"]');
    const bad = run('wss://relay.example', 'a'.repeat(64), undefined, { profileRelays: 'https://people.example' });
    expect(bad.status).not.toBe(0);
    expect(bad.stderr).toContain('invalid relay URL');
  });

  it('leaves the seed readable by the web server worker, which is not its owner', () => {
    const result = run('wss://relay.example/nostr', 'a'.repeat(64));
    expect(result.status, result.stderr).toBe(0);
    expect(statSync(output).mode & 0o777).toBe(0o644);
  });

  it('preserves valid delimiter characters and leaves no partial temp file', () => {
    const relays = 'wss://relay.example/nostr?a=1&b=2#section';
    const keys = 'a'.repeat(64);
    const result = run(` ${relays} `, ` ${keys} `);
    expect(result.status, result.stderr).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain(`relay_urls:["${relays}"]`);
    expect(readFileSync(output, 'utf8')).toContain(`service_pubkeys:["${keys}"]`);
    expect(readdirSync(dir)).toEqual(['bahia-bootstrap.js']);
    const before = readFileSync(output, 'utf8');
    expect(run('wss://relay.example/a|bad', keys).status).not.toBe(0);
    expect(readFileSync(output, 'utf8')).toBe(before);
    expect(readdirSync(dir)).toEqual(['bahia-bootstrap.js']);
  });

  it('emits the optional widget publisher allowlist and denies all when it is unset', () => {
    const relays = 'wss://relay.example/nostr';
    const keys = 'a'.repeat(64);
    expect(run(relays, keys).status).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain('widget_pubkeys:[]');
    expect(run(relays, keys, `${'c'.repeat(64)},${'d'.repeat(64)}`).status).toBe(0);
    expect(readFileSync(output, 'utf8')).toContain(`widget_pubkeys:["${'c'.repeat(64)}","${'d'.repeat(64)}"]`);
    const before = readFileSync(output, 'utf8');
    const invalid = run(relays, keys, 'not-a-pubkey');
    expect(invalid.status).not.toBe(0);
    expect(invalid.stderr).toContain('invalid widget pubkey');
    expect(readFileSync(output, 'utf8')).toBe(before);
  });

  it('fails on missing or invalid roots without changing the seed file', () => {
    for (const [relays, keys] of [
      ['', 'a'.repeat(64)], ['wss://relay.example', ''],
      ['https://relay.example', 'a'.repeat(64)],
      ['wss://relay.example', 'invalid'],
      ['wss://relay.example,', 'a'.repeat(64)],
      ['wss://relay.example\nalert(1)', 'a'.repeat(64)]
    ]) {
      const result = run(relays, keys);
      expect(result.status, result.stderr).not.toBe(0);
      expect(readFileSync(output, 'utf8')).toBe('// old build output\n');
    }
  });

  it('injects an independent trust-epoch root and inventory IDs atomically', () => {
    const service = 'a'.repeat(64);
    const root = 'b'.repeat(64);
    const id = 'c'.repeat(64);
    expect(run('wss://relay.example', service, undefined,
      { serviceID: 'deployment-a', root, inventoryIDs: id }).status).toBe(0);
    const seed = readFileSync(output, 'utf8');
    expect(seed).toContain('service_id:"deployment-a"');
    expect(seed).toContain(`operator_root_pubkey:"${root}"`);
    expect(seed).toContain(`accepted_inventory_ids:["${id}"]`);
    expect(run('wss://relay.example', service, undefined,
      { serviceID: 'deployment-a', root: service }).status).not.toBe(0);
    expect(readFileSync(output, 'utf8')).toBe(seed);
  });
});
