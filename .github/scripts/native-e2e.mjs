import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { closeSync, mkdirSync, openSync, readFileSync, writeFileSync } from 'node:fs';
import { delimiter, dirname, isAbsolute, join } from 'node:path';

const env = process.env;
const target = process.argv[2];
const native = { 'win32/x64': 'windows/amd64', 'darwin/arm64': 'darwin/arm64' };
assert.ok(target && target === native[process.platform + '/' + process.arch], 'wrong native E2E runner');
assert.match(process.version, /^v24\./);
assert.ok(isAbsolute(env.RUNNER_TEMP), 'absolute RUNNER_TEMP required');
const root = join(env.RUNNER_TEMP, 'native-e2e');
const evidence = join(root, 'evidence');
mkdirSync(root); // Never reuse an earlier run or stale evidence.
mkdirSync(evidence);

const run = (file, ...args) => execFileSync(file, args, { encoding: 'utf8' }).trim();
const revision = run('git', 'rev-parse', 'HEAD');
assert.equal(revision, env.GITHUB_SHA);
const tools = { revision, target, node: process.version, git: run('git', '--version') };
if (process.platform === 'win32') {
  tools.powershell = run('powershell.exe', '-NoProfile', '-NonInteractive', '-Command', '$PSVersionTable.PSVersion.ToString()');
  const bash = join(run('git', '--exec-path'), '../../..', 'usr', 'bin', 'bash.exe');
  const jq = run('where.exe', '$PATH:jq.exe').split(/\r?\n/)[0];
  assert.ok(isAbsolute(bash) && isAbsolute(jq));
  tools.bash = run(bash, '--version').split(/\r?\n/)[0];
  tools.jq = run(jq, '--version');
  env.PATH = dirname(bash) + delimiter + env.PATH;
  env.CODEX_TEST_TRUSTED_BASH = bash;
  env.CODEX_TEST_TRUSTED_JQ = jq;
} else {
  tools.bash = run('/bin/bash', '--version').split('\n')[0];
}

// Resolve setup-go caches before replacing the runner profile.
Object.assign(env, { GOENV: 'off', GOFLAGS: '', GOTOOLCHAIN: 'local' });
const go = JSON.parse(run('go', 'env', '-json', 'GOOS', 'GOARCH', 'GOHOSTOS', 'GOHOSTARCH',
  'GOVERSION', 'GOPATH', 'GOCACHE', 'GOMODCACHE'));
assert.equal(go.GOOS + '/' + go.GOARCH, target);
assert.equal(go.GOHOSTOS + '/' + go.GOHOSTARCH, target);
assert.equal(go.GOVERSION, 'go' + readFileSync('go.mod', 'utf8').match(/^go (\S+)$/m)[1]);
tools.go = go.GOVERSION;
console.log(tools);
writeFileSync(join(evidence, 'tools.json'), JSON.stringify(tools, null, 2) + '\n');
for (const key of ['GOPATH', 'GOCACHE', 'GOMODCACHE']) env[key] = go[key];
for (const key of Object.keys(env)) {
  if (/^(ENGRAM_|GENTLE_)|_DSN$/i.test(key)) delete env[key];
}
for (const key of ['HOME', 'APPDATA', 'LOCALAPPDATA', 'TEMP', 'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'ENGRAM_DATA_DIR']) {
  env[key] = join(root, key);
  mkdirSync(env[key]);
}
env.USERPROFILE = env.HOME;
env.TMP = env.TMPDIR = env.TEMP;

// Stream Go JSON and diagnostics to separate files without a shell, pipe or output buffer.
const events = join(evidence, 'events.json');
const out = openSync(events, 'wx');
const err = openSync(join(evidence, 'stderr.txt'), 'wx');
let result;
try {
  result = spawnSync('go', ['test', '-json', '-count=1', '-tags', 'e2e', './internal/server/...'],
    { stdio: ['ignore', out, err] });
} finally {
  closeSync(out);
  closeSync(err);
}
writeFileSync(join(evidence, 'exit.txt'), String(result.status) + '\n');
if (result.error) throw result.error;
const coverage = spawnSync(process.execPath,
  ['.github/scripts/prerequisite-coverage.mjs', 'server-e2e', events, String(result.status)], { stdio: 'inherit' });
if (coverage.error) throw coverage.error;
process.exitCode = result.status === 0 ? (coverage.status ?? 1) : (result.status ?? 1);
