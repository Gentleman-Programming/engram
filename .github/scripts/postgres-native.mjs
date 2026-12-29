import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { closeSync, createReadStream, existsSync, mkdirSync, mkdtempSync, openSync, readFileSync, realpathSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { isAbsolute, join } from 'node:path';

// EDB binary archives. Pin the payload itself, not a mutable package-manager recipe.
const pins = new Map([
  ['win32/x64', {
    '16.16': ['4-windows-x64', '0e826c1a89861d42ebd2cbbb39a98a6ee500e5a4777851b28649351813a9dd96'],
    '18.6': ['3-windows-x64', '59f8ce701c63c2ed623c665a5e51b3ef6f2e37ccf837b68ffeed0742d0ae6abd'],
  }],
  ['darwin/arm64', {
    '16.16': ['2-osx', '62dc3fa615194baa4c9bbe270d7be36109be83a28282380d9f7b7927325cc829'],
    '18.6': ['3-osx', 'd7f3832446736a0aa86ef0da1492ee9138109bdd9137d9ee3d39266fd7cd500b'],
  }],
]);

export function archive(version, target = process.platform + '/' + process.arch) {
  const entry = pins.get(target)?.[version];
  if (!Array.isArray(entry)) throw Error('unsupported PostgreSQL version or target');
  const [build, sha] = entry;
  return { url: 'https://get.enterprisedb.com/postgresql/postgresql-' + version + '-' + build + '-binaries.zip', sha };
}

export async function verify(file, expected) {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(file)) hash.update(chunk);
  if (hash.digest('hex') !== expected) throw Error('PostgreSQL archive checksum mismatch');
}

export function environment(source) {
  // Keep job-owned profiles and Go caches. Exclude PG*, all DSNs and inherited test switches.
  const keep = /^(PATH|PATHEXT|SystemRoot|WINDIR|COMSPEC|ProgramFiles|ProgramData|NUMBER_OF_PROCESSORS|PROCESSOR_ARCHITECTURE|HOME|USERPROFILE|APPDATA|LOCALAPPDATA|TMP|TEMP|TMPDIR|RUNNER_TEMP|LANG|GOCACHE|GOMODCACHE|GOPATH|GOROOT|GOTOOLCHAIN)$/i;
  return Object.fromEntries(Object.entries(source).filter(([key]) => keep.test(key)).map(([key, value]) => [key.toUpperCase(), value]));
}

export function createFixtureRoot(root, systemRoot, platform = process.platform, run = execFileSync) {
  mkdirSync(root);
  if (platform !== 'win32') return;
  // initdb and pg_ctl use restricted tokens. An inherited Administrators grant is insufficient.
  const bin = join(systemRoot, 'System32');
  const user = run(join(bin, 'whoami.exe'), ['/user', '/fo', 'csv', '/nh'], { encoding: 'utf8' });
  const sid = user.trim().match(/,"(S-1-\d+(?:-\d+)+)"$/)?.[1];
  if (!sid) throw Error('missing Windows user SID');
  run(join(bin, 'icacls.exe'), [root, '/grant', '*' + sid + ':(OI)(CI)M']);
}

async function install(root, version, env) {
  const { url, sha } = archive(version);
  const prefix = join(root, version);
  mkdirSync(prefix);
  const zip = join(prefix, 'postgres.zip');
  execFileSync('curl', ['-q', '-fsS', '--proto', '=https', '--output', zip, url], { env });
  await verify(zip, sha);
  const tar = process.platform === 'win32' ? join(env.SYSTEMROOT, 'System32', 'tar.exe') : '/usr/bin/tar';
  execFileSync(tar, ['-xf', zip, '-C', prefix, 'pgsql/bin', 'pgsql/lib', 'pgsql/share'], { env });
  rmSync(zip);
  // pg_ctl starts a long-lived child. A captured pipe can remain open on Windows after pg_ctl exits.
  const run = (name, args) => execFileSync(join(prefix, 'pgsql', 'bin', name), args,
    { encoding: 'utf8', env, windowsHide: true, stdio: name === 'pg_ctl' ? 'ignore' : 'pipe' })?.trim();
  if (run('postgres', ['--version']) !== 'postgres (PostgreSQL) ' + version) throw Error('unexpected PostgreSQL version');
  console.log('Verified', url, sha);
  return run;
}

// Refuse a busy port before running even a readiness probe. Only pg_ctl may start a server.
async function freePort(port) {
  const socket = createServer();
  await new Promise((resolve, reject) => socket.once('error', reject).listen(port, '127.0.0.1', resolve));
  const selected = socket.address().port;
  await new Promise((resolve, reject) => socket.close(err => err ? reject(err) : resolve()));
  return selected;
}

export async function cluster({ root, run, version, role, port }, use) {
  port = await freePort(port);
  const data = realpathSync(mkdtempSync(join(root, 'cluster-')));
  const pidFile = join(data, 'postmaster.pid');
  const measured = version === '18.6';
  const db = measured ? role + '_measurement' : role;
  const url = 'postgres://' + role + '@127.0.0.1:' + port + '/';
  const dsn = url + db + '?sslmode=disable';
  const sql = (connection, query) => run('psql', ['-XAtw', '-v', 'ON_ERROR_STOP=1', '-d', connection, '-c', query]);
  const admin = url + 'postgres?sslmode=disable';
  const owned = () => {
    const [pid, directory, , bound] = readFileSync(pidFile, 'utf8').split(/\r?\n/);
    if (!/^[1-9]\d*$/.test(pid) || realpathSync(directory) !== data || Number(bound) !== port)
      throw Error('cluster ownership mismatch');
    return pid;
  };
  let pid;
  let started = false;
  try {
    run('initdb', ['-D', data, '-U', role, '-A', 'trust', '--locale=C', '--encoding=UTF8']);
    let options = '-h 127.0.0.1 -p ' + port + ' -c unix_socket_directories=';
    if (measured) options += ' -c shared_preload_libraries=pg_stat_statements -c compute_query_id=on';
    run('pg_ctl', ['-D', data, '-l', join(root, role + '.log'), '-w', 'start', '-o', options]);
    started = true;
    pid = owned();
    if (realpathSync(sql(admin, 'SHOW data_directory')) !== data) throw Error('unexpected data directory');
    if (sql(admin, 'SHOW server_version') !== version) throw Error('unexpected server version');
    sql(admin, 'CREATE DATABASE ' + db);
    run('pg_isready', ['-d', dsn]);
    console.log(sql(dsn, 'SELECT version()'));
    if (measured) sql(dsn, 'CREATE EXTENSION pg_stat_statements');
    await use(dsn);
  } finally {
    if (existsSync(pidFile)) {
      const current = owned();
      if (pid && current !== pid) throw Error('cluster ownership changed');
      run('pg_ctl', ['-D', data, '-w', 'stop', '-m', 'fast']);
      if (existsSync(pidFile)) throw Error('incomplete PostgreSQL cleanup');
    } else if (started) {
      throw Error('missing postmaster.pid for started cluster, retaining data directory');
    }
    rmSync(data, { recursive: true });
  }
}

export function suite(root, env, measurements, go = spawnSync) {
  const label = measurements ? 'postgres-measurements' : 'postgres-ci';
  const events = join(root, label + '.json');
  const args = ['test', '-json', '-count=1', '-timeout=10m', './internal/cloud/cloudstore', './internal/cloud/cloudserver'];
  if (measurements) args.push('-run', '^(TestDashboardReadModelPostgresCounts|TestDashboardReadModelPostgresControlsAndRecreation|TestPausePGPullSnapshotPagination|TestMutationPausePostgresQueryCount)$');
  else args.push('./cmd/engram');
  const out = openSync(events, 'wx');
  const err = openSync(join(root, label + '.stderr'), 'wx');
  let result;
  try {
    result = go('go', args, { env, stdio: ['ignore', out, err] });
  } finally {
    closeSync(out);
    closeSync(err);
  }
  if (result.error) throw result.error;
  console.log(label, 'go exit', result.status);
  if (result.status !== 0) throw Error('Go suite failed: ' + label);
  // Go emits the skip reason and the terminal event separately, often interleaved across packages.
  const dsnDiagnostics = new Set();
  for (const line of readFileSync(events, 'utf8').split('\n')) {
    if (!line.trim()) continue;
    const event = JSON.parse(line);
    const key = event.Package + '/' + event.Test;
    if (event.Action === 'output' && event.Test && event.Output?.includes('CLOUDSTORE_TEST_DSN')) {
      dsnDiagnostics.add(key);
    }
    if (event.Action === 'skip') {
      console.log('Skipped', event.Package, event.Test);
      if (dsnDiagnostics.has(key)) throw Error('database test skipped: ' + key);
    }
  }
  const check = measurements
    ? ['.github/scripts/prerequisite-coverage.mjs', 'postgres-measurements', events, String(result.status)]
    : ['.github/scripts/postgres-ci-evidence.mjs', events];
  const evidence = spawnSync(process.execPath, check, { env: environment(env), encoding: 'utf8' });
  if (evidence.error) throw evidence.error;
  if (evidence.status !== 0) throw Error('PostgreSQL evidence failed: ' + evidence.stderr);
  console.log(evidence.stdout.trim());
}

export function checkGo(info, target, minimum) {
  const { GOVERSION, GOOS, GOARCH, GOHOSTOS, GOHOSTARCH } = info;
  if (GOVERSION !== 'go' + minimum || GOOS + '/' + GOARCH !== target || GOHOSTOS + '/' + GOHOSTARCH !== target)
    throw Error('unexpected native Go toolchain');
}

export function checkRevision(sha, env) {
  if (!/^[0-9a-f]{40}$/.test(sha) || (env.GITHUB_ACTIONS === 'true' && env.GITHUB_SHA !== sha))
    throw Error('unexpected checkout revision');
}

if (typeof import.meta.main !== 'boolean') throw Error('Node 24 with import.meta.main required');
if (import.meta.main) {
  const env = environment(process.env);
  if (!isAbsolute(env.RUNNER_TEMP ?? '') || process.argv.length !== 2) throw Error('Requires job-owned RUNNER_TEMP and no arguments');
  const root = join(env.RUNNER_TEMP, 'engram-postgres');
  createFixtureRoot(root, env.SYSTEMROOT);
  const go = execFileSync('go', ['env', '-json', 'GOVERSION', 'GOOS', 'GOARCH', 'GOHOSTOS', 'GOHOSTARCH', 'GOCACHE', 'GOMODCACHE'], { env });
  const info = JSON.parse(go);
  const { GOVERSION, GOCACHE, GOMODCACHE } = info;
  const minimum = readFileSync('go.mod', 'utf8').match(/^go (\S+)/m)[1];
  const target = process.platform === 'win32' ? 'windows/amd64' : 'darwin/arm64';
  checkGo(info, target, minimum);
  if (!process.version.startsWith('v24.'))
    throw Error('unexpected Node toolchain');
  const revision = execFileSync('git', ['rev-parse', 'HEAD'], { env, encoding: 'utf8' }).trim();
  checkRevision(revision, process.env);
  console.log(revision, GOVERSION, target, process.version);
  let testPath = env.PATH;
  // Hook integration cases in cmd/engram must find Git Bash, not the Windows WSL launcher.
  if (process.platform === 'win32') {
    const git = execFileSync('git', ['--exec-path'], { env, encoding: 'utf8' }).trim();
    const bin = join(git, '..', '..', '..', 'usr', 'bin');
    if (!existsSync(join(bin, 'bash.exe'))) throw Error('Git Bash required');
    testPath = bin + ';' + env.PATH;
  }
  for (const tool of ['bash', 'jq', 'curl']) execFileSync(tool, ['--version'], { env: { ...env, PATH: testPath } });
  const profile = join(root, 'home');
  mkdirSync(profile);
  Object.assign(env, { GOCACHE, GOMODCACHE, HOME: profile, USERPROFILE: profile, APPDATA: profile, LOCALAPPDATA: profile,
    ENGRAM_DATA_DIR: join(profile, '.engram'), TEMP: profile, TMP: profile, TMPDIR: profile });
  const pg16 = await install(root, '16.16', env);
  await cluster({ root, run: pg16, version: '16.16', role: 'engram_test', port: 0 }, dsn =>
    suite(root, { ...env, PATH: testPath, CLOUDSTORE_TEST_DSN: dsn }, false));
  const pg18 = await install(root, '18.6', env);
  const common = { root, run: pg18, version: '18.6' };
  await cluster({ ...common, role: 'engram1832', port: 15432 }, dashboard =>
    cluster({ ...common, role: 'engram1831', port: 15431 }, pause =>
      suite(root, { ...env, PATH: testPath, ENGRAM_DASHBOARD_BENCH_DSN: dashboard, ENGRAM_PAUSE_BENCH_DSN: pause }, true)));
}
