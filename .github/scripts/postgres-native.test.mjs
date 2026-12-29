import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, writeFileSync, existsSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { createServer } from 'node:net';
import test from 'node:test';
import { createFixtureRoot, archive, verify, cluster, environment, suite, checkRevision, checkGo } from './postgres-native.mjs';

test('only pinned native Windows and macOS archives are selected', async () => {
  for (const target of ['win32/x64', 'darwin/arm64']) {
    for (const version of ['16.16', '18.6']) {
      const { url, sha } = archive(version, target);
      assert.ok(url.startsWith('https://get.enterprisedb.com/postgresql/postgresql-' + version + '-'));
      assert.match(sha, /^[0-9a-f]{64}$/);
      await assert.rejects(verify(import.meta.filename, sha), /checksum/);
    }
  }
  assert.throws(() => archive('18.7', 'win32/x64'), /unsupported/);
  assert.throws(() => archive('18.6', 'darwin/x64'), /unsupported/);
});

test('ignore inherited database selectors, service configuration and credentials', () => {
  const env = environment({ Path: 'ok', PGDATA: 'external', PGSERVICE: 'bad', pgpassword: 'bad',
    CLOUDSTORE_TEST_DSN: 'bad', ENGRAM_DASHBOARD_BENCH_DSN: 'bad', ENGRAM_PAUSE_BENCH_DSN: 'bad',
    GITHUB_TOKEN: 'bad', GOFLAGS: '-short' });
  assert.equal(env.PATH, 'ok');
  assert.ok(!Object.values(env).includes('external') && !Object.values(env).includes('bad'));
  assert.ok(!env.GOFLAGS);
});

test('only the current Windows account receives modify access on a new fixture root', t => {
  const parent = mkdtempSync(join(tmpdir(), 'pg-root-'));
  t.after(() => rmSync(parent, { recursive: true }));
  const root = join(parent, 'new fixture');
  const calls = [];
  const run = (exe, args) => {
    assert.ok(existsSync(root));
    calls.push([exe, ...args]);
    return '"domain\\runner","S-1-5-21-123-456-789-1001"\r\n';
  };
  createFixtureRoot(root, parent, 'win32', run);
  assert.throws(() => createFixtureRoot(root, parent, 'win32', run), { code: 'EEXIST' });
  assert.deepEqual(calls, [
    [join(parent, 'System32', 'whoami.exe'), '/user', '/fo', 'csv', '/nh'],
    [join(parent, 'System32', 'icacls.exe'), root, '/grant', '*S-1-5-21-123-456-789-1001:(OI)(CI)M'],
  ]);
  assert.throws(() => createFixtureRoot(join(parent, 'missing'), parent, 'win32', () => 'unknown'), /SID/);
  createFixtureRoot(join(parent, 'unix'), undefined, 'darwin', () => assert.fail('ran Windows tool'));
});

test('a busy port rejects startup without touching the listener', async t => {
  const server = createServer(() => assert.fail('connected to existing listener'));
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => server.close());
  await assert.rejects(cluster({ port: server.address().port, run: () => assert.fail('ran PostgreSQL') },
    () => assert.fail('ran suite')), { code: 'EADDRINUSE' });
});

function fake(t, failure = '') {
  const root = mkdtempSync(join(tmpdir(), 'pg-native-'));
  t.after(() => rmSync(root, { recursive: true }));
  const calls = [];
  let data, port;
  const run = (command, args) => {
    calls.push([command, ...args]);
    if (command === 'initdb') data = args[args.indexOf('-D') + 1];
    if (command === 'pg_ctl' && args.includes('start')) {
      port = args[args.indexOf('-o') + 1].match(/-p (\d+)/)[1];
      writeFileSync(join(data, 'postmaster.pid'), ['123', failure === 'ownership' ? root : data, '1', port].join('\n'));
      if (failure === 'partial') throw Error('partial');
    }
    if (command === 'pg_ctl' && args.includes('stop')) {
      if (failure === 'cleanup') throw Error('cleanup');
      rmSync(join(data, 'postmaster.pid'));
    }
    if (command === 'psql') {
      const query = args.at(-1);
      if (query === 'SHOW data_directory') return data;
      if (query === 'SHOW server_version') return failure === 'version' ? '18.7' : '18.6';
      if (query.includes('CREATE EXTENSION') && failure === 'extension') throw Error('extension');
    }
    return '';
  };
  return { args: { root, run, role: 'engram1832', port: 0, version: '18.6' }, calls, data: () => data };
}

for (const failure of ['partial', 'ownership', 'version', 'extension', 'cleanup', 'Go exit']) {
  test('rejects ' + failure + ' and cleans up only owned clusters', async t => {
    const f = fake(t, failure);
    await assert.rejects(cluster(f.args, () => {
      if (failure === 'Go exit') throw Error(failure);
      assert.equal(failure, 'cleanup');
    }), new RegExp(failure));
    assert.equal(f.calls.filter(c => c.includes('stop')).length, failure === 'ownership' ? 0 : 1);
    assert.equal(existsSync(f.data()), ['ownership', 'cleanup'].includes(failure));
  });
}

test('lost ownership evidence prevents deleting a started cluster', async t => {
  const f = fake(t);
  await assert.rejects(cluster(f.args, () => {
    rmSync(join(f.data(), 'postmaster.pid'));
  }), /missing postmaster.pid/);
  assert.equal(f.calls.some(c => c.includes('stop')), false);
  assert.ok(existsSync(f.data()));
});

test('the native integration phase correlates DSN diagnostics with the skipped test', t => {
  const events = [];
  for (const [path, Test] of [
    ['internal/cloud/cloudstore', 'TestProjectSyncControlPersists'],
    ['internal/cloud/cloudserver', 'TestSessionAuthorityRegistrationPersistsOverHTTP'],
    ['cmd/engram', 'TestCloudRuntimeWiresManagedTokenAuthEndToEnd'],
  ]) {
    const Package = 'github.com/Gentleman-Programming/engram/v3/' + path;
    events.push({ Action: 'pass', Package, Test });
    if (path === 'internal/cloud/cloudserver') {
      events.push({ Action: 'output', Package, Test: 'TestSession', Output: 'requires disposable PostgreSQL via CLOUDSTORE_TEST_DSN' });
      events.push({ Action: 'skip', Package, Test: 'TestSession' });
    }
    events.push({ Action: 'pass', Package });
  }
  const root = mkdtempSync(join(tmpdir(), 'pg-skip-'));
  t.after(() => rmSync(root, { recursive: true }));
  assert.throws(() => suite(root, environment(process.env), false, (cmd, args, options) => {
    writeFileSync(options.stdio[1], events.map(e => JSON.stringify(e)).join('\n'));
    return { status: 0 };
  }), /database test skipped/);
});

test('hosted verification binds a full checkout SHA to the actual event', () => {
  const sha = 'a'.repeat(40);
  assert.doesNotThrow(() => checkRevision(sha, { GITHUB_ACTIONS: 'true', GITHUB_SHA: sha }));
  for (const expected of [undefined, 'b'.repeat(40), '']) {
    assert.throws(() => checkRevision(sha, { GITHUB_ACTIONS: 'true', GITHUB_SHA: expected }), /revision/);
  }
});

for (const measurements of [true, false]) {
  test('Go failure and empty evidence fail the ' + (measurements ? 'measurement' : 'integration') + ' phase', t => {
    for (const status of [0, 7]) {
      const root = mkdtempSync(join(tmpdir(), 'pg-evidence-'));
      t.after(() => rmSync(root, { recursive: true }));
      let ran = false;
      assert.throws(() => suite(root, environment(process.env), measurements, (cmd, args) => {
        ran = true;
        assert.equal(cmd, 'go');
        assert.deepEqual(args.slice(0, 6), ['test', '-json', '-count=1', '-timeout=10m', './internal/cloud/cloudstore', './internal/cloud/cloudserver']);
        if (measurements) {
          assert.equal(args[6], '-run');
          assert.ok(readFileSync(new URL('./postgres-measurements.sh', import.meta.url), 'utf8').includes(args[7]));
        } else assert.deepEqual(args.slice(6), ['./cmd/engram']);
        return { status };
      }), status ? /Go suite failed/ : /evidence failed/);
      assert.equal(ran, true);
    }
  });
}

test('native Go host, build target and repository version must agree', () => {
  const info = { GOOS: 'windows', GOARCH: 'amd64', GOHOSTOS: 'windows', GOHOSTARCH: 'amd64', GOVERSION: 'go1.2.3' };
  assert.doesNotThrow(() => checkGo(info, 'windows/amd64', '1.2.3'));
  for (const key of Object.keys(info)) {
    assert.throws(() => checkGo({ ...info, [key]: 'wrong' }, 'windows/amd64', '1.2.3'), /native Go/);
  }
});
