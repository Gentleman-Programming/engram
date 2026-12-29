// Behavioral coverage for Pi startup: a real fake `engram` binary is spawned as a child
// process, so these tests exercise the actual spawn/readiness/failure lifecycle instead of
// re-implementing it with stubs.
import assert from "node:assert/strict";
import { fixtureContract } from "./support/runtime-contract-fixture.mjs";
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { createServer as createHTTPServer, get } from "node:http";
import { createServer } from "node:net";
import { chmod, copyFile, mkdir, mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { delimiter, join, resolve } from "node:path";
import { test } from "node:test";
import { PLUGIN_ROOT as ROOT, RUNTIME_STUB_MARKER, createPluginSandbox, importPluginFromSandbox } from "./plugin-sandbox.mjs";

test("package advertises the implemented session-owned protocol to bundled launchers", async () => {
  const pkg = JSON.parse(await readFile(join(ROOT, "package.json"), "utf8"));
  assert.equal(pkg.engram.startupPolicy, 1);
  assert.equal(pkg.engram.sessionOwned, 1);
});

async function withOwnedFixture(options, run) {
  const dir = await mkdtemp(join(tmpdir(), "engram-owned-pi fixture-"));
  const originalNodeOptions = process.env.NODE_OPTIONS;
  const saved = Object.fromEntries(Object.entries(process.env).filter(([key]) => key.startsWith("ENGRAM_") || key.startsWith("GENTLE_")));
  for (const key of Object.keys(saved)) delete process.env[key];
  let hooks, ctx;
  try {
    process.env.ENGRAM_SERVER_MODE = options.mode ?? "session-owned";
    process.env.ENGRAM_DATA_DIR = join(dir, "store");
    Object.assign(process.env, options.env ?? {});
    const log = join(dir, "events.log");
    await writeFile(log, "");
    const bin = join(dir, "owned.cjs");
    await writeFile(bin, `#!/usr/bin/env node
const {createServer}=require('node:http');
const {appendFileSync}=require('node:fs');
const {resolve}=require('node:path');
const log=(v)=>appendFileSync(${JSON.stringify(log)},JSON.stringify(v)+'\\n');
// A Node preload sees the synthetic command in argv[1], not its own script path.
const syntheticServePath=resolve('serve');
const invocationArgs=process.argv.slice(process.argv[1]===__filename?2:1);
if (invocationArgs[0]===syntheticServePath) invocationArgs[0]='serve';
log({args:invocationArgs,tokenShape:/^[a-f0-9]{64}$/.test(process.env.ENGRAM_TOKEN||'')});
if (!invocationArgs.includes('--session-owned')) process.exit(3);
if (process.argv[1]!==__filename && invocationArgs[0]==='serve') process.once('uncaughtException',(error)=>{
 if (error?.code==='MODULE_NOT_FOUND' && error.message.includes("Cannot find module '"+syntheticServePath+"'")) return;
 throw error;
});
const server=createServer(async(req,res)=>{
 log({path:req.url,method:req.method,authorized:req.headers.authorization==='Bearer '+process.env.ENGRAM_TOKEN});
 if(req.headers.authorization!=='Bearer '+process.env.ENGRAM_TOKEN){res.writeHead(401);res.end('{}');return;}
 let body='';for await(const c of req)body+=c;
 if(req.url==='/observations'){req.socket.destroy();return;}
 res.setHeader('content-type','application/json');
 if(req.url==='/runtime-contract'){res.end(${JSON.stringify(JSON.stringify({ ...fixtureContract(), ...(options.contractIdentity ? { instance_id: options.contractIdentity } : {}) }))});return;}
 res.end(JSON.stringify(req.url.startsWith('/project/current')?{project:'owned-project'}:req.url==='/sessions'?{id:JSON.parse(body).id,status:'created'}:req.url.startsWith('/observations/save-result')?{id:1,status:'committed'}:{}));
});
server.listen(0,'127.0.0.1',()=>{
 const ready={protocol:'engram-session-owned-v1',endpoint:'http://127.0.0.1:'+server.address().port,pid:process.pid,instance_id:'0'.repeat(32)};
 ${options.bad === "unknown" ? "ready.extra=true;" : ""}
 ${options.bad === "foreign" ? "ready.endpoint='http://example.com:7437';" : ""}
 ${options.bad === "oversize" ? "ready.extra='x'.repeat(2048);" : ""}
 ${options.bad === "exit" ? "process.exit(7);" : `setTimeout(()=>process.stdout.write(JSON.stringify(ready)+'\\n'),${options.readyDelay ?? 0});`}
});
process.stdin.resume();process.stdin.on('end',()=>{log({eof:true});server.close(()=>process.exit(0));});
setTimeout(()=>process.exit(9),15000).unref();
`);
    await chmod(bin, 0o755);
    // Windows cannot directly execute a shebang .cjs file. Preload the real fake
    // child through Node without changing the production spawn arguments.
    if (options.preload ?? process.platform === "win32") {
      process.env.ENGRAM_BIN = process.execPath;
      process.env.NODE_OPTIONS = `--require "${bin.replaceAll("\\", "\\\\")}"`;
    } else {
      process.env.ENGRAM_BIN = bin;
    }
    const sandbox = await createPluginSandbox(dir);
    const register = await importPluginFromSandbox(sandbox);
    const tools = new Map(); hooks = new Map();
    register({ registerTool: tool => tools.set(tool.name, tool), on: (name, fn) => hooks.set(name, fn) });
    const warnings = [], statuses = [];
    ctx = { cwd: dir, hasUI: true, sessionManager: {getSessionId:()=>"owned-session"}, ui:{notify:(m)=>warnings.push(m),setStatus:(_k,v)=>statuses.push(v)} };
    await run({hooks,ctx,tools,warnings,statuses,log,events:async()=> (await readFile(log,"utf8")).trim().split('\n').filter(Boolean).map(v=>JSON.parse(v))});
  } finally {
    if (hooks && ctx) await hooks.get("session_shutdown")?.({reason:"reload"},ctx);
    for (const key of Object.keys(process.env)) if (key.startsWith("ENGRAM_") || key.startsWith("GENTLE_")) delete process.env[key];
    Object.assign(process.env,saved);
    if (originalNodeOptions === undefined) delete process.env.NODE_OPTIONS;
    else process.env.NODE_OPTIONS = originalNodeOptions;
    await rm(dir,{recursive:true,force:true});
  }
}

test("owned preload launches a real child with actual argv and restores Node options", async () => {
  const originalNodeOptions = process.env.NODE_OPTIONS;
  process.env.NODE_OPTIONS = "--no-warnings";
  try {
    await withOwnedFixture({ preload: true }, async ({ hooks, ctx, events, statuses }) => {
      assert.equal(process.env.ENGRAM_BIN, process.execPath);
      assert.equal(process.env.NODE_OPTIONS,
        `--require "${join(ctx.cwd, "owned.cjs").replaceAll("\\", "\\\\")}"`);
      await hooks.get("session_start")({}, ctx);
      assert.ok(statuses.some(value => value?.includes("ready")));
      const records = await events();
      assert.deepEqual(records[0].args, ["serve", "--session-owned"]);
      assert.equal(records[0].tokenShape, true);
      await hooks.get("session_shutdown")({ reason: "reload" }, ctx);
      assert.ok((await events()).some(record => record.eof));
    });
    assert.equal(process.env.NODE_OPTIONS, "--no-warnings");
  } finally {
    if (originalNodeOptions === undefined) delete process.env.NODE_OPTIONS;
    else process.env.NODE_OPTIONS = originalNodeOptions;
  }
});

test("owned preload restores Node options after a fixture callback rejects", async () => {
  const originalNodeOptions = process.env.NODE_OPTIONS;
  process.env.NODE_OPTIONS = "--no-warnings";
  try {
    await assert.rejects(withOwnedFixture({ preload: true }, async () => {
      throw new Error("fixture callback rejected");
    }), { message: "fixture callback rejected" });
    assert.equal(process.env.NODE_OPTIONS, "--no-warnings");
  } finally {
    if (originalNodeOptions === undefined) delete process.env.NODE_OPTIONS;
    else process.env.NODE_OPTIONS = originalNodeOptions;
  }
});

test("owned child authenticates every path and reload closes transport without ending conversation", async()=> {
 await withOwnedFixture({},async({hooks,ctx,tools,events,statuses})=>{
  await hooks.get('session_start')({},ctx);
  await tools.get('mem_save').execute('owned-save', {title:'Test',content:'Test observation',project:'owned-project'},undefined,undefined,ctx);
  assert.ok(statuses.some(v=>v?.includes('ready')));
  const before=await events();
  assert.deepEqual(before[0].args,['serve','--session-owned']);
  assert.equal(before[0].tokenShape,true);
  assert.ok(before.some(e=>e.path?.startsWith('/observations/save-result')));
  assert.ok(before.filter(e=>e.path).every(e=>e.authorized));
  assert.equal(tools.size,23);
  const contractIndex = before.findIndex(e=>e.path==='/runtime-contract');
  assert.ok(contractIndex >= 0, 'owned startup must request runtime qualification');
  assert.ok(before.findIndex(e=>e.method==='POST') > contractIndex);
  await hooks.get('session_shutdown')({reason:'reload'},ctx);
  const after=await events();assert.ok(after.some(e=>e.eof));assert.ok(!after.some(e=>e.path?.endsWith('/end')));
 });
});

test("owned rejects authenticated metadata with a different private instance", async () => {
  await withOwnedFixture({ contractIdentity: "f".repeat(32) }, async ({ hooks, ctx, tools, events, statuses }) => {
    await hooks.get("session_start")({}, ctx);
    const result = await tools.get("mem_save").execute("foreign-contract", { title: "Blocked", content: "Must not persist" }, undefined, undefined, ctx);
    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /contract identity does not match/);
    assert.equal(statuses.some(value => value?.includes("ready")), false);
    const records = await events();
    assert.ok(records.some(record => record.path === "/runtime-contract" && record.authorized));
    assert.equal(records.some(record => record.method === "POST"), false);
  });
});

test("owned resources close even with missing session identity and preserve other hosted roots",async()=>{
 await withOwnedFixture({},async({hooks,ctx,events})=>{
  const second={...ctx,sessionManager:{getSessionId:()=>undefined}};
  await hooks.get('session_start')({},ctx);await hooks.get('session_start')({},second);
  await hooks.get('session_shutdown')({reason:'reload'},ctx);
  assert.ok(!(await events()).some(e=>e.eof));
  await hooks.get('session_shutdown')({},second);
  assert.ok((await events()).some(e=>e.eof));
 });
});

test("owned startup and cleanup never probe or terminate an existing shared fixture", async () => {
  let requests = 0;
  const shared = createHTTPServer((_request, response) => {
    requests += 1;
    response.end('{}');
  });
  await new Promise(resolve => shared.listen(0, '127.0.0.1', resolve));
  try {
    await withOwnedFixture({}, async ({ hooks, ctx }) => {
      await hooks.get('session_start')({}, ctx);
      await hooks.get('session_shutdown')({ reason: 'reload' }, ctx);
      assert.equal(requests, 0);
      const response = await fetch(`http://127.0.0.1:${shared.address().port}/health`);
      assert.equal(response.status, 200);
      assert.equal(requests, 1);
    });
  } finally {
    await new Promise(resolve => shared.close(resolve));
  }
});

test("owned reload cancels pending startup and leaves no child transport", async () => {
  await withOwnedFixture({ readyDelay: 500 }, async ({ hooks, ctx, events }) => {
    const startup = hooks.get("session_start")({}, ctx);
    const deadline = Date.now() + 2000;
    while ((await events()).length === 0 && Date.now() < deadline) {
      await new Promise(resolve => setTimeout(resolve, 10));
    }
    await hooks.get("session_shutdown")({ reason: "reload" }, ctx);
    await startup;
    const records = await events();
    assert.ok(records.some(record => record.eof));
    assert.ok(!records.some(record => record.path));
  });
});

for(const bad of ['unknown','foreign','oversize','exit']) test(`owned rejects ${bad} readiness and closes exact child`,async()=>{
 await withOwnedFixture({bad},async({hooks,ctx,statuses,events})=>{
  await hooks.get('session_start')({},ctx);
  assert.ok(!statuses.some(v=>v?.includes('ready')));
  const records = await events();
  assert.deepEqual(records[0].args, ['serve', '--session-owned']);
  assert.ok(!records.some(e=>e.path));
 });
});

for(const env of [{ENGRAM_URL:'http://127.0.0.1:7437'},{ENGRAM_PORT:'7437'},{ENGRAM_SOCKET:''}]) test(`owned rejects transport conflict ${Object.keys(env)[0]} before spawn`,async()=>{
 await withOwnedFixture({env},async({hooks,ctx,events})=>{
  await hooks.get('session_start')({},ctx);assert.deepEqual(await events(),[]);
 });
});
for(const mode of ['', 'shared','SESSION-OWNED']) test(`explicit malformed owned mode ${JSON.stringify(mode)} fails closed`,async()=>{
 await withOwnedFixture({mode},async({hooks,ctx,events})=>{
  await hooks.get('session_start')({},ctx);assert.deepEqual(await events(),[]);
 });
});

function freePort() {
  return new Promise((resolve, reject) => {
    const probe = createServer();
    probe.once("error", reject);
    probe.listen(0, "127.0.0.1", () => {
      const { port } = probe.address();
      probe.close(() => resolve(port));
    });
  });
}

// A fake Engram CLI that logs every invocation. Its shared server either dies before
// readiness or answers /health after `readyAfterMs`; `daemon` models `run -d` support.
// `instanceId: "fail"` models a pre-rc.11 binary whose `instance-id` command exits 1, and
// `cliVersion` gives the `version` probe something to report.
async function writeFakeEngramBin(dir, { spawnLog, port, readyAfterMs, exitCode, instanceId = "ok", cliVersion, daemon = false }) {
  const binPath = join(dir, "fake-engram.cjs");
  const instanceIdHandler = instanceId === "fail"
    ? `if (command === "instance-id" || command === resolve("instance-id")) { process.stderr.write("Error: unknown command \\"instance-id\\" for \\"engram\\"\\n"); process.exit(1); }`
    : `if (command === "instance-id" || command === resolve("instance-id")) { process.stdout.write("00000000000000000000000000000000\\n"); process.exit(0); }`;
  const versionHandler = cliVersion === undefined
    ? ""
    : `if (command === "version" || command === resolve("version")) { process.stdout.write(${JSON.stringify(cliVersion)} + "\\n"); process.exit(0); }`;
  const script = `#!/usr/bin/env node
const { spawn } = require("node:child_process");
const { appendFileSync } = require("node:fs");
const { createServer } = require("node:http");
const { resolve } = require("node:path");

// A preloaded fake sees the synthetic command in argv[1], not its own script path.
const invocationArgs = process.argv.slice(process.argv[1] === __filename ? 2 : 1);
const syntheticCommand = ["instance-id", "version", "run", "serve", "sync"]
  .find((name) => invocationArgs[0] === resolve(name));
if (syntheticCommand) invocationArgs[0] = syntheticCommand;
appendFileSync(${JSON.stringify(spawnLog)}, "invoke=" + JSON.stringify(invocationArgs) + "\\n");
const syntheticServePath = resolve("serve");
const command = invocationArgs[0]; const isSyntheticServe = command === "serve" || command === syntheticServePath; ${instanceIdHandler} ${versionHandler}
if (command === "run" && invocationArgs[1] === "-d") {
  if (!${daemon}) process.exit(1);
  const child = spawn(process.execPath, [__filename, "serve"], {
    detached: true, stdio: "ignore", env: { ...process.env, NODE_OPTIONS: "", ENGRAM_FAKE_DAEMON_CHILD: "1" },
  });
  child.unref();
  setTimeout(() => process.exit(0), ${readyAfterMs} + 100);
}
if (process.argv.includes("sync") || process.argv.includes("--import")) { appendFileSync(${JSON.stringify(spawnLog)}, "sync --import\\n"); process.exit(0); }
const isServe = process.argv[2] === "serve" || isSyntheticServe;
if (isServe) {
  appendFileSync(${JSON.stringify(spawnLog)}, process.env.ENGRAM_FAKE_DAEMON_CHILD === "1" ? "daemon-server\\n" : "serve\\n");
  appendFileSync(${JSON.stringify(spawnLog)}, "autosync=" + (process.env.ENGRAM_CLOUD_AUTOSYNC ?? "<unset>") + "\\n");
  ${exitCode === undefined
      ? `const server = createServer(async (req, res) => {
  if (req.url === "/runtime-contract") { res.end(${JSON.stringify(JSON.stringify(fixtureContract()))}); return; }
  if (req.url === "/sessions") {
    let body = "";
    for await (const chunk of req) body += chunk;
    res.writeHead(201, { "content-type": "application/json" });
    res.end(JSON.stringify({ id: JSON.parse(body).id, status: "created" }));
    return;
  }
  if (req.url.startsWith("/project/current")) {
    res.writeHead(200, { "content-type": "application/json" });
    res.end(JSON.stringify({ project: "fake-project" }));
    return;
  }
  res.writeHead(200, { "content-type": "application/json" });
  res.end(JSON.stringify({ instance_id: "00000000000000000000000000000000" }));
});
// The port was picked by a probe socket that has since closed, so another process can win it
// in between. Retry the bind for a bounded window instead of dying on a lost race.
let bindAttempts = 0;
function listen() {
  server.listen(${port}, "127.0.0.1");
}
server.on("error", (error) => {
  if (error.code !== "EADDRINUSE" || bindAttempts >= 40) throw error;
  bindAttempts += 1;
  setTimeout(listen, 25);
});
setTimeout(() => {
  listen();
  // Never outlive the test run, even if the parent forgets this detached child.
  setTimeout(() => { server.close(); process.exit(0); }, 5000);
}, ${readyAfterMs});`
      : `process.exit(${exitCode});`}
  if (isSyntheticServe) process.once("uncaughtException", (error) => {
    if (error?.code === "MODULE_NOT_FOUND" && error.message.includes("Cannot find module '" + syntheticServePath + "'")) return;
    throw error;
  });
}
`;
  await writeFile(binPath, script, "utf8");
  await chmod(binPath, 0o755);
  return process.platform === "win32"
    ? { engramBin: process.execPath, nodeOptions: `--require "${binPath.replaceAll("\\", "\\\\")}"` }
    : { engramBin: binPath };
}

// Never build implicitly: phase B supplies a separately built stdlib fixture.
const pathBinary = process.env.ENGRAM_PI_TEST_PATH_BINARY;
for (const mismatch of [false, true]) {
  test(`public PATH runtime negotiation (mismatch=${mismatch})`, {
    skip: pathBinary === undefined ? "requires ENGRAM_PI_TEST_PATH_BINARY (prebuilt synthetic fixture)" : false,
  }, async () => {
    assert.ok(pathBinary?.trim(), "configured PATH fixture binary must not be blank");
    const sourceBinary = resolve(pathBinary);
    const dir = await mkdtemp(join(tmpdir(), "engram-pi-path-"));
    const saved = { ...process.env };
    let plugin, port;
    const stop = async () => {
      if (!port) return;
      try { await fetch(`http://127.0.0.1:${port}/fixture-stop`, { signal: AbortSignal.timeout(500) }); } catch { /* Not started/already stopped. */ }
      const deadline = Date.now() + 2000;
      while (Date.now() < deadline) {
        try { await fetch(`http://127.0.0.1:${port}/health`, { signal: AbortSignal.timeout(200) }); }
        catch { return; }
        await new Promise(resolve => setTimeout(resolve, 25));
      }
      assert.fail("synthetic PATH fixture did not stop");
    };
    try {
      for (const key of Object.keys(process.env)) if (key.startsWith("ENGRAM_") || key.startsWith("GENTLE_")) delete process.env[key];
      delete process.env.NODE_OPTIONS;
      const binary = join(dir, process.platform === "win32" ? "engram.exe" : "engram");
      await copyFile(sourceBinary, binary);
      await chmod(binary, 0o755);
      process.env.PATH = `${dir}${delimiter}${saved.PATH ?? ""}`;
      port = await freePort();
      process.env.ENGRAM_DATA_DIR = join(dir, "store");
      process.env.ENGRAM_PATH_TEST_LOG = join(dir, "events.jsonl");
      process.env.ENGRAM_PATH_TEST_CONTRACT = join(dir, "contract.json");
      await writeFile(process.env.ENGRAM_PATH_TEST_CONTRACT, JSON.stringify({ ...fixtureContract(), ...(mismatch ? { digest: "0".repeat(64) } : {}) }));
      plugin = await loadPlugin({ port, cwd: dir, sandbox: await createPluginSandbox(dir) });
      assert.equal(process.env.ENGRAM_BIN, undefined, "actual PATH lookup, not an explicit binary");
      assert.equal(process.env.ENGRAM_URL, undefined);
      assert.equal(plugin.tools.size, 23);
      await plugin.hooks.get("session_start")({}, plugin.ctx);
      const result = await plugin.tools.get("mem_save").execute("path-save", { title: "PATH", content: "Synthetic transport", project: "path-project" }, undefined, undefined, plugin.ctx);
      const records = () => readFile(process.env.ENGRAM_PATH_TEST_LOG, "utf8").then(text => text.trim().split("\n").map(JSON.parse));
      const initial = await records();
      // The synthetic PATH binary has no daemon lifecycle: `run -d` is probed
      // first and startup falls back to the legacy `serve`.
      assert.deepEqual(initial.filter(record => record.args).map(record => record.args), [["instance-id"], ["run", "-d"], ["serve"]]);
      assert.ok(initial.some(record => record.path === "/runtime-contract"));
      if (mismatch) {
        assert.equal(result.isError, true);
        assert.match(result.content[0].text, /runtime contract.*Upgrade/);
        assert.equal(initial.some(record => record.method === "POST"), false);
        assert.equal(plugin.statusCalls.some(([, value]) => value.includes("ready")), false);
      } else {
        assert.notEqual(result.isError, true, JSON.stringify(result));
        assert.ok(plugin.statusCalls.some(([, value]) => value.includes("path-project · ready")));
        assert.ok(initial.findIndex(record => record.method === "POST") > initial.findIndex(record => record.path === "/runtime-contract"));
        assert.ok(initial.some(record => record.path === "/observations" && record.method === "POST"));
        await stop();
        const call = id => plugin.tools.get("mem_context").execute(id, {}, undefined, undefined, plugin.ctx);
        for (const recovered of await Promise.all([call("recovery-a"), call("recovery-b")])) assert.notEqual(recovered.isError, true, JSON.stringify(recovered));
        const after = await records();
        assert.equal(after.filter(record => record.args?.[0] === "serve").length, 2, "concurrent refused probes authorize one restart");
        const restart = after.findLastIndex(record => record.args?.[0] === "serve");
        const recoveredRecords = after.slice(restart);
        const contractIndex = recoveredRecords.findIndex(record => record.path === "/runtime-contract");
        assert.ok(contractIndex >= 0, "recovery must request runtime qualification");
        assert.ok(recoveredRecords.findIndex(record => record.path === "/context") > contractIndex);
      }
    } finally {
      try { if (plugin) await plugin.hooks.get("session_shutdown")?.({ reason: "reload" }, plugin.ctx); await stop(); }
      finally {
        for (const key of Object.keys(process.env)) if (!(key in saved)) delete process.env[key];
        Object.assign(process.env, saved);
        await rm(dir, { recursive: true, force: true });
      }
    }
  });
}

test("fake CLI logs logical argv for direct and preload launches", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "engram-pi-cli argv fixture-"));
  try {
    const spawnLog = join(dir, "spawns.log");
    await writeFakeEngramBin(dir, {
      spawnLog, port: 0, readyAfterMs: 0, cliVersion: "2.0.0-fixture",
    });
    const scriptPath = join(dir, "fake-engram.cjs");
    for (const mode of ["direct", "preload"]) {
      await t.test(mode, async () => {
        for (const { args, stdout, extraLog = "" } of [
          { args: ["instance-id"], stdout: "00000000000000000000000000000000\n" },
          { args: ["version"], stdout: "2.0.0-fixture\n" },
          { args: ["sync", "--import"], stdout: "", extraLog: "sync --import\n" },
        ]) {
          await writeFile(spawnLog, "", "utf8");
          const child = spawnSync(process.execPath, mode === "direct" ? [scriptPath, ...args] : args, {
            cwd: dir,
            env: {
              ...process.env,
              NODE_OPTIONS: mode === "preload" ? `--require "${scriptPath.replaceAll("\\", "\\\\")}"` : "",
            },
            encoding: "utf8",
            timeout: 5000,
          });
          assert.equal(child.error, undefined, `${mode}: ${args.join(" ")}`);
          assert.equal(child.status, 0, child.stderr);
          assert.equal(child.signal, null);
          assert.equal(child.stdout, stdout);
          assert.equal(child.stderr, "");
          assert.equal(await readFile(spawnLog, "utf8"),
            `invoke=${JSON.stringify(args)}\n${extraLog}`);
        }
      });
    }
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});

async function loadPlugin({ engramBin, port, cwd, sandbox, explicitUrl }) {
  if (explicitUrl) process.env.ENGRAM_URL = `http://127.0.0.1:${port}`;
  else delete process.env.ENGRAM_URL;
  if (engramBin === undefined) delete process.env.ENGRAM_BIN;
  else process.env.ENGRAM_BIN = engramBin;
  process.env.ENGRAM_PORT = String(port);

  const registerEngram = await importPluginFromSandbox(sandbox);

  const tools = new Map();
  const hooks = new Map();
  registerEngram({
    registerTool(tool) {
      tools.set(tool.name, tool);
    },
    on(name, handler) {
      hooks.set(name, handler);
    },
  });

  const statusCalls = [];
  const warnings = [];
  const ctx = {
    hasUI: true,
    cwd,
    sessionManager: { getSessionId: () => "session-startup" },
    ui: { setStatus: (key, text) => statusCalls.push([key, text]), notify: (message, severity) => warnings.push([message, severity]) },
  };
  return { tools, hooks, ctx, statusCalls, warnings };
}

async function withFixture(options, run) {
  const dir = await mkdtemp(join(tmpdir(), "engram-pi-startup fixture-"));
  const originalBin = process.env.ENGRAM_BIN;
  const originalPort = process.env.ENGRAM_PORT;
  const originalUrl = process.env.ENGRAM_URL;
  const originalNodeOptions = process.env.NODE_OPTIONS;
  const originalPolicy = process.env.ENGRAM_STARTUP_POLICY;
  const originalNotice = process.env.ENGRAM_STARTUP_NOTICE;
  const originalDataDir = process.env.ENGRAM_DATA_DIR;
  const originalChild = process.env.GENTLE_PI_AGENTS_CHILD;
  let readyServer;
  try {
    delete process.env.GENTLE_PI_AGENTS_CHILD;
    if (options.policy === undefined) delete process.env.ENGRAM_STARTUP_POLICY;
    else process.env.ENGRAM_STARTUP_POLICY = options.policy;
    if (options.notice === undefined) delete process.env.ENGRAM_STARTUP_NOTICE;
    else process.env.ENGRAM_STARTUP_NOTICE = options.notice;
    process.env.ENGRAM_DATA_DIR = join(dir, "store");
    await mkdir(process.env.ENGRAM_DATA_DIR);
    const spawnLog = join(dir, "spawns.log");
    await writeFile(spawnLog, "", "utf8");
    const port = await freePort();
    readyServer = options.readyServer && createHTTPServer(async (request, response) => {
      options.requests?.push({ method: request.method, url: request.url });
      if (request.url === "/health" && options.nextHealth) {
        const [status, body] = options.nextHealth();
        response.writeHead(status, { "content-type": "application/json" });
        response.end(JSON.stringify(body));
        return;
      }
      if (request.url === "/runtime-contract") { response.end(JSON.stringify(fixtureContract())); return; }
      if (request.url === "/sessions") {
        let body = "";
        for await (const chunk of request) body += chunk;
        response.writeHead(201, { "content-type": "application/json" });
        response.end(JSON.stringify({ id: JSON.parse(body).id, status: "created" }));
        return;
      }
      response.writeHead(request.url === "/health" ? (options.healthStatus ?? 200) : 200, { "content-type": "application/json" });
      response.end(JSON.stringify(request.url.startsWith("/project/current") ? { project: "fake-project" } : (options.healthBody ?? { instance_id: "00000000000000000000000000000000" })));
    });
    if (readyServer) await new Promise((resolve, reject) => {
      readyServer.once("error", reject);
      readyServer.listen(port, "127.0.0.1", () => {
        readyServer.off("error", reject);
        resolve();
      });
    });
    const fakeEngram = options.missingBin
      ? { engramBin: join(dir, "engram-does-not-exist") }
      : await writeFakeEngramBin(dir, { spawnLog, port, readyAfterMs: options.readyAfterMs ?? 0, exitCode: options.exitCode, instanceId: options.instanceId, cliVersion: options.cliVersion, daemon: options.daemon });
    if (fakeEngram.nodeOptions) {
      process.env.NODE_OPTIONS = [originalNodeOptions, fakeEngram.nodeOptions].filter(Boolean).join(" ");
    }
    const sandbox = await createPluginSandbox(dir);
    const plugin = await loadPlugin({ engramBin: fakeEngram.engramBin, port, cwd: dir, sandbox, explicitUrl: options.explicitUrl });
    await run({ ...plugin, spawnLog, dir, port, stopServer: () => new Promise((resolve) => readyServer.close(resolve)) });
  } finally {
    if (originalChild === undefined) delete process.env.GENTLE_PI_AGENTS_CHILD; else process.env.GENTLE_PI_AGENTS_CHILD = originalChild;
    if (originalPolicy === undefined) delete process.env.ENGRAM_STARTUP_POLICY; else process.env.ENGRAM_STARTUP_POLICY = originalPolicy;
    if (originalNotice === undefined) delete process.env.ENGRAM_STARTUP_NOTICE; else process.env.ENGRAM_STARTUP_NOTICE = originalNotice;
    if (originalDataDir === undefined) delete process.env.ENGRAM_DATA_DIR; else process.env.ENGRAM_DATA_DIR = originalDataDir;
    if (originalBin === undefined) delete process.env.ENGRAM_BIN; else process.env.ENGRAM_BIN = originalBin;
    if (originalPort === undefined) delete process.env.ENGRAM_PORT; else process.env.ENGRAM_PORT = originalPort;
    if (originalUrl === undefined) delete process.env.ENGRAM_URL; else process.env.ENGRAM_URL = originalUrl;
    if (originalNodeOptions === undefined) delete process.env.NODE_OPTIONS; else process.env.NODE_OPTIONS = originalNodeOptions;
    if (readyServer?.listening) await new Promise((resolve) => readyServer.close(resolve));
    await rm(dir, { recursive: true, force: true });
  }
}

for (const policy of ["disabled", "invalid", "", " ", "ALLOW"]) {
  for (const explicitUrl of [false, true]) {
    test(`startup policy ${JSON.stringify(policy)} blocks all memory effects (explicit URL=${explicitUrl})`, async () => {
      const requests = [];
      const notice = 'Fixture recovery notice; $(touch must-not-execute)';
      await withFixture({ policy, notice, explicitUrl, readyServer: true, requests }, async ({ hooks, tools, ctx, dir, spawnLog, warnings, statusCalls }) => {
        const store = join(dir, "store");
        const names = ["engram.db", "engram.db-wal", "engram.db-shm", ".instance-id"];
        const bytes = names.map((name) => Buffer.from(`fixture bytes: ${name}\u0000`));
        await Promise.all(names.map((name, index) => writeFile(join(store, name), bytes[index])));
        assert.equal(tools.size, 0, "disabled memory exposes no normal tools");
        assert.deepEqual([...hooks.keys()], ["session_start"], "only the warning/status hook is permitted");
        const event = { systemPrompt: "base", prompt: "A sufficiently long user prompt", systemPromptOptions: { appendSystemPrompt: "existing" } };
        for (const reason of ["fresh", "reload"]) {
          await hooks.get("session_start")({ reason }, ctx);
          for (const [name, payload] of [
            ["input", { source: "interactive" }], ["message_start", { message: { role: "user" } }],
            ["before_agent_start", event], ["tool_execution_end", { toolName: "Read", result: "x".repeat(100) }],
            ["session_compact", { compactionEntry: { summary: "fixture summary" } }],
            ["session_shutdown", { reason: reason === "reload" ? "reload" : "quit" }],
          ]) assert.equal(await hooks.get(name)?.(payload, ctx), undefined);
        }
        assert.deepEqual(event, { systemPrompt: "base", prompt: "A sufficiently long user prompt", systemPromptOptions: { appendSystemPrompt: "existing" } });
        assert.ok(warnings.length > 0);
        for (const [message, severity] of warnings) {
          assert.equal(severity, "warning");
          assert.match(message, /memory.*disabled/i);
          for (const step of ["back", "update", "restart", "recheck"]) assert.match(message, new RegExp(step, "i"));
          assert.ok(message.includes(notice), "notice is display-only text");
        }
        assert.ok(statusCalls.every(([key, text]) => key === "engram" && /disabled/.test(text)));
        await new Promise((resolve) => setTimeout(resolve, 1100));
        assert.equal(await readFile(spawnLog, "utf8"), "", "no identity, version, serve or other binary invocation");
        assert.deepEqual(requests, [], "no HTTP, retries or shutdown writes");
        assert.deepEqual((await readdir(store)).sort(), [...names].sort(), "no new locks or identity files");
        for (const [index, name] of names.entries()) assert.deepEqual(await readFile(join(store, name)), bytes[index]);
        assert.equal(existsSync(join(dir, "must-not-execute")), false);
      });
    });
  }
}

for (const policy of [undefined, "allow"]) {
  test(`startup policy ${policy ?? "absent"} preserves normal memory`, async () => {
    const requests = [];
    await withFixture({ policy, readyServer: true, requests }, async ({ hooks, tools, ctx, spawnLog }) => {
      assert.ok(tools.has("mem_save"));
      await hooks.get("session_start")({}, ctx);
      const result = await hooks.get("before_agent_start")({ systemPrompt: "base", prompt: "A normal user prompt" }, ctx);
      assert.match(result.systemPrompt, /Engram Persistent Memory/);
      await hooks.get("session_shutdown")({ reason: "quit" }, ctx);
      assert.equal(await readFile(spawnLog, "utf8"), 'invoke=["instance-id"]\n');
      for (const path of ["/sessions", "/prompts", "/sessions/session-startup/end"]) assert.ok(requests.some(({ url }) => url === path), path);
    });
  });
}

for (const replacement of ["retry", "recovery"]) {
  test(`satellite transport validates replacement capability on ${replacement}`, async () => {
    await withFixture({ readyServer: true }, async ({ hooks, tools, ctx }) => {
      await hooks.get("session_start")({}, ctx);
      const originalFetch = globalThis.fetch;
      let attempts = 0;
      let unsafePosts = 0;
      let recoveryProbes = 0;
      globalThis.fetch = async (url, init = {}) => {
        const path = new URL(url).pathname;
        if (path === "/health") {
          if (attempts >= 2) recoveryProbes++;
          return new Response(JSON.stringify({ instance_id: "00000000000000000000000000000000",
            capabilities: { isolated_session_registration: attempts < (replacement === "retry" ? 1 : 2) } }));
        }
        if (path === "/sessions") {
          attempts++;
          if (replacement === "retry" ? attempts === 1 : attempts <= 2) {
            throw Object.assign(new Error("connection refused"), { code: "ECONNREFUSED" });
          }
          unsafePosts++;
          return new Response(JSON.stringify({ id: JSON.parse(init.body).id, status: "created" }), { status: 201 });
        }
        if (path === "/observations") return new Response('{"id":1}', { status: 201 });
        return originalFetch(url, init);
      };
      try {
        const result = await tools.get("mem_save").execute("replacement", { title: "t", content: "c", project: "foreign-project" }, undefined, undefined, ctx);
        assert.equal(result.isError, true, JSON.stringify(result));
        assert.match(result.content[0].text, /upgrade[\s\S]*isolated_session_registration/i);
        assert.equal(unsafePosts, 0, "replacement must never receive satellite POST");
        if (replacement === "recovery") assert.ok(recoveryProbes > 0, "fixture must exercise the recovery probe");
      } finally { globalThis.fetch = originalFetch; }
    });
  });
}

for (const staysOffline of [false, true]) {
  test(`capable satellite recovery is bounded (offline=${staysOffline})`, async () => {
    await withFixture({ readyServer: true }, async ({ hooks, tools, ctx }) => {
      await hooks.get("session_start")({}, ctx);
      const originalFetch = globalThis.fetch;
      let posts = 0;
      let writes = 0;
      globalThis.fetch = async (url, init = {}) => {
        const path = new URL(url).pathname;
        if (path === "/health") return new Response(JSON.stringify({ instance_id: "00000000000000000000000000000000", capabilities: { isolated_session_registration: true } }));
        if (path === "/sessions") {
          posts++;
          if (staysOffline || posts <= 2) throw Object.assign(new Error("connection refused"), { code: "ECONNREFUSED" });
          return new Response(JSON.stringify({ id: JSON.parse(init.body).id, status: "created" }), { status: 201 });
        }
        if (path === "/observations") { writes++; return new Response('{"id":1}', { status: 201 }); }
        return originalFetch(url, init);
      };
      try {
        const result = await tools.get("mem_save").execute("recovery", { title: "t", content: "c", project: "foreign-project" }, undefined, undefined, ctx);
        assert.equal(result.isError, staysOffline ? true : undefined, JSON.stringify(result));
        assert.equal(posts, staysOffline ? 4 : 3, "only one bounded recovery replay");
        assert.equal(writes, staysOffline ? 0 : 1);
      } finally { globalThis.fetch = originalFetch; }
    });
  });
}

test("manifest presence never triggers import while startup still detects the project", async () => {
  for (const manifestPresent of [true, false]) {
    await withFixture({ readyServer: true }, async ({ hooks, ctx, dir, spawnLog, statusCalls }) => {
      if (manifestPresent) {
        await mkdir(join(dir, ".engram"));
        await writeFile(join(dir, ".engram", "manifest.json"), "{}", "utf8");
      }
      await hooks.get("session_start")({}, ctx);
      assert.deepEqual(statusCalls, [["engram", "🧠 fake-project · ready"]]);
      await new Promise((resolve) => setTimeout(resolve, 200));
      assert.deepEqual((await readFile(spawnLog, "utf8")).trim().split("\n"), ['invoke=["instance-id"]'],
        `startup with manifestPresent=${manifestPresent} must only resolve identity, not import`);
    });
  }
});

async function countSpawns(spawnLog) {
  const log = await readFile(spawnLog, "utf8");
  return log.split("\n").filter((line) => line === "serve").length;
}

test("reload shutdown preserves the live session for its same-ID successor", async () => {
  const requests = [];
  await withFixture({ readyServer: true, requests }, async ({ hooks, ctx }) => {
    await hooks.get("session_start")({}, ctx);
    await hooks.get("before_agent_start")({ systemPrompt: "", prompt: "A prompt long enough to register" }, ctx);
    await hooks.get("session_shutdown")({ reason: "reload" }, ctx);
    await hooks.get("session_start")({ reason: "reload" }, ctx);
    await hooks.get("before_agent_start")({ systemPrompt: "", prompt: "A second prompt long enough to register" }, ctx);
    assert.equal(requests.filter(({ url }) => url === "/sessions/session-startup/end").length, 0);
    await hooks.get("session_shutdown")({ reason: "quit" }, ctx);
    assert.equal(requests.filter(({ url }) => url === "/sessions/session-startup/end").length, 1);
  });
});

test("reload shutdown does not try terminal delivery after a registered session goes offline", async () => {
  const requests = [];
  await withFixture({ readyServer: true, exitCode: 1, requests }, async ({ hooks, ctx, stopServer }) => {
    await hooks.get("session_start")({}, ctx);
    await hooks.get("before_agent_start")({ systemPrompt: "", prompt: "A prompt long enough to register" }, ctx);
    assert.equal(requests.filter(({ method, url }) => method === "POST" && url === "/sessions").length, 1,
      "the session must be registered before the server goes offline");
    await stopServer();

    const originalFetch = globalThis.fetch;
    const attemptedEnds = [];
    globalThis.fetch = (input, init) => {
      if (String(input).endsWith("/sessions/session-startup/end")) attemptedEnds.push(init);
      return originalFetch(input, init);
    };
    try {
      await assert.doesNotReject(hooks.get("session_shutdown")({ reason: "reload" }, ctx));
      assert.equal(attemptedEnds.length, 0);
      await assert.doesNotReject(hooks.get("session_start")({ reason: "reload" }, ctx));
    } finally {
      globalThis.fetch = originalFetch;
    }
  });
});

test("an initially healthy Engram provider publishes ready status", async () => {
  await withFixture({ readyServer: true }, async ({ hooks, ctx, statusCalls }) => {
    await hooks.get("session_start")({}, ctx);

    assert.deepEqual(statusCalls, [["engram", "🧠 fake-project · ready"]]);
  });
});

test("a successful self-heal restores the ready status instead of clearing it", { timeout: 60_000, concurrency: false }, async () => {
  await withFixture({ readyServer: true }, async ({ hooks, tools, ctx, statusCalls }) => {
    await hooks.get("session_start")({}, ctx);
    assert.deepEqual(statusCalls, [["engram", "🧠 fake-project · ready"]]);

    // One tool call observes an unreachable transport while the server itself stays healthy,
    // so the health probe self-heal waits for succeeds on its first attempt.
    const originalFetch = globalThis.fetch;
    globalThis.fetch = async (url) => {
      if (new URL(url).pathname === "/health") return new Response(JSON.stringify({ instance_id: "0".repeat(32) }), { status: 200 });
      throw Object.assign(new Error("connection refused"), { code: "ECONNREFUSED" });
    };
    try {
      const result = await tools.get("mem_search").execute("self-heal", { query: "status" }, undefined, undefined, ctx);
      assert.equal(result.isError, true, JSON.stringify(result));
    } finally { globalThis.fetch = originalFetch; }
    assert.deepEqual(statusCalls.at(-1), ["engram", "🧠 fake-project · error"], "the failed call publishes the error label");

    const ready = () => statusCalls.at(-1)?.[1] === "🧠 fake-project · ready";
    const deadline = Date.now() + 20_000;
    while (!ready() && Date.now() < deadline) await new Promise((resolve) => setTimeout(resolve, 50));
    assert.deepEqual(statusCalls.at(-1), ["engram", "🧠 fake-project · ready"],
      `self-heal must restore the ready label, got ${JSON.stringify(statusCalls)}`);
  });
});

test("an initially unavailable Engram provider publishes offline status", async () => {
  await withFixture({ exitCode: 1 }, async ({ hooks, ctx, statusCalls, dir }) => {
    await hooks.get("session_start")({}, ctx);

    assert.deepEqual(statusCalls, [["engram", `🧠 ${dir.split(/[\\/]/).at(-1).toLowerCase()} · offline`]]);
  });
});

test("an unhealthy external listener stays offline with bounded startup attempts and retains its port", { timeout: 60_000, concurrency: false }, async () => {
  await withFixture({ readyServer: true, healthStatus: 500 }, async ({ hooks, tools, ctx, statusCalls, dir, spawnLog, port }) => {
    // Use HTTP directly so fetch stubs cannot fabricate evidence that the listener survived.
    const listenerStatus = () => new Promise((resolve, reject) => {
      const request = get(`http://127.0.0.1:${port}/health`, (response) => {
        response.resume();
        response.once("end", () => resolve(response.statusCode));
        response.once("error", reject);
      });
      request.once("error", reject);
      request.setTimeout(2_000, () => request.destroy(new Error("fixture health request timed out")));
    });
    assert.equal(await listenerStatus(), 500, "the external listener occupies the port before startup");

    await hooks.get("session_start")({}, ctx);
    assert.deepEqual(statusCalls, [["engram", `🧠 ${dir.split(/[\\/]/).at(-1).toLowerCase()} · offline`]]);
    assert.equal(await countSpawns(spawnLog), 1, "HTTP 500 currently triggers a real startup attempt");

    for (let call = 0; call < 50; call += 1) {
      const result = await tools.get("mem_search").execute(`unhealthy-${call}`, { query: "startup" }, undefined, undefined, ctx);
      assert.equal(result.isError, true);
      assert.match(result.content[0].text, /could not initialize the Engram memory provider/);
    }
    const spawns = await countSpawns(spawnLog);
    assert.ok(spawns >= 1 && spawns <= 2, `50 failing tool calls produced ${spawns} startup attempts, not a bounded retry`);
    assert.equal(await listenerStatus(), 500, "startup and repeated operations leave the external listener alive on the same port");
  });
});

test("a slow health probe never authorizes a duplicate spawn", async () => {
  await withFixture({ readyAfterMs: 600 }, async ({ hooks, ctx, spawnLog }) => {
    const sessionStart = hooks.get("session_start");
    const beforeAgentStart = hooks.get("before_agent_start");
    assert.ok(sessionStart && beforeAgentStart, "startup hooks are registered");

    // Both hooks race into initialization while the child is still starting up.
    await Promise.all([
      sessionStart({}, ctx),
      beforeAgentStart({ systemPrompt: "base", prompt: "hi" }, ctx),
    ]);

    assert.equal(await countSpawns(spawnLog), 1, "concurrent hooks share one spawned server");
  });
});

test("a plugin-launched server starts with cloud autosync enabled", async () => {
  const previous = process.env.ENGRAM_CLOUD_AUTOSYNC;
  delete process.env.ENGRAM_CLOUD_AUTOSYNC;
  try {
    await withFixture({ readyAfterMs: 0 }, async ({ hooks, ctx, spawnLog }) => {
      await hooks.get("session_start")({}, ctx);

      assert.equal(await countSpawns(spawnLog), 1, "the plugin spawns the server");
      const log = await readFile(spawnLog, "utf8");
      assert.ok(log.split("\n").includes("autosync=1"),
        "the daemon must opt into cloud autosync, like the Claude Code and Codex launchers");
    });
  } finally {
    if (previous === undefined) delete process.env.ENGRAM_CLOUD_AUTOSYNC;
    else process.env.ENGRAM_CLOUD_AUTOSYNC = previous;
  }
});

for (const cliVersion of ["3.7.0", "main"]) {
  test(`shared startup uses the daemon lifecycle for CLI version ${cliVersion}`, async () => {
    await withFixture({ daemon: true, cliVersion }, async ({ hooks, ctx, spawnLog }) => {
      await hooks.get("session_start")({}, ctx);
      const log = await readFile(spawnLog, "utf8");
      const invocations = log.split("\n").filter(line => line.startsWith("invoke="));
      // The fake daemon's own child serves HTTP; only another top-level serve
      // would be the plugin's legacy fallback.
      assert.deepEqual(invocations, ['invoke=["instance-id"]', 'invoke=["run","-d"]', 'invoke=["serve"]']);
      assert.equal(await countSpawns(spawnLog), 0, "the daemon wrapper must not fall back to serve");
    });
  });
}

test("shared startup falls back to legacy serve when run -d is unavailable", async () => {
  await withFixture({ daemon: false }, async ({ hooks, ctx, spawnLog }) => {
    await hooks.get("session_start")({}, ctx);
    const log = await readFile(spawnLog, "utf8");
    const invocations = log.split("\n").filter(line => line.startsWith("invoke="));
    assert.deepEqual(invocations, ['invoke=["instance-id"]', 'invoke=["run","-d"]', 'invoke=["serve"]']);
    assert.equal(await countSpawns(spawnLog), 1, "only one legacy server is launched");
  });
});

test("a child that exits before readiness surfaces a normalized tool error", async () => {
  await withFixture({ exitCode: 1 }, async ({ tools, ctx }) => {
    const memSearch = tools.get("mem_search");
    assert.ok(memSearch, "mem_search is registered");

    const result = await memSearch.execute("call-1", { query: "startup" }, undefined, undefined, ctx);

    assert.equal(result.isError, true, "a failed startup is a tool error, not a rejection");
    assert.match(result.content[0].text, /could not initialize the Engram memory provider/);
  });
});

test("a child that exits before readiness never escapes the session hooks", async () => {
  await withFixture({ exitCode: 1 }, async ({ hooks, ctx }) => {
    await assert.doesNotReject(hooks.get("session_start")({}, ctx));
    await assert.doesNotReject(hooks.get("session_compact")({}, ctx));
    await assert.doesNotReject(hooks.get("tool_execution_end")({ toolName: "Read" }, ctx));

    const result = await hooks.get("before_agent_start")({ systemPrompt: "base", prompt: "hello there" }, ctx);
    assert.match(result.systemPrompt, /^base\n\n/, "memory instructions still reach the agent");

    const options = { appendSystemPrompt: "existing" };
    const structured = await hooks.get("before_agent_start")({ systemPrompt: "base", systemPromptOptions: options, prompt: "hello there" }, ctx);
    assert.equal(structured, undefined, "structured options never receive a forced replacement");
    assert.match(options.appendSystemPrompt, /^existing\n\n## Engram Persistent Memory — Protocol/);
  });
});

test("before_agent_start injects actionable mem_search recall guidance", async () => {
  await withFixture({ readyServer: true }, async ({ hooks, ctx }) => {
    const beforeAgentStart = hooks.get("before_agent_start");
    assert.ok(beforeAgentStart, "before_agent_start is registered");

    const result = await beforeAgentStart({ systemPrompt: "base", prompt: "recall past work" }, ctx);
    assert.match(result.systemPrompt, /Start with `mem_context`, then search with 2–3 distinctive keywords/);
    assert.match(result.systemPrompt, /Ordinary `mem_search` is scoped to the detected active project/);
    assert.match(result.systemPrompt, /returns memories with any term,\s+best full matches first; hits do not prove the topic exists/);
    assert.match(result.systemPrompt, /If a scoped search is empty or still off topic, search once more with\s+`all_projects:true`/);
    assert.match(result.systemPrompt, /After hits, narrow follow-up searches by project, type, or `match_mode:"all"`/);
    assert.match(result.systemPrompt, /then use `mem_get_observation` for full content/);
    assert.match(result.systemPrompt, /Memory operations are internal bookkeeping, never the user-facing answer/);
    assert.match(result.systemPrompt, /Complete required memory work before composing the completed-task reply/);
    assert.match(result.systemPrompt, /complete answer as the final message of the turn with no later tool calls/);
    assert.match(result.systemPrompt, /If memory work fails or needs follow-up, still send the answer/);
  });
});

test("a child that cannot be spawned surfaces a normalized error through tools and hooks", async () => {
  await withFixture({ missingBin: true }, async ({ tools, hooks, ctx }) => {
    await assert.doesNotReject(hooks.get("session_start")({}, ctx));

    const result = await tools.get("mem_save").execute("call-2", { content: "x" }, undefined, undefined, ctx);
    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /could not initialize the Engram memory provider/);
  });
});

test("a persistently failing provider does not restart Engram on every tool call", async () => {
  await withFixture({ exitCode: 1 }, async ({ tools, ctx, spawnLog }) => {
    const memSearch = tools.get("mem_search");

    for (let call = 0; call < 50; call += 1) {
      const result = await memSearch.execute(`call-${call}`, { query: "startup" }, undefined, undefined, ctx);
      assert.equal(result.isError, true);
      assert.match(result.content[0].text, /could not initialize the Engram memory provider/);
    }

    const spawns = await countSpawns(spawnLog);
    assert.ok(spawns >= 1, "the first call still attempts a real startup");
    assert.ok(spawns <= 2, `50 failing tool calls produced ${spawns} startup attempts, not a bounded retry`);
  });
});

for (const foreign of [false, true]) {
  test(`a starting local listener does not spawn before ownership is known (foreign=${foreign})`, async () => {
    let probes = 0;
    const requests = [];
    await withFixture({
      readyServer: true,
      requests,
      nextHealth: () => ++probes === 1
        ? [503, { service: "engram", status: "starting" }]
        : [200, { instance_id: (foreign ? "f" : "0").repeat(32), version: "3.7.2" }],
    }, async ({ tools, ctx, spawnLog }) => {
      const result = await tools.get("mem_search").execute("startup-wait", { query: "startup" }, undefined, undefined, ctx);
      assert.doesNotMatch(await readFile(spawnLog, "utf8"), /invoke=\["(?:run|serve)"/);
      assert.ok(probes > 1, "ready identity must be verified after the startup response");
      if (foreign) {
        assert.equal(result.isError, true);
        assert.match(result.content[0].text, /ownership mismatch/);
        assert.ok(requests.every(({ url }) => url === "/health"));
      } else {
        assert.notEqual(result.isError, true, JSON.stringify(result));
        assert.ok(requests.some(({ url }) => url.startsWith("/search")));
      }
    });
  });
}

test("a foreign listener appearing during daemon handoff prevents a legacy spawn", async () => {
  let probes = 0;
  const requests = [];
  await withFixture({
    readyServer: true,
    requests,
    nextHealth: () => ++probes === 1
      ? [500, { error: "temporary failure" }]
      : [200, { instance_id: "f".repeat(32), version: "3.7.2" }],
  }, async ({ tools, ctx, spawnLog }) => {
    const result = await tools.get("mem_search").execute("daemon-handoff", { query: "startup" }, undefined, undefined, ctx);
    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /ownership mismatch/);
    const invocations = await readFile(spawnLog, "utf8");
    assert.match(invocations, /invoke=\["run","-d"\]/);
    assert.doesNotMatch(invocations, /invoke=\["serve"/);
    assert.ok(requests.every(({ url }) => url === "/health"));
  });
});

test("a pre-v2 server on the port fails closed with legacy guidance and never spawns", async () => {
  await withFixture({
    readyServer: true,
    healthBody: { status: "ok", service: "engram", version: "1.20.0" },
    cliVersion: "1.20.0",
  }, async ({ tools, ctx, spawnLog }) => {
    const memSearch = tools.get("mem_search");
    const result = await memSearch.execute("call-legacy", { query: "startup" }, undefined, undefined, ctx);

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /predates instance identity \(server 1\.20\.0, CLI 1\.20\.0\)/);
    assert.match(result.content[0].text, /stop it and start the current binary/);
    assert.match(result.content[0].text, /Nothing is terminated automatically and memory retries on its own/);
    assert.match(result.content[0].text, /treat this port as occupied by an unrelated process/);
    assert.equal(await countSpawns(spawnLog), 0, "a legacy server is never adopted, terminated, or replaced");
  });
});

test("a pre-identity release candidate on the port fails closed with legacy guidance", async () => {
  await withFixture({
    readyServer: true,
    healthBody: { status: "ok", service: "engram", version: "2.0.0-rc.10" },
    cliVersion: "2.0.0-rc.10",
  }, async ({ tools, ctx, spawnLog }) => {
    const result = await tools.get("mem_search").execute("call-legacy-rc", { query: "startup" }, undefined, undefined, ctx);

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /predates instance identity \(server 2\.0\.0-rc\.10, CLI 2\.0\.0-rc\.10\)/);
    assert.equal(await countSpawns(spawnLog), 0, "a legacy server is never adopted, terminated, or replaced");
  });
});

test("current and later servers without instance identity fail closed without legacy guidance", async () => {
  for (const version of ["2.0.0-rc.11", "2.0.0", "2.1.0"]) {
    await withFixture({
      readyServer: true,
      healthBody: { status: "ok", service: "engram", version },
      cliVersion: version,
    }, async ({ tools, ctx, spawnLog }) => {
      const result = await tools.get("mem_search").execute(`call-missing-identity-${version}`, { query: "startup" }, undefined, undefined, ctx);

      assert.equal(result.isError, true);
      assert.match(result.content[0].text, /did not report its instance identity/);
      assert.match(result.content[0].text, /not proven older than v2\.0\.0-rc\.11/);
      assert.doesNotMatch(result.content[0].text, /predates instance identity/);
      assert.equal(await countSpawns(spawnLog), 0, "an identity-incompatible server is never adopted, terminated, or replaced");
    });
  }
});

test("unknown, absent, and malformed versions without instance identity fail closed", async () => {
  for (const version of [undefined, "unknown", "2.0", "current"]) {
    await withFixture({
      readyServer: true,
      healthBody: { status: "ok", service: "engram", ...(version === undefined ? {} : { version }) },
    }, async ({ tools, ctx, spawnLog }) => {
      const result = await tools.get("mem_search").execute(`call-unrecognized-version-${version ?? "absent"}`, { query: "startup" }, undefined, undefined, ctx);

      assert.equal(result.isError, true);
      assert.match(result.content[0].text, /did not report its instance identity/);
      assert.match(result.content[0].text, /not proven older than v2\.0\.0-rc\.11/);
      assert.doesNotMatch(result.content[0].text, /predates instance identity/);
      assert.doesNotMatch(result.content[0].text, /unrelated process/);
      assert.equal(await countSpawns(spawnLog), 0, "an unverified server is never adopted, terminated, or replaced");
    });
  }
});

test("a pre-rc.11 binary surfaces the upgrade guidance instead of a generic identity error", async () => {
  await withFixture({ instanceId: "fail" }, async ({ tools, ctx }) => {
    const result = await tools.get("mem_search").execute("call-oldcli", { query: "startup" }, undefined, undefined, ctx);

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /does not support "instance-id" and predates v2\.0\.0-rc\.11/);
    assert.match(result.content[0].text, /Upgrade the binary, or point ENGRAM_BIN at the current one/);
  });
});

test("a missing binary is reported as not found, not as an outdated version", async () => {
  await withFixture({ missingBin: true }, async ({ tools, ctx }) => {
    const result = await tools.get("mem_save").execute("call-noent", { content: "x" }, undefined, undefined, ctx);

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /could not be found/);
    assert.doesNotMatch(result.content[0].text, /predates v2\.0\.0-rc\.11/);
  });
});

test("a foreign server retains actionable evidence and doctor diagnoses locally", async () => {
  const requests = [];
  await withFixture({
    readyServer: true,
    healthBody: { status: "ok", service: "engram", version: "2.0.0", instance_id: "ffffffffffffffffffffffffffffffff" },
    cliVersion: "2.0.0",
    requests,
  }, async ({ tools, ctx, spawnLog }) => {
    const result = await tools.get("mem_search").execute("call-foreign", { query: "startup" }, undefined, undefined, ctx);

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /ownership mismatch/);
    assert.match(result.content[0].text, /local ID 00000000000000000000000000000000/);
    assert.match(result.content[0].text, /remote ID ffffffffffffffffffffffffffffffff/);
    assert.match(result.content[0].text, /local version 2\.0\.0, remote version 2\.0\.0/);
    assert.match(result.content[0].text, /WSL2.*possible cause/);
    assert.match(result.content[0].text, /ENGRAM_PORT=<port>/);
    const beforeDoctor = requests.length;
    const doctor = await tools.get("mem_doctor").execute("doctor", {}, undefined, undefined, ctx);
    assert.equal(doctor.isError, true);
    assert.equal(doctor.details.data.source, "LOCAL");
    assert.equal(doctor.details.data.code, "ownership_mismatch");
    assert.deepEqual(doctor.details.data.evidence, {
      localInstanceID: "00000000000000000000000000000000",
      remoteInstanceID: "ffffffffffffffffffffffffffffffff",
      localVersion: "2.0.0", remoteVersion: "2.0.0",
    });
    assert.equal(requests.length, beforeDoctor, "doctor uses cached failure, not a new probe");
    assert.ok(requests.every(({ url }) => url === "/health"), "foreign endpoint receives no project, session, doctor or memory requests");
    assert.equal(await countSpawns(spawnLog), 0, "a foreign server is never adopted, terminated, or replaced");
  });
});

test("foreign doctor reports unavailable versions as unknown and honors cancellation", async () => {
  const requests = [];
  await withFixture({ readyServer: true, requests,
    healthBody: { instance_id: "ffffffffffffffffffffffffffffffff" },
  }, async ({ tools, ctx, spawnLog }) => {
    const doctor = tools.get("mem_doctor");
    const result = await doctor.execute("unknown", {}, undefined, undefined, ctx);
    assert.equal(result.details.data.evidence.localVersion, "unknown");
    assert.equal(result.details.data.evidence.remoteVersion, "unknown");
    const controller = new AbortController();
    controller.abort();
    await assert.rejects(doctor.execute("cancelled", {}, controller.signal, undefined, ctx), /cancelled/);
    assert.deepEqual(requests.map(({ url }) => url), ["/health"]);
    assert.equal(await countSpawns(spawnLog), 0);
  });
});

test("normal doctor still calls the server after project detection", async () => {
  const requests = [];
  await withFixture({ readyServer: true, requests }, async ({ tools, ctx }) => {
    const result = await tools.get("mem_doctor").execute("normal", {}, undefined, undefined, ctx);
    assert.equal(result.isError, undefined);
    assert.ok(requests.some(({ url }) => url.startsWith("/project/current")));
    assert.ok(requests.some(({ url }) => url.startsWith("/doctor?project=fake-project")));
    assert.notEqual(result.details.data.source, "LOCAL");
  });
});

test("doctor does not bypass unrelated deterministic initialization failures", async () => {
  for (const healthBody of [{ version: "1.20.0" }, { version: "2.0.0" }, { version: "malformed", instance_id: null }]) {
    const requests = [];
    await withFixture({ readyServer: true, healthBody, requests }, async ({ tools, ctx, spawnLog }) => {
      const result = await tools.get("mem_doctor").execute("unrelated", {}, undefined, undefined, ctx);
      assert.equal(result.isError, true);
      assert.equal(result.details.data, undefined, "no local ownership fallback for legacy/missing identity");
      assert.deepEqual(requests.map(({ url }) => url), ["/health"]);
      assert.equal(await countSpawns(spawnLog), 0);
    });
  }
});

test("loading the plugin leaves the checkout's node_modules untouched", async () => {
  await withFixture({ exitCode: 1 }, async ({ hooks, ctx }) => {
    await assert.doesNotReject(hooks.get("session_start")({}, ctx));
  });

  for (const stub of [
    join(ROOT, "node_modules", "typebox", "index.js"),
    join(ROOT, "node_modules", "@earendil-works", "pi-tui", "index.js"),
  ]) {
    if (!existsSync(stub)) continue;
    assert.doesNotMatch(
      await readFile(stub, "utf8"),
      new RegExp(RUNTIME_STUB_MARKER),
      `${stub} was replaced by a test double; the suite must not write into the real node_modules`,
    );
  }
});
