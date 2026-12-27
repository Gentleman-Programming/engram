import assert from "node:assert/strict";
import { stripTypeScriptTypes } from "node:module";
import "./plugin-sandbox.mjs";
import { runtimeContractIdentity, runtimeContractID, RuntimeContractMismatchError } from "../runtime-contract.js";
import { fixtureContract } from "./support/runtime-contract-fixture.mjs";
import { EventEmitter } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:net";
import { test } from "node:test";

const source = readFileSync(new URL("../index.ts", import.meta.url), "utf8").replaceAll("\r\n", "\n");

test("observation mutations require explicit expected owner and forward it", () => {
  for (const name of ["mem_update", "mem_delete"]) {
    const schema = source.split(`${name}: Type.Object({`)[1].split("\n  }),")[0];
    assert.match(schema, /expected_project: Type\.String\(/);
    assert.doesNotMatch(schema, /expected_project: optionalString/);
    const handler = source.split(`case "${name}":`)[1].split("\n    case ")[0];
    assert.match(handler, /expected_project: params\.expected_project/);
    assert.doesNotMatch(handler, /expected_project: (activeProject|resolvedProject)/);
  }
});

function extractFunctionBody(name, marker) {
  const signatureIndex = source.indexOf(`function ${name}`);
  assert.notEqual(signatureIndex, -1, `${name} signature not found`);
  const bodyStart = source.indexOf(marker, signatureIndex);
  let depth = 0;
  for (let index = bodyStart; index < source.length; index += 1) {
    const char = source[index];
    if (char === "{") depth += 1;
    if (char === "}") depth -= 1;
    if (depth === 0) return source.slice(bodyStart + 1, index);
  }
  throw new Error(`${name} body not found`);
}

function extractClassDefinition(name) {
  const start = source.indexOf(`class ${name} `);
  assert.notEqual(start, -1, `${name} class not found`);
  const bodyStart = source.indexOf("{", start);
  let depth = 0;
  for (let index = bodyStart; index < source.length; index += 1) {
    if (source[index] === "{") depth += 1;
    if (source[index] === "}") depth -= 1;
    if (depth === 0) return source.slice(start, index + 1);
  }
  throw new Error(`${name} class body not found`);
}

// Shared mode (ENGRAM_SERVER_MODE unset), evaluated with the production helpers.
// The session-owned branches are unreachable here; startup-lifecycle covers them.
function sharedModeTransportSource() {
  return `
    const SERVER_MODE = undefined;
    const SESSION_OWNED = false;
    const CONFIGURED_HTTP_TOKEN = "";
    const ownedToken = "";
    function transportHeaders(json = false) {
      ${extractFunctionBody("transportHeaders", "{\n  if (SERVER_MODE")}
    }
    function ownedModeConfiguration() {
      ${extractFunctionBody("ownedModeConfiguration", "{\n  if (SERVER_MODE")}
    }
    async function startOwnedTransport() {
      throw new Error("shared-mode fixture must not start an owned transport");
    }
  `;
}

function buildOptionalEnvironmentValueForTest() {
  const body = extractFunctionBody("optionalEnvironmentValue", "{\n  return");
  return new Function(`
    return function optionalEnvironmentValue(value) {
      ${body}
    };
  `)();
}

function flush(times = 2) {
  return times <= 0
    ? Promise.resolve()
    : new Promise((resolve) => setTimeout(resolve, 0)).then(() => flush(times - 1));
}

function buildAwaitWithAbortForTest() {
  const body = extractFunctionBody("awaitWithAbort", "{\n  if (!signal)")
    .replace("new Promise<T>", "new Promise")
    .replace("(error: unknown) =>", "(error) =>");
  return new Function(`
    function awaitWithAbort(promise, signal) {
      ${body}
    }
    return awaitWithAbort;
  `)();
}

function buildExecuteMemoryToolForTest({ awaitWithAbort, initOnce, refreshProjectDetection, callMemoryTool, scheduleEngramSelfHeal, appendEntry = () => {} }) {
  const body = extractFunctionBody("executeMemoryTool", "{\n  const action")
    .replaceAll('type: "text" as const', 'type: "text"');
  const factory = new Function(
    "awaitWithAbort",
    "initOnce",
    "refreshProjectDetection",
    "callMemoryTool",
    "scheduleEngramSelfHeal",
    "appendEntry",
    `
    let project = "engram";
    class EngramHttpError extends Error {}
    class EngramUnavailableError extends Error {}
    class ForeignOwnershipError extends Error {}
    function shouldScheduleEngramSelfHeal(error, failure) {
      ${extractFunctionBody("shouldScheduleEngramSelfHeal", "{\n  return")}
    }
    const captureExplicitEndInvocation = () => undefined; // Coordination is covered through registered tools.
    const humanToolName = (toolName) => toolName;
    const createMemoryToolTransport = () => ({
      fetch: async () => null,
      transportFailure: () => undefined,
    });
    const unreachableMessage = () => "unreachable";
    const textResult = () => "result";
    const compactResultStatus = () => "complete";
    const errorStatusLabel = () => "error";
    const engramFetch = async () => null;
    async function executeMemoryTool(toolName, params, ctx, signal) {
      ${body}
    }
    executeMemoryTool.reachabilityError = () => new EngramUnavailableError();
    return executeMemoryTool;
    `,
  );
  return factory(awaitWithAbort, initOnce, refreshProjectDetection, callMemoryTool, scheduleEngramSelfHeal, appendEntry);
}

function buildEngramFetchForTest({
  wait = () => Promise.resolve(),
  backoffBaseMs = 150,
  recover = async () => false,
  abortSignal = AbortSignal,
  url = "http://127.0.0.1:7437",
} = {}) {
  const body = extractFunctionBody("engramFetchResult", "{\n  const method")
    .replace("let res: Response;", "let res;")
    .replace("let data: unknown = null;", "let data = null;")
    .replace("return engramFetchResult<TResponse>(path, opts, false);", "return engramFetchResult(path, opts, false);")
    .replace("return { data: data as TResponse };", "return { data };");
  const factory = new Function(
    "fetch",
    "wait",
    "redactUrlPath",
    "redactValue",
    "ENGRAM_URL",
    "ENGRAM_FETCH_BACKOFF_BASE_MS",
    "AbortSignal",
    "recoverImplicitEngramServer",
    `
    class EngramHttpError extends Error {
      constructor(message, status, data) {
        super(message);
        this.name = "EngramHttpError";
        this.status = status;
        this.data = data;
      }
    }
    ${extractClassDefinition("EngramUnavailableError")}
    ${sharedModeTransportSource()}
    function isTimeoutError(error) {
      ${extractFunctionBody("isTimeoutError", "{\n  return error instanceof Error")}
    }
    ${["ENGRAM_WRITE_TIMEOUT_MS", "ENGRAM_READ_TIMEOUT_MS", "ENGRAM_DOCTOR_TIMEOUT_MS", "ENGRAM_FULL_DOCTOR_TIMEOUT_MS", "ENGRAM_SESSION_REGISTRATION_TIMEOUT_MS", "ENGRAM_READ_MAX_ATTEMPTS", "ENGRAM_SESSION_REGISTRATION_MAX_ATTEMPTS"].map((name) => {
      const declaration = source.match(new RegExp(`^const ${name} = \\d+;`, "m"));
      assert.ok(declaration, `${name} production policy missing`);
      return declaration[0];
    }).join("\n    ")}
    const DEFINITE_PRE_DISPATCH_CODES = new Set(["ENOTFOUND", "EAI_AGAIN", "ENETUNREACH", "EHOSTUNREACH", "UND_ERR_CONNECT_TIMEOUT", "ERR_INVALID_URL"]);
    function isDefinitelyPreDispatchError(error) {
      ${extractFunctionBody("isDefinitelyPreDispatchError", "{\n  let current")}
    }
    function isIdempotentSessionRegistration(path, method) {
      ${extractFunctionBody("isIdempotentSessionRegistration", "{\n  // Core uses")}
    }
    function engramFetchPolicy(path, method) {
      ${extractFunctionBody("engramFetchPolicy", "{\n  if (isIdempotentSessionRegistration")}
    }
    function isConnectionRefusedError(error) {
      return error instanceof Error && error.message === "connection refused";
    }
    function unreachableMessage() {
      return "gentle-engram could not reach the Engram HTTP server";
    }
    const ensureRuntimeQualification = async () => {}; // Isolated transport-policy test; public tests qualify metadata.
    const engramFetchResult = async function engramFetchResult(path, opts = {}, allowGuardedRecovery = true) {
      ${body}
    };
    const engramFetch = async (path, opts = {}) => (await engramFetchResult(path, opts)).data;
    return { engramFetch, engramFetchResult };
  `,
  );
  return factory(
    globalThis.fetch,
    wait,
    (value) => value,
    (value) => value,
    url,
    backoffBaseMs,
    abortSignal,
    recover,
  );
}

function buildScheduleEngramSelfHealForTest({ waitUnref, isEngramRunning, maxAttempts = 6, clearStartupRetryWindow = () => {} }) {
  const body = extractFunctionBody("scheduleEngramSelfHeal", "{\n  // Track every session");
  const forgetBody = extractFunctionBody("forgetSelfHealContext", "{\n  engramSelfHealContexts.delete");
  const labelBody = extractFunctionBody("engramStatusLabel", "{\n  return `🧠");
  const factory = new Function(
    "waitUnref",
    "isEngramRunning",
    "clearStartupRetryWindow",
    "ENGRAM_SELF_HEAL_INTERVAL_MS",
    "ENGRAM_SELF_HEAL_MAX_ATTEMPTS",
    `
    let engramSelfHealInFlight = false;
    const engramSelfHealContexts = new Map();
    const localEngramInstanceID = "00000000000000000000000000000000";
    const project = "healed-project";
    const getSessionId = (ctx) => ctx.sessionManager?.getSessionId();
    function engramStatusLabel(state) {
      ${labelBody}
    }
    function forgetSelfHealContext(sessionId) {
      ${forgetBody}
    }
    function scheduleEngramSelfHeal(ctx) {
      ${body}
    }
    return {
      scheduleEngramSelfHeal,
      forgetSelfHealContext,
      isInFlight: () => engramSelfHealInFlight,
      trackedCount: () => engramSelfHealContexts.size,
    };
  `,
  );
  return factory(waitUnref, isEngramRunning, clearStartupRetryWindow, 1, maxAttempts);
}

function buildInitializeEngramServerForTest({
  configuredUrl = false,
  probeEngramHealth,
  spawnAndWaitForEngram,
  waitForEngramReadiness,
  timeoutMs = 10000,
  instanceID = "00000000000000000000000000000000",
  engramUrl = "http://127.0.0.1:7437",
  legacyMessage = "legacy server message",
  startupAllowed = true,
  resolveInstanceID = () => instanceID,
}) {
  // Extract from the opening brace, retaining the policy gate rather than
  // skipping to the old URL early return.
  const body = extractFunctionBody("initializeEngramServer", "{\n");
  class DeterministicStartupError extends Error {}
  const factory = new Function(
    "CONFIGURED_ENGRAM_URL",
    "probeEngramHealth",
    "spawnAndWaitForEngram",
    "waitForEngramReadiness",
    "ENGRAM_STARTUP_TIMEOUT_MS",
    "instanceID",
    "ENGRAM_URL",
    "legacyEngramServerMessage",
    "DeterministicStartupError",
    "ENGRAM_STARTUP_ALLOWED",
    "resolveInstanceID",
    `
    const ENGRAM_DISABLED_NOTICE = "Engram memory is disabled by startup policy";
    let localEngramInstanceID = "";
    class ForeignOwnershipError extends DeterministicStartupError {
      constructor(evidence) { super("Engram server ownership mismatch at " + ENGRAM_URL); this.evidence = evidence; }
    }
    const localEngramVersion = () => "unknown";
    const missingInstanceIdentityMessage = () => "missing identity";
    function requireLocalHealthOwnership(health) {
      ${extractFunctionBody("requireLocalHealthOwnership", "{\n  if (health.status")}
    }
    const localInstanceID = resolveInstanceID;
    ${sharedModeTransportSource()}
    async function initializeEngramServer() {
      ${body}
    }
    initializeEngramServer.deterministicStartupError = DeterministicStartupError;
    return initializeEngramServer;
    `,
  );
  return factory(
    configuredUrl ? "http://configured" : undefined,
    async (...args) => {
      const status = await probeEngramHealth(...args);
      return { status, localInstanceID: instanceID, remoteInstanceID: "ffffffffffffffffffffffffffffffff", remoteVersion: "unknown" };
    },
    spawnAndWaitForEngram,
    waitForEngramReadiness,
    timeoutMs,
    instanceID,
    engramUrl,
    () => legacyMessage,
    DeterministicStartupError,
    startupAllowed,
    resolveInstanceID,
  );
}

for (const configuredUrl of [false, true]) {
  test(`initialization policy gate precedes identity and URL early return (configured URL=${configuredUrl})`, async () => {
    const effects = [];
    const initialize = buildInitializeEngramServerForTest({
      configuredUrl, startupAllowed: false,
      resolveInstanceID: () => { effects.push("identity"); return "unused"; },
      probeEngramHealth: async () => { effects.push("health"); return "ready"; },
      spawnAndWaitForEngram: async () => { effects.push("spawn"); },
      waitForEngramReadiness: async () => { effects.push("wait"); },
    });
    await assert.rejects(initialize(), /memory is disabled by startup policy/);
    assert.deepEqual(effects, [], "disabled initialization has no identity, HTTP, spawn or readiness effects");
  });
}

function buildLocalInstanceIDForTest({ spawnSync, DeterministicStartupError = class extends Error {}, instanceIDFailureMessage = buildInstanceIDFailureMessageForTest() }) {
  const body = extractFunctionBody("localInstanceID", "{\n  const result");
  const factory = new Function("spawnSync", "ENGRAM_BIN", "ENGRAM_STARTUP_TIMEOUT_MS", "instanceIDFailureMessage", "DeterministicStartupError", `
    return function localInstanceID(timeoutMs = ENGRAM_STARTUP_TIMEOUT_MS) {
      ${body}
    };
  `);
  return factory(spawnSync, "engram", 10000, instanceIDFailureMessage, DeterministicStartupError);
}

function buildInstanceIDFailureMessageForTest() {
  const body = extractFunctionBody("instanceIDFailureMessage", "{\n  const code")
    .replace("(result.error as NodeJS.ErrnoException | undefined)?.code", "result.error?.code");
  const factory = new Function("ENGRAM_BIN", `
    return function instanceIDFailureMessage(result) {
      ${body}
    };
  `);
  return factory("engram");
}

function buildLegacyEngramServerMessageForTest({ engramUrl = "http://127.0.0.1:7437", serverVersion = "unknown", localEngramVersion = () => "unknown" }) {
  const body = extractFunctionBody("legacyEngramServerMessage", "{\n  return");
  const factory = new Function("ENGRAM_URL", "serverVersion", "localEngramVersion", `
    return function legacyEngramServerMessage(engramServerVersion = serverVersion) {
      ${body}
    };
  `);
  return factory(engramUrl, serverVersion, localEngramVersion);
}

function buildLocalEngramVersionForTest({ spawnSync }) {
  const body = extractFunctionBody("localEngramVersion", "{\n  const result");
  const factory = new Function("spawnSync", "ENGRAM_BIN", "ENGRAM_VERSION_PROBE_TIMEOUT_MS", `
    return function localEngramVersion(timeoutMs = ENGRAM_VERSION_PROBE_TIMEOUT_MS) {
      ${body}
    };
  `);
  return factory(spawnSync, "engram", 2000);
}

function buildProbeEngramHealthForTest({ fetch, isTimeoutError }) {
  const body = extractFunctionBody("probeEngramHealth", "{\n  const result")
    .replace("const result: EngramHealthResult", "const result")
    .replace("const health = await res.json() as { version?: unknown; instance_id?: unknown };", "const health = await res.json();");
  const preIdentityVersionBody = extractFunctionBody("isPreIdentityEngramVersion", "{\n  const match");
  const refusedBody = extractFunctionBody("hasConnectionRefusedCode", "{\n  if (depth")
    .replace("value as Record<string, unknown>", "value");
  const refusalBody = extractFunctionBody("isConnectionRefusedError", "{\n  return");
  const factory = new Function(
    "fetch",
    "isTimeoutError",
    "ENGRAM_URL",
    "AbortSignal",
    `
    let engramServerVersion = "unknown";
    ${sharedModeTransportSource()}
    function hasConnectionRefusedCode(value, depth = 0) {
      ${refusedBody}
    }
    function isConnectionRefusedError(error) {
      ${refusalBody}
    }
    function isPreIdentityEngramVersion(version) {
      ${preIdentityVersionBody}
    }
    async function probeEngramHealth(expectedID = "") {
      ${body}
    }
    let lastResult;
    const probe = async (...args) => { lastResult = await probeEngramHealth(...args); return lastResult.status; };
    probe.serverVersion = () => lastResult.remoteVersion;
    return probe;
    `,
  );
  return factory(fetch, isTimeoutError, "http://127.0.0.1:7437", { timeout: () => undefined });
}

// The retry backoff is clock-driven, so the test owns the clock: nothing here sleeps, and a
// backoff window is crossed by moving `clock.now` instead of by waiting for wall time.
function buildSharedInitializationForTest({ retryBaseMs = 1000, retryMaxMs = 60000, deterministicRetryMs = 5000 } = {}) {
  const clock = { now: 1_000_000 };
  const body = extractFunctionBody("sharedInitialization", "{\n  if (initialization)")
    .replace("(error: unknown) =>", "(error) =>");
  const backoffBody = extractFunctionBody("startupBackoffMs", "{\n  return Math.min");
  const factory = new Function(
    "Date",
    "ENGRAM_STARTUP_RETRY_BASE_MS",
    "ENGRAM_STARTUP_RETRY_MAX_MS",
    "ENGRAM_DETERMINISTIC_RETRY_MS",
    `
    class DeterministicStartupError extends Error {}
    let initialization;
    let startupFailures = 0;
    let startupRetryAt = 0;
    let startupFailure;
    let initializationGeneration = 0;
    function startupBackoffMs(failures) {
      ${backoffBody}
    }
    function sharedInitialization(start) {
      ${body}
    }
    return { sharedInitialization, DeterministicStartupError };
    `,
  );
  const { sharedInitialization, DeterministicStartupError } = factory({ now: () => clock.now }, retryBaseMs, retryMaxMs, deterministicRetryMs);
  return { sharedInitialization, clock, DeterministicStartupError };
}

function buildRecoveryForTest({ configuredUrl = false, initializeEngramServer }) {
  const body = extractFunctionBody("recoverImplicitEngramServer", "{\n  const generation");
  const factory = new Function("CONFIGURED_ENGRAM_URL", "initializeEngramServer", `
    let initializationGeneration = 1;
    let recoveredInitializationGeneration = 0;
    let recoveryFlight;
    function recoverImplicitEngramServer() {
      ${body}
    }
    return {
      recoverImplicitEngramServer,
      setGeneration: (generation) => { initializationGeneration = generation; },
    };
  `);
  return factory(configuredUrl ? "http://configured" : undefined, initializeEngramServer);
}

// A fake child process: an EventEmitter with the ChildProcess members the startup path
// touches, plus counters so a test can prove the child was released or killed.
function createFakeChild() {
  const child = new EventEmitter();
  child.unrefCalls = 0;
  child.killCalls = 0;
  child.unref = () => {
    child.unrefCalls += 1;
  };
  child.kill = () => {
    child.killCalls += 1;
    return true;
  };
  return child;
}

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

// Deadlines are absolute, so a test that must not time out gets a far one and a test that
// asserts the timeout gets a near one; neither depends on how loaded the runner is.
function deadlineIn(ms) {
  return Date.now() + ms;
}

function buildWaitForEngramReadinessForTest({ probeEngramHealth, pollMs = 5 }) {
  const factory = new Function(
    "probeEngramHealth",
    "ENGRAM_URL",
    "ENGRAM_STARTUP_POLL_MS",
    `
    const requireLocalHealthOwnership = () => {};
    function waitCancellable(ms, signal) {
      ${extractFunctionBody("waitCancellable", "{\n  return new Promise")}
    }
    async function waitForEngramReadiness(signal, deadline, expectedID = "") {
      ${extractFunctionBody("waitForEngramReadiness", "{\n  while (Date.now()")}
    }
    return waitForEngramReadiness;
    `,
  );
  return factory(async (...args) => ({ status: await probeEngramHealth(...args) }), "http://127.0.0.1:7437", pollMs);
}

function buildSpawnAndWaitForEngramForTest({ spawn, probeEngramHealth, pollMs = 5 }) {
  const spawnBody = extractFunctionBody("spawnAndWaitForEngram", "{\n  return new Promise")
    .replace("let proc: ChildProcess | undefined;", "let proc;")
    .replace("function settle(error?: Error): void {", "function settle(error) {")
    .replace("const onError = (error: Error): void =>", "const onError = (error) =>")
    .replace("const onExit = (code: number | null, signal: NodeJS.Signals | null): void =>", "const onExit = (code, signal) =>");
  const factory = new Function(
    "spawn",
    "probeEngramHealth",
    "ENGRAM_BIN",
    "ENGRAM_URL",
    "ENGRAM_STARTUP_POLL_MS",
    `
    const requireLocalHealthOwnership = () => {};
    function waitCancellable(ms, signal) {
      ${extractFunctionBody("waitCancellable", "{\n  return new Promise")}
    }
    async function waitForEngramReadiness(signal, deadline, expectedID = "") {
      ${extractFunctionBody("waitForEngramReadiness", "{\n  while (Date.now()")}
    }
    function stopAbandonedChild(proc) {
      ${extractFunctionBody("stopAbandonedChild", "{\n  if (proc === undefined) return;")}
    }
    function basename(path) {
      const index = Math.max(path.lastIndexOf("/"), path.lastIndexOf("\\\\"));
      return index === -1 ? path : path.slice(index + 1);
    }
    const SESSION_SCRATCH_NAME = /^(?:gp|ga)[A-Za-z0-9]{6}$/;
    function detachedServeEnv(env) {
      ${extractFunctionBody("detachedServeEnv", "{\n  // Opt into cloud autosync")}
    }
    function spawnAndWaitForEngram(deadline, expectedID = "") {
      ${spawnBody}
    }
    return spawnAndWaitForEngram;
    `,
  );
  return factory(spawn, async (...args) => ({ status: await probeEngramHealth(...args) }), "engram", "http://127.0.0.1:7437", pollMs);
}

function buildEnsureSessionForTest(engramFetch) {
  const body = extractFunctionBody("ensureSession", "{\n  const key")
    .replace("const body: SessionBody", "const body")
    .replace("let acknowledgement: unknown;", "let acknowledgement;");
  const provenanceBody = extractFunctionBody("captureProjectProvenance", "{\n  return {");
  const factory = new Function("knownSessions", "registeredSessionProjects", "sessionRegistrationsInFlight", "sessionRegistrationProjects", "sessionProjectConflict", "sessionProjectConflictFromResponse", "engramFetch", "project", "directory", `
    let detectedProjectEvidence;
    function captureProjectProvenance(cwd, target, detected = detectedProjectEvidence) {
      ${provenanceBody}
    }
    return async function ensureSession(sessionId, sessionProject = project, fetch = engramFetch, renew = false) {
      ${body}
    };
  `);
  const knownSessions = new Set();
  const registeredSessionProjects = new Map();
  const sessionRegistrationsInFlight = new Map();
  const sessionRegistrationProjects = new Map();
  const sessionProjectConflict = (sessionId, sessionProject) => {
    const ownerProject = registeredSessionProjects.get(sessionId) || sessionRegistrationProjects.get(sessionId);
    return ownerProject && ownerProject !== sessionProject ? new Error("session project conflict") : undefined;
  };
  return {
    ensureSession: factory(knownSessions, registeredSessionProjects, sessionRegistrationsInFlight, sessionRegistrationProjects, sessionProjectConflict, () => undefined, engramFetch, "engram", "/work/engram"),
    knownSessions,
  };
}

function buildProjectDetectionBoundaryForTest() {
  const safeProjectBody = extractFunctionBody("isSafeDetectedProject", "{\n  const candidate");
  const applyBody = extractFunctionBody("applyDetectedProject", "{\n  detectedProjectEvidence = detected;");
  const messageBody = extractFunctionBody("projectResolutionMessage", "{\n  const choices");
  const requireBody = extractFunctionBody("requireResolvedProject", "{\n  if (projectResolutionError)");
  const factory = new Function(`
    let project = "fallback-project";
    let detectedProjectEvidence;
    let projectResolutionError;
    let projectDetectionPending = false;
    function isSafeDetectedProject(detected) {
      ${safeProjectBody}
    }
    function applyDetectedProject(detected) {
      ${applyBody}
    }
    function projectResolutionMessage(detected, listChoices = false) {
      ${messageBody}
    }
    function requireResolvedProject() {
      ${requireBody}
    }
    const requests = [];
    function writeMemory() {
      requireResolvedProject();
      requests.push("/sessions", "/observations");
    }
    return {
      applyDetectedProject,
      writeMemory,
      requests,
      state: () => ({ project, projectResolutionError, projectDetectionPending }),
    };
  `);
  return factory();
}

function sessionCtx(id, sink) {
  return {
    sessionManager: { getSessionId: () => id },
    ui: { setStatus: (key, text) => sink.push([key, text]) },
  };
}

test("optional Engram environment values treat blank strings as unset without rewriting explicit values", () => {
  const optionalEnvironmentValue = buildOptionalEnvironmentValueForTest();

  for (const value of [undefined, "", " \t\n "]) {
    assert.equal(optionalEnvironmentValue(value), undefined);
    assert.equal(optionalEnvironmentValue(value) ?? "engram", "engram", "blank ENGRAM_BIN uses the default executable");
    assert.equal(Number.parseInt(optionalEnvironmentValue(value) ?? "7437", 10), 7437, "blank ENGRAM_PORT uses the default port");
    assert.equal(optionalEnvironmentValue(value), undefined, "blank ENGRAM_URL keeps its existing unset behavior");
  }

  assert.equal(optionalEnvironmentValue(" /custom/engram "), " /custom/engram ", "an explicit ENGRAM_BIN is preserved exactly");
  assert.equal(optionalEnvironmentValue("17437"), "17437", "an explicit ENGRAM_PORT remains authoritative");
  assert.equal(Number.parseInt(optionalEnvironmentValue("17437") ?? "7437", 10), 17437);
  assert.equal(optionalEnvironmentValue(" http://127.0.0.1:17437"), " http://127.0.0.1:17437", "an explicit ENGRAM_URL is preserved exactly");

  assert.match(source, /const ENGRAM_PORT = Number\.parseInt\(optionalEnvironmentValue\(process\.env\.ENGRAM_PORT\) \?\? "7437", 10\)/);
  assert.match(source, /const CONFIGURED_ENGRAM_URL = optionalEnvironmentValue\(process\.env\.ENGRAM_URL\);/);
  assert.match(source, /const ENGRAM_BIN = optionalEnvironmentValue\(process\.env\.ENGRAM_BIN\) \?\? "engram"/);
});

test("mem_session_summary accepts explicit project fallback", () => {
  assert.match(source, /mem_session_summary: Type\.Object\(\{[\s\S]*project: optionalString\("Optional project to use when automatic detection is unavailable"\)/);
  assert.match(source, /case "mem_session_summary":[\s\S]*if \(!requestedProject\) requireResolvedProject\(\);[\s\S]*await registeredSessionForWrite\(activeProject\)[\s\S]*session_id: summarySessionId[\s\S]*project: activeProject/);
  assert.match(source, /const registeredSessionForWrite = async \(sessionProject: string\) => \{[\s\S]*: registerEffectiveSession\(ctx, sessionProject, appendEntry, fetch\);/);
  assert.match(source, /async function registerEffectiveSession[\s\S]*return register\(runtimeID, canPersist, true\)/);
});

test("mem_save_prompt returns a prompt-scoped identity", () => {
  assert.match(source, /case "mem_save_prompt":[\s\S]*const response = await fetch<\{ id: number \}>\("\/prompts",/);
  assert.match(source, /case "mem_save_prompt":[\s\S]*return response \? \{ prompt_id: response\.id, status: "saved" \} : response;/);
});

test("mem_search exposes and forwards match_mode and all_projects", () => {
  assert.match(source, /mem_search: Type\.Object\(\{[\s\S]*all_projects: optionalBoolean\("Search across every project; when true project is ignored"\)/);
  assert.match(source, /mem_search: Type\.Object\(\{[\s\S]*match_mode: optionalString\("Match mode: omit for any term with the best full matches first; any for any term by relevance only; all when every term must match"\)/);
  assert.match(source, /case "mem_search":[\s\S]*if \(!params\.all_projects && !requestedProject\) requireResolvedProject\(\);[\s\S]*project: params\.all_projects \? undefined : activeProject[\s\S]*match_mode: params\.match_mode[\s\S]*all_projects: params\.all_projects/);
});

test("scope descriptions document values and unfiltered omission", () => {
  assert.match(source, /mem_search: Type\.Object\(\{[\s\S]*scope: optionalString\("Filter by scope: project, personal, or global\. Omit to apply no scope filter\."\)/);
  assert.match(source, /mem_save: Type\.Object\(\{[\s\S]*scope: optionalString\("Scope: project, personal, or global"\)/);
  assert.match(source, /mem_context: Type\.Object\(\{[\s\S]*scope: optionalString\("Filter observations by scope: project, personal, or global\. Omit to apply no scope filter\."\)/);
  assert.match(source, /mem_update: Type\.Object\(\{[\s\S]*scope: optionalString\("New scope: project, personal, or global"\)/);
});

test("project detection 404 falls back to local config or diagnostic", () => {
  assert.match(source, /function detectLocalConfigProject\(cwd: string\)/);
  assert.match(source, /project_name/);
  assert.match(source, /error\.status === 404[\s\S]*detectLocalConfigProject\(cwd\) \|\| projectCurrentUnsupportedError\(cwd\)/);
  assert.match(source, /does not support \/project\/current/);
});

test("unsafe detected projects do not reach session or memory writes", () => {
  for (const tool of ["mem_save", "mem_save_prompt", "mem_session_summary"]) {
    const start = source.indexOf(`case "${tool}":`);
    const next = source.indexOf('\n    case "', start + 1);
    const block = source.slice(start, next);
    assert.match(block, /if \(!requestedProject\) requireResolvedProject\(\);[\s\S]*await registeredSessionForWrite\(activeProject\)/);
    assert.ok(block.indexOf("requireResolvedProject()") < block.indexOf("await registeredSessionForWrite"), `${tool} must resolve project before registration`);
  }
  assert.match(source, /async function registerEffectiveSession[\s\S]*return register\(runtimeID, canPersist, true\)/);

  for (const detected of [
    undefined,
    { project: "unknown" },
    { project: "alpha", error_hint: "" },
    { project: "nested/project" },
    { project: "C:\\workspace" },
    { project: "safe\u0000name" },
  ]) {
    const boundary = buildProjectDetectionBoundaryForTest();
    assert.equal(boundary.applyDetectedProject(detected), false);
    assert.equal(boundary.state().project, "unknown");
    assert.throws(() => boundary.writeMemory());
    assert.deepEqual(boundary.requests, []);
  }
});

test("safe detected projects continue through session and memory writes", () => {
  for (const project of ["engram", "c:compiler"]) {
    const boundary = buildProjectDetectionBoundaryForTest();
    assert.equal(boundary.applyDetectedProject({ project }), true);
    assert.equal(boundary.state().project, project);
    boundary.writeMemory();
    assert.deepEqual(boundary.requests, ["/sessions", "/observations"]);
  }
});

test("ambiguous_project error maps to actionable status label, not generic 'error'", () => {
  // The status bar must NOT show the generic 'error' label for ambiguous project conditions.
  // Instead it should show an actionable label such as 'ambiguous project'.
  assert.match(source, /function errorStatusLabel\(/);
  // Verify the function maps ambiguous project messages to the actionable label
  assert.match(source, /ambiguous project/);
  // Verify executeMemoryTool uses errorStatusLabel instead of the bare 'error' string
  assert.match(source, /errorStatusLabel\(message\)/);
  // The bare '· error' hardcoded string should no longer be present in the catch block
  assert.doesNotMatch(source, /setStatus\?\.\("engram",\s*`🧠 \$\{project\} · error`\)/);
});

test("memory protocol declares gentle-engram as the Pi-native provider", () => {
  assert.match(source, /These instructions are injected by gentle-engram, the Pi-native memory provider/);
  assert.match(source, /Use the memory tools named in this section as the authoritative Pi memory contract/);
  assert.match(source, /Do not infer alternative Engram tool names from other integrations/);
});

test("memory protocol enforces the canonical topic workflow", () => {
  const workflowStart = source.indexOf("### CANONICAL TOPIC WORKFLOW");
  assert.notEqual(workflowStart, -1, "canonical topic workflow section missing");
  const nextHeading = source.indexOf("\n### ", workflowStart + 1);
  const workflow = source.slice(workflowStart, nextHeading);

  assert.match(workflow, /SEARCH first[\s\S]*mem_search/);
  assert.match(workflow, /READ in full[\s\S]*mem_get_observation/);
  assert.match(workflow, /search snippets are not enough/);
  assert.match(workflow, /SAME bounded topic[\s\S]*mem_update[\s\S]*by ID/);
  assert.match(workflow, /preserve every still-valid fact/);
  assert.match(workflow, /Record superseded facts as history/);
  assert.match(workflow, /Genuinely new topic[\s\S]*mem_save/);
  assert.match(workflow, /If the learning is already covered, write nothing/);
  assert.match(workflow, /Ambiguous identity or failed lookup[\s\S]*Do not blindly overwrite/);
  assert.match(workflow, /A failed read is not evidence of absence/);
  assert.match(workflow, /Never merge across projects or scopes/);
  assert.match(workflow, /hint, not proof of identity/);

  assert.doesNotMatch(workflow, /Call `mem_save` IMMEDIATELY/);
  assert.match(workflow, /verified knowledge that is durable and costly to reconstruct/);
  assert.match(workflow, /decisions with rationale[\s\S]*non-obvious root causes[\s\S]*real constraints/);
  assert.match(workflow, /Group related conclusions deliberately, not every task, response, or event/);
  assert.match(source, /Format for \\`mem_update\\`:/);
  assert.match(source, /expected_project[\s\S]*project that owns the observation/);
  assert.match(source, /full rewritten content including every still-valid fact/);
});

test("memory tool descriptions carry the canonical workflow guidance", () => {
  assert.match(source, /mem_search: Type\.Object\(\{[\s\S]*Search existing memories before saving; snippets are not enough to decide identity/);
  assert.match(source, /mem_get_observation: Type\.Object\(\{[\s\S]*Read in full before deciding identity or updating/);
  assert.match(source, /mem_save: Type\.Object\(\{[\s\S]*New topics only: search and read first; use mem_update for an existing topic/);
  assert.match(source, /mem_update: Type\.Object\(\{[\s\S]*Update an existing observation by ID; preserve still-valid facts and keep its topic_key/);
  assert.match(source, /mem_save: Type\.Object\(\{[\s\S]*Stable, deliberate topic key; reuse via mem_update rather than duplicating/);
  assert.match(source, /mem_update: Type\.Object\(\{[\s\S]*Keep the existing topic_key unless the topic itself changed/);
});

test("an inconclusive health probe still attempts the spawn", async () => {
  let probes = 0;
  let spawns = 0;
  let readinessWaits = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
    spawnAndWaitForEngram: async () => { spawns += 1; },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
  });

  await initializeEngramServer();
  assert.equal(probes, 1);
  assert.equal(spawns, 1, "no evidence of a live server means launch one, not wait for one");
  assert.equal(readinessWaits, 0, "the spawned child owns its readiness result");
});

test("an already-ready health endpoint neither spawns nor waits", async () => {
  let spawns = 0;
  let readinessWaits = 0;
  const expectedIDs = [];
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async (expectedID) => {
      expectedIDs.push(expectedID);
      return "ready";
    },
    spawnAndWaitForEngram: async () => { spawns += 1; },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
  });

  await initializeEngramServer();
  assert.equal(spawns, 0);
  assert.equal(readinessWaits, 0);
  assert.deepEqual(expectedIDs, ["00000000000000000000000000000000"], "the ready path must verify the local server identity");
});

test("instance-id command is bounded by the startup deadline", () => {
  let options;
  const bounded = buildLocalInstanceIDForTest({
    spawnSync: (_command, _args, received) => {
      options = received;
      return { status: 0, stdout: "00000000000000000000000000000000\n" };
    },
  });

  assert.equal(bounded(123), "00000000000000000000000000000000");
  assert.equal(options.timeout, 123);
  assert.match(source, /localInstanceID\(Math\.max\(1, deadline - Date\.now\(\)\)\)/);
});

test("instance-id resolution failures are deterministic startup failures", () => {
  class DeterministicStartupError extends Error {}
  const localInstanceID = buildLocalInstanceIDForTest({
    spawnSync: () => ({ status: 1, stdout: "", stderr: "Error: unknown command \"instance-id\" for \"engram\"" }),
    DeterministicStartupError,
  });

  let failure;
  try {
    localInstanceID();
  } catch (error) {
    failure = error;
  }
  assert.ok(failure instanceof DeterministicStartupError, "identity-resolution failures must be deterministic startup failures");
  assert.match(failure.message, /predates v2\.0\.0-rc\.11/);
});

test("instance-id resolution failure wording distinguishes an old binary from a missing one", () => {
  const instanceIDFailureMessage = buildInstanceIDFailureMessageForTest();

  assert.equal(
    instanceIDFailureMessage({ status: 1, stdout: "", stderr: "Error: unknown command \"instance-id\" for \"engram\"" }),
    `The Engram binary "engram" does not support "instance-id" and predates v2.0.0-rc.11. Upgrade the binary, or point ENGRAM_BIN at the current one.`,
  );
  assert.equal(
    instanceIDFailureMessage({ status: null, stdout: "", error: Object.assign(new Error("spawn engram ENOENT"), { code: "ENOENT" }) }),
    `The Engram binary "engram" could not be found. Install Engram, or point ENGRAM_BIN at the current binary.`,
  );

  const etimedout = { status: null, stdout: "", stderr: "", signal: "SIGTERM", error: Object.assign(new Error("spawn engram ETIMEDOUT"), { code: "ETIMEDOUT" }) };
  assert.match(
    instanceIDFailureMessage(etimedout),
    /did not answer "instance-id" within the startup timeout/,
  );
  assert.doesNotMatch(instanceIDFailureMessage(etimedout), /predates v2\.0\.0-rc\.11/);

  const eacces = { status: null, stdout: "", stderr: "", error: Object.assign(new Error("spawn engram EACCES"), { code: "EACCES" }) };
  assert.match(
    instanceIDFailureMessage(eacces),
    /could not be started \(spawn error EACCES\)/,
  );
  assert.doesNotMatch(instanceIDFailureMessage(eacces), /predates v2\.0\.0-rc\.11/);

  const locked = { status: 2, stdout: "", stderr: "Error: database is locked\n" };
  assert.match(
    instanceIDFailureMessage(locked),
    /failed to resolve its instance id \(exit 2\)/,
  );
  assert.doesNotMatch(instanceIDFailureMessage(locked), /predates v2\.0\.0-rc\.11/);
});

test("the legacy guidance message interpolates both versions with the approved wording", () => {
  const legacyEngramServerMessage = buildLegacyEngramServerMessageForTest({
    engramUrl: "http://127.0.0.1:7437",
    serverVersion: "1.20.0",
    localEngramVersion: () => "1.20.0",
  });

  assert.equal(
    legacyEngramServerMessage(),
    "Engram server at http://127.0.0.1:7437 predates instance identity (server 1.20.0, CLI 1.20.0). An older Engram left running by the upgrade is the likely cause: stop it and start the current binary. Nothing is terminated automatically and memory retries on its own. If nothing was upgraded recently, treat this port as occupied by an unrelated process.",
  );
});

test("the legacy guidance message degrades unreportable versions to unknown", () => {
  const legacyEngramServerMessage = buildLegacyEngramServerMessageForTest({
    engramUrl: "http://127.0.0.1:7437",
    serverVersion: "unknown",
    localEngramVersion: () => "unknown",
  });

  assert.equal(
    legacyEngramServerMessage(),
    "Engram server at http://127.0.0.1:7437 predates instance identity (server unknown, CLI unknown). An older Engram left running by the upgrade is the likely cause: stop it and start the current binary. Nothing is terminated automatically and memory retries on its own. If nothing was upgraded recently, treat this port as occupied by an unrelated process.",
  );
});

test("the CLI version probe is bounded and degrades to unknown instead of failing", () => {
  const results = [
    { status: 0, stdout: "2.0.0-rc.11\n" },
    { status: 1, stdout: "" },
    { status: 0, stdout: "   \n" },
  ];
  const optionsSeen = [];
  const localEngramVersion = buildLocalEngramVersionForTest({
    spawnSync: (_command, _args, options) => {
      optionsSeen.push(options.timeout);
      return results[optionsSeen.length - 1];
    },
  });

  assert.equal(localEngramVersion(), "2.0.0-rc.11");
  assert.equal(localEngramVersion(), "unknown", "a non-zero version probe degrades to unknown");
  assert.equal(localEngramVersion(), "unknown", "a blank version output degrades to unknown");
  assert.deepEqual(optionsSeen, [2000, 2000, 2000], "the version probe stays on a short fixed timeout");
});

test("a legacy server fails closed without spawning or waiting", async () => {
  let spawns = 0;
  let readinessWaits = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "legacy",
    spawnAndWaitForEngram: async () => { spawns += 1; },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
    legacyMessage: "legacy guidance message",
  });

  await assert.rejects(initializeEngramServer(), /legacy guidance message/);
  assert.equal(spawns, 0, "a legacy server is never replaced by a spawn");
  assert.equal(readinessWaits, 0, "a legacy server is never waited on");
});

test("a foreign server carries probe evidence and fails closed", async () => {
  let spawns = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "foreign",
    spawnAndWaitForEngram: async () => { spawns += 1; },
  });

  const failure = await initializeEngramServer().then(
    () => null,
    (error) => error,
  );
  assert.ok(failure instanceof initializeEngramServer.deterministicStartupError, "ownership mismatch is a deterministic failure");
  assert.deepEqual(failure.evidence, {
    localInstanceID: "00000000000000000000000000000000",
    remoteInstanceID: "ffffffffffffffffffffffffffffffff",
    localVersion: "unknown", remoteVersion: "unknown",
  });
  assert.equal(spawns, 0, "a foreign server is never replaced by a spawn");
});

test("normalization preserves typed ownership evidence without text classification", () => {
  class ForeignOwnershipError extends Error {
    constructor(evidence, message) { super(message); this.evidence = evidence; }
  }
  const normalize = new Function("ForeignOwnershipError", "ENGRAM_URL", `
    const diagnosticTool = "mem_doctor";
    class RuntimeContractError extends Error {}
    class EngramUnavailableError extends Error {}
    return function normalizeInitializationError(error) {
      ${extractFunctionBody("normalizeInitializationError", "{\n  const message")}
    };
  `)(ForeignOwnershipError, "http://127.0.0.1:7437");
  const evidence = { localInstanceID: "local", remoteInstanceID: "remote", localVersion: "unknown", remoteVersion: "2.0.0" };
  const normalized = normalize(new ForeignOwnershipError(evidence, "ownership mismatch"));
  assert.ok(normalized instanceof ForeignOwnershipError);
  assert.strictEqual(normalized.evidence, evidence, "normalization retains the same evidence object");
  assert.match(normalized.message, /could not initialize/);
  assert.match(normalized.message, /ENGRAM_URL\/ENGRAM_PORT\/ENGRAM_BIN/);
  assert.ok(!(normalize(new Error("ownership mismatch")) instanceof ForeignOwnershipError), "prose alone cannot authorize fallback");
});

test("an inconclusive probe falls back to an already-starting server when our child loses the port", async () => {
  let readinessWaits = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "indeterminate",
    spawnAndWaitForEngram: async () => { throw new Error("Engram server exited before readiness (code 1)"); },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
  });

  await initializeEngramServer();
  assert.equal(readinessWaits, 1, "an inconclusive probe leaves room for another instance to be coming up");
});

test("an inconclusive probe reports the child failure when nothing becomes ready", async () => {
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "indeterminate",
    spawnAndWaitForEngram: async () => { throw new Error("Engram server exited before readiness (code 1)"); },
    waitForEngramReadiness: async () => { throw new Error("did not become ready before startup timeout"); },
  });

  await assert.rejects(initializeEngramServer(), /exited before readiness/, "the spawn failure is the actionable one");
});

test("a generic connection-refused health error is a definitive refusal", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => { throw new Error("connection refused"); },
    isTimeoutError: () => false,
  });

  assert.equal(await probeEngramHealth(), "refused");
});

test("a nested ECONNREFUSED health error is a definitive refusal", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => {
      throw Object.assign(new TypeError("fetch failed"), { cause: { code: "ECONNREFUSED" } });
    },
    isTimeoutError: () => false,
  });

  assert.equal(await probeEngramHealth(), "refused");
});

test("an aggregate of per-address ECONNREFUSED errors is a definitive refusal", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => {
      // What Node actually rejects with for a refused localhost that resolves to both ::1
      // and 127.0.0.1: the code lives on the per-address errors, not on the cause itself.
      const aggregate = new AggregateError([
        Object.assign(new Error("connect ECONNREFUSED ::1:7437"), { code: "ECONNREFUSED" }),
        Object.assign(new Error("connect ECONNREFUSED 127.0.0.1:7437"), { code: "ECONNREFUSED" }),
      ], "");
      throw Object.assign(new TypeError("fetch failed"), { cause: aggregate });
    },
    isTimeoutError: () => false,
  });

  assert.equal(await probeEngramHealth(), "refused");
});

test("the refusal classifier matches what Node actually rejects with on a closed port", async () => {
  // Exercises the real rejection shape rather than a hand-written stand-in for it: Node wraps
  // the refusal in a `cause`, and neither the message nor the code is where the outer error is.
  const port = await new Promise((resolve, reject) => {
    const probe = createServer();
    probe.once("error", reject);
    probe.listen(0, "127.0.0.1", () => {
      const { port: chosen } = probe.address();
      probe.close(() => resolve(chosen));
    });
  });
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: () => globalThis.fetch(`http://127.0.0.1:${port}/health`, { signal: AbortSignal.timeout(2000) }),
    isTimeoutError: (candidate) => candidate instanceof Error && (candidate.name === "TimeoutError" || candidate.name === "AbortError"),
  });

  assert.equal(await probeEngramHealth(), "refused");
});

test("an inherited ECONNREFUSED code on the cause is a definitive refusal", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => {
      // A cause whose `code` comes from its prototype has no own `code` key, so an
      // own-property check would misread a plain refusal as inconclusive.
      throw Object.assign(new TypeError("fetch failed"), { cause: Object.create({ code: "ECONNREFUSED" }) });
    },
    isTimeoutError: () => false,
  });

  assert.equal(await probeEngramHealth(), "refused");
});

test("timeout-shaped health errors remain indeterminate", async () => {
  for (const error of [
    Object.assign(new Error("timed out"), { name: "TimeoutError" }),
    Object.assign(new Error("aborted"), { name: "AbortError" }),
    new Error("request timeout"),
  ]) {
    const probeEngramHealth = buildProbeEngramHealthForTest({
      fetch: async () => { throw error; },
      isTimeoutError: (candidate) => candidate instanceof Error && (candidate.name === "TimeoutError" || candidate.name === "AbortError"),
    });
    assert.equal(await probeEngramHealth(), "indeterminate");
  }
});

test("the identity probe classifies matching, foreign, legacy, and identity-missing servers", async () => {
  const id = "00000000000000000000000000000000";
  const cases = [
    { body: { status: "ok", version: "2.0.0", instance_id: id }, expectedID: id, expected: "ready" },
    { body: { status: "ok", version: "2.0.0", instance_id: "ffffffffffffffffffffffffffffffff" }, expectedID: id, expected: "foreign" },
    { body: { status: "ok", service: "engram", version: "1.20.0" }, expectedID: id, expected: "legacy" },
    { body: { status: "ok", service: "engram", version: "2.0.0-rc.10" }, expectedID: id, expected: "legacy" },
    { body: { status: "ok", version: "2.0.0-rc.11" }, expectedID: id, expected: "identity_missing" },
    { body: { status: "ok", version: "2.0.0" }, expectedID: id, expected: "identity_missing" },
    { body: { status: "ok", version: "later" }, expectedID: id, expected: "identity_missing" },
    { body: { status: "ok", instance_id: "" }, expectedID: id, expected: "identity_missing" },
    { body: { status: "ok", instance_id: id }, expectedID: "", expected: "ready" },
    { body: { status: "ok" }, expectedID: "", expected: "ready" },
  ];
  for (const { body, expectedID, expected } of cases) {
    const probeEngramHealth = buildProbeEngramHealthForTest({
      fetch: async () => ({ ok: true, async json() { return body; } }),
      isTimeoutError: () => false,
    });
    assert.equal(await probeEngramHealth(expectedID), expected, `instance_id=${JSON.stringify(body.instance_id)} expectedID="${expectedID}"`);
  }
});

test("the identity probe records the server version for the legacy guidance message", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => ({ ok: true, async json() { return { status: "ok", version: "1.20.0" }; } }),
    isTimeoutError: () => false,
  });

  await probeEngramHealth("00000000000000000000000000000000");
  assert.equal(probeEngramHealth.serverVersion(), "1.20.0");
});

test("a /health body without a usable version degrades the recorded server version to unknown", async () => {
  const probeEngramHealth = buildProbeEngramHealthForTest({
    fetch: async () => ({ ok: true, async json() { return { status: "ok" }; } }),
    isTimeoutError: () => false,
  });

  await probeEngramHealth("00000000000000000000000000000000");
  assert.equal(probeEngramHealth.serverVersion(), "unknown");
});

test("a definitive refusal spawns once and awaits spawned-server readiness", async () => {
  let spawns = 0;
  let readinessWaits = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "refused",
    spawnAndWaitForEngram: async () => { spawns += 1; },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
  });

  await initializeEngramServer();
  assert.equal(spawns, 1);
  assert.equal(readinessWaits, 0, "the spawned child owns its readiness result");
});

test("a child error or bind-collision exit is a terminal initialization failure", async () => {
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "refused",
    spawnAndWaitForEngram: async () => { throw new Error("Engram server exited before readiness (code 1)"); },
    waitForEngramReadiness: async () => assert.fail("a failed child must not fall through to readiness"),
  });

  await assert.rejects(initializeEngramServer(), /exited before readiness/);
});

test("concurrent initialization callers share one startup and its terminal result", async () => {
  const { sharedInitialization } = buildSharedInitializationForTest();
  let starts = 0;
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  const start = async () => {
    starts += 1;
    await gate;
  };

  const first = sharedInitialization(start);
  const second = sharedInitialization(start);
  assert.strictEqual(first, second);
  assert.equal(starts, 1);
  release();
  await Promise.all([first, second]);
});

test("ENGRAM_URL bypasses Pi readiness and automatic spawn", async () => {
  let spawns = 0;
  let probes = 0;
  let readinessWaits = 0;
  const initializeEngramServer = buildInitializeEngramServerForTest({
    configuredUrl: true,
    probeEngramHealth: async () => { probes += 1; return "refused"; },
    spawnAndWaitForEngram: async () => { spawns += 1; },
    waitForEngramReadiness: async () => { readinessWaits += 1; },
  });

  await initializeEngramServer();
  assert.equal(spawns, 0);
  assert.equal(probes, 0);
  assert.equal(readinessWaits, 0);
});

test("mid-session recovery shares one flight per initialization generation", async () => {
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  let restarts = 0;
  const recovery = buildRecoveryForTest({
    initializeEngramServer: async () => {
      restarts += 1;
      await gate;
    },
  });

  const first = recovery.recoverImplicitEngramServer();
  const second = recovery.recoverImplicitEngramServer();
  assert.strictEqual(first, second, "concurrent callers share the recovery flight");
  assert.equal(restarts, 1);
  release();
  assert.equal(await first, true);
  assert.equal(await recovery.recoverImplicitEngramServer(), false, "a generation gets one bounded recovery");

  recovery.setGeneration(2);
  assert.equal(await recovery.recoverImplicitEngramServer(), true, "a newer initialization does not reuse a stale flight");
  assert.equal(restarts, 2);
});

test("mid-session recovery never manages an explicit ENGRAM_URL", async () => {
  let restarts = 0;
  const recovery = buildRecoveryForTest({
    configuredUrl: true,
    initializeEngramServer: async () => { restarts += 1; },
  });

  assert.equal(await recovery.recoverImplicitEngramServer(), false);
  assert.equal(restarts, 0);
});

test("a child that reaches readiness is released to keep running, never killed", async () => {
  const child = createFakeChild();
  let probes = 0;
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      queueMicrotask(() => child.emit("spawn"));
      return child;
    },
    probeEngramHealth: async () => {
      probes += 1;
      return probes >= 2 ? "ready" : "indeterminate";
    },
  });

  await spawnAndWaitForEngram(deadlineIn(30_000));

  assert.equal(child.unrefCalls, 1, "a ready child is released from the event loop");
  assert.equal(child.killCalls, 0, "the server we just started must survive initialization");
  const probesAtReadiness = probes;
  await delay(60);
  assert.equal(probes, probesAtReadiness, "readiness stops the health poll");
});

test("a child that errors before readiness is killed and stops health polling", async () => {
  const child = createFakeChild();
  let probes = 0;
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      queueMicrotask(() => child.emit("spawn"));
      return child;
    },
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
  });

  const pending = spawnAndWaitForEngram(deadlineIn(30_000));
  await delay(20);
  child.emit("error", new Error("spawn ENOENT"));

  await assert.rejects(pending, /failed before readiness/);
  assert.equal(child.killCalls, 1, "the error path does not abandon a live child");
  assert.equal(child.unrefCalls, 1, "the error path releases the child");
  const probesAtRejection = probes;
  await delay(60);
  assert.equal(probes, probesAtRejection, "the error path cancels the health poll");
});

test("a child that exits before readiness is released and stops health polling", async () => {
  const child = createFakeChild();
  let probes = 0;
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      queueMicrotask(() => child.emit("spawn"));
      return child;
    },
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
  });

  const pending = spawnAndWaitForEngram(deadlineIn(30_000));
  await delay(20);
  child.emit("exit", 1, null);

  await assert.rejects(pending, /exited before readiness \(code 1/);
  assert.equal(child.unrefCalls, 1, "the exit path releases the child");
  const probesAtRejection = probes;
  await delay(60);
  assert.equal(probes, probesAtRejection, "the exit path cancels the health poll");
});

test("a startup timeout kills the child instead of leaving it running", async () => {
  const child = createFakeChild();
  let probes = 0;
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      queueMicrotask(() => child.emit("spawn"));
      return child;
    },
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
    pollMs: 5,
  });

  await assert.rejects(spawnAndWaitForEngram(deadlineIn(60)), /did not become ready before startup timeout/);
  assert.equal(child.killCalls, 1, "a child we gave up on is not left running detached");
  assert.equal(child.unrefCalls, 1, "the timeout path releases the child");
  const probesAtTimeout = probes;
  await delay(60);
  assert.equal(probes, probesAtTimeout, "the timeout path cancels the health poll");
});

test("a child that cannot be spawned rejects without leaving a health poll running", async () => {
  let probes = 0;
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      throw new Error("EACCES");
    },
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
  });

  await assert.rejects(spawnAndWaitForEngram(deadlineIn(30_000)), /EACCES/);
  await delay(60);
  assert.equal(probes, 0, "a child that never spawned never starts a health poll");
});

test("repeated failed initializations do not accumulate live children", async () => {
  const children = [];
  const spawnAndWaitForEngram = buildSpawnAndWaitForEngramForTest({
    spawn: () => {
      const child = createFakeChild();
      children.push(child);
      queueMicrotask(() => {
        child.emit("spawn");
        // A server that starts and then never answers /health: the readiness budget, not the
        // child, is what ends the attempt — exactly the shape that leaked orphans.
      });
      return child;
    },
    probeEngramHealth: async () => "indeterminate",
    pollMs: 5,
  });
  const initializeEngramServer = buildInitializeEngramServerForTest({
    probeEngramHealth: async () => "refused",
    spawnAndWaitForEngram,
    waitForEngramReadiness: async () => assert.fail("a definitive refusal has no phantom server to wait for"),
    timeoutMs: 40,
  });
  const { sharedInitialization, clock } = buildSharedInitializationForTest();

  for (let attempt = 0; attempt < 25; attempt += 1) {
    await assert.rejects(sharedInitialization(() => initializeEngramServer()));
  }
  assert.equal(children.length, 1, "a hot retry loop must not spawn a child per call");

  clock.now += 5000;
  await assert.rejects(sharedInitialization(() => initializeEngramServer()));
  assert.equal(children.length, 2, "once the backoff expires the startup is attempted again");

  for (const child of children) {
    assert.equal(child.killCalls, 1, "every abandoned child is killed, not left detached");
  }
});

test("aborting the readiness wait cancels the health poll immediately", async () => {
  let probes = 0;
  const waitForEngramReadiness = buildWaitForEngramReadinessForTest({
    probeEngramHealth: async () => {
      probes += 1;
      return "indeterminate";
    },
    pollMs: 5,
  });

  const controller = new AbortController();
  const pending = waitForEngramReadiness(controller.signal, deadlineIn(30_000));
  await delay(20);
  controller.abort();

  await assert.rejects(pending, /cancelled/);
  const probesAtAbort = probes;
  await delay(60);
  assert.equal(probes, probesAtAbort, "an aborted readiness wait issues no further probes");
});

test("a failing startup backs off instead of re-running on every caller", async () => {
  const { sharedInitialization } = buildSharedInitializationForTest({ retryBaseMs: 1000, retryMaxMs: 60000 });
  let starts = 0;
  const start = async () => {
    starts += 1;
    throw new Error("did not become ready before startup timeout");
  };

  for (let call = 0; call < 20; call += 1) {
    await assert.rejects(sharedInitialization(start), /did not become ready/);
  }

  assert.equal(starts, 1, "callers inside the backoff window replay the failure instead of paying the budget");
});

test("the startup backoff expires so a transient failure is still retried", async () => {
  const { sharedInitialization, clock } = buildSharedInitializationForTest({ retryBaseMs: 1000, retryMaxMs: 60000 });
  let starts = 0;
  const start = async () => {
    starts += 1;
    if (starts === 1) throw new Error("did not become ready before startup timeout");
  };

  await assert.rejects(sharedInitialization(start));
  assert.equal(starts, 1);

  clock.now += 1000;
  await sharedInitialization(start);
  assert.equal(starts, 2, "a transient failure recovers once its backoff window closes");

  await sharedInitialization(start);
  assert.equal(starts, 2, "a successful startup is cached, not re-run");
});

test("the startup backoff grows with consecutive failures and stays capped", async () => {
  const { sharedInitialization, clock } = buildSharedInitializationForTest({ retryBaseMs: 1000, retryMaxMs: 4000 });
  const start = async () => {
    throw new Error("did not become ready before startup timeout");
  };
  const attemptAt = async (advanceMs) => {
    clock.now += advanceMs;
    let ran = false;
    await assert.rejects(sharedInitialization(async () => {
      ran = true;
      await start();
    }));
    return ran;
  };

  assert.equal(await attemptAt(0), true, "the first failure runs the startup");
  assert.equal(await attemptAt(999), false, "still inside the 1000ms window");
  assert.equal(await attemptAt(1), true, "the 1000ms window has closed");
  assert.equal(await attemptAt(1999), false, "the second failure doubled the window to 2000ms");
  assert.equal(await attemptAt(1), true);
  assert.equal(await attemptAt(3999), false, "the third failure doubled the window to 4000ms");
  assert.equal(await attemptAt(1), true);
  assert.equal(await attemptAt(3999), false, "the window is capped at 4000ms, it does not keep doubling");
  assert.equal(await attemptAt(1), true);
});

test("a deterministic startup failure rechecks on a fixed 5s cadence that never grows", async () => {
  const { sharedInitialization, clock, DeterministicStartupError } = buildSharedInitializationForTest();
  let starts = 0;
  const start = async () => {
    starts += 1;
    throw new DeterministicStartupError("Engram server ownership mismatch at http://127.0.0.1:7437");
  };

  await assert.rejects(sharedInitialization(start));
  assert.equal(starts, 1);

  clock.now += 4999;
  await assert.rejects(sharedInitialization(start), /ownership mismatch/);
  assert.equal(starts, 1, "inside the fixed window the failure is replayed, not re-run");

  clock.now += 1;
  await assert.rejects(sharedInitialization(start));
  assert.equal(starts, 2, "the fixed window opens at exactly 5000ms");

  clock.now += 5000;
  await assert.rejects(sharedInitialization(start));
  assert.equal(starts, 3, "consecutive deterministic failures never grow the window");
});

test("self-heal observing the expected identity clears the startup retry window", async () => {
  let clears = 0;
  let statusText;
  const { scheduleEngramSelfHeal } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => true,
    clearStartupRetryWindow: () => { clears += 1; },
  });
  scheduleEngramSelfHeal({ ui: { setStatus: (_key, text) => { statusText = text; } } });
  await flush();

  assert.equal(clears, 1, "a confirmed recovery reconnects the next tool call immediately");
  assert.equal(statusText, "🧠 healed-project · ready", "the stale status label is replaced by the ready label");
});

test("self-heal that never observes the server does not clear the startup retry window", async () => {
  let clears = 0;
  const { scheduleEngramSelfHeal, isInFlight } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => false,
    maxAttempts: 2,
    clearStartupRetryWindow: () => { clears += 1; },
  });
  scheduleEngramSelfHeal({ ui: { setStatus: () => {} } });
  await flush();

  assert.equal(isInFlight(), false);
  assert.equal(clears, 0, "only an observed recovery may shorten the recheck");
});

test("native tool fetches retry transient HTTP startup failures", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls += 1;
    if (calls < 3) throw new Error("connection refused");
    return {
      ok: true,
      async json() {
        return { status: "ok" };
      },
    };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest();
    assert.deepEqual(await engramFetch("/health"), { status: "ok" });
    assert.equal(calls, 3);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("native tool fetch backs off exponentially and attaches a per-request timeout", async () => {
  const originalFetch = globalThis.fetch;
  const originalAbortSignalTimeout = AbortSignal.timeout;
  const waits = [];
  let observedTimeoutMs;
  AbortSignal.timeout = (ms) => {
    observedTimeoutMs = ms;
    return originalAbortSignalTimeout(ms);
  };
  let calls = 0;
  globalThis.fetch = async () => {
    calls += 1;
    if (calls < 3) throw new Error("connection refused");
    return {
      ok: true,
      async json() {
        return { status: "ok" };
      },
    };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest({
      wait: (ms) => {
        waits.push(ms);
        return Promise.resolve();
      },
      backoffBaseMs: 150,
    });
    assert.deepEqual(await engramFetch("/health"), { status: "ok" });
    assert.equal(calls, 3);
    assert.deepEqual(waits, [150, 300]);
    assert.equal(observedTimeoutMs, 10000);
  } finally {
    globalThis.fetch = originalFetch;
    AbortSignal.timeout = originalAbortSignalTimeout;
  }
});

test("Pi tool cancellation composes with the native request timeout", async () => {
  const originalFetch = globalThis.fetch;
  const callbackSignal = new AbortController().signal;
  const timeoutSignal = new AbortController().signal;
  let timeoutMs;
  let composedSignals;
  let requestSignal;
  const abortSignal = {
    timeout(ms) {
      timeoutMs = ms;
      return timeoutSignal;
    },
    any(signals) {
      composedSignals = signals;
      return { kind: "combined" };
    },
  };
  globalThis.fetch = async (_url, init) => {
    requestSignal = init?.signal;
    return { ok: true, async json() { return { status: "ok" }; } };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest({ abortSignal });
    assert.deepEqual(await engramFetch("/health", { signal: callbackSignal }), { status: "ok" });
    assert.equal(timeoutMs, 10000, "the production read timeout remains active");
    assert.deepEqual(composedSignals, [timeoutSignal, callbackSignal]);
    assert.deepEqual(requestSignal, { kind: "combined" });
    assert.match(source, /async execute\(_toolCallId, params, signal, _onUpdate, ctx\)[\s\S]*executeMemoryTool\(toolName, params as Record<string, unknown>, ctx as MemoryToolContext, signal, pi\.appendEntry\?\.bind\(pi\)\)/);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("a native request without a Pi signal keeps timeout-only behavior", async () => {
  const originalFetch = globalThis.fetch;
  const timeoutSignal = new AbortController().signal;
  let timeoutMs;
  let anyCalls = 0;
  let requestSignal;
  const abortSignal = {
    timeout(ms) {
      timeoutMs = ms;
      return timeoutSignal;
    },
    any() {
      anyCalls += 1;
      return new AbortController().signal;
    },
  };
  globalThis.fetch = async (_url, init) => {
    requestSignal = init?.signal;
    return { ok: true, async json() { return { status: "ok" }; } };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest({ abortSignal });
    assert.deepEqual(await engramFetch("/health"), { status: "ok" });
    assert.equal(timeoutMs, 10000, "the production read timeout remains active");
    assert.equal(anyCalls, 0, "a request without Pi cancellation must not compose signals");
    assert.equal(requestSignal, timeoutSignal);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("Pi cancellation aborts a held native HTTP request before it can return a late result", async () => {
  const { createServer } = await import("node:http");
  let markRequestStarted;
  let markRequestAborted;
  const requestStarted = new Promise((resolve) => { markRequestStarted = resolve; });
  const requestAborted = new Promise((resolve) => { markRequestAborted = resolve; });
  const server = createServer((request) => {
    markRequestStarted();
    request.once("aborted", markRequestAborted);
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  const controller = new AbortController();
  const { engramFetch } = buildEngramFetchForTest({
    url: `http://127.0.0.1:${port}`,
  });

  try {
    const pending = engramFetch("/held", { signal: controller.signal });
    // A request that fails before dispatch must fail this test, not hang the file.
    await Promise.race([requestStarted, pending]);
    controller.abort();
    await assert.rejects(pending, (error) => error?.name === "AbortError");
    await requestAborted;
  } finally {
    await new Promise((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
  }
});

test("Pi cancellation stops awaiting execution preflight without cancelling shared initialization", async () => {
  const awaitWithAbort = buildAwaitWithAbortForTest();
  const controller = new AbortController();
  let resolveShared;
  let sharedSettled = false;
  const sharedInitialization = new Promise((resolve) => {
    resolveShared = () => {
      sharedSettled = true;
      resolve();
    };
  });

  const waiting = awaitWithAbort(sharedInitialization, controller.signal);
  controller.abort();
  await assert.rejects(waiting, /cancelled/);
  assert.equal(sharedSettled, false, "cancelling one tool call must not cancel shared initialization");
  resolveShared();
  await sharedInitialization;

  assert.match(source, /await awaitWithAbort\(initOnce\(ctx\.cwd\), signal\);[\s\S]*await refreshProjectDetection\(ctx\.cwd, engramFetch, signal\);/);
  assert.match(source, /async function detectServerProject[\s\S]*fetch<CurrentProjectResponse>\([^\n]*\{ signal \}\)[\s\S]*await awaitWithAbort\(wait\(200\), signal\)/);
});

test("cancelling initialization, project detection, or active memory work propagates without an outage status or recovery", async () => {
  for (const stage of ["initialization", "project detection", "active memory work"]) {
    const awaitWithAbort = buildAwaitWithAbortForTest();
    const controller = new AbortController();
    const statuses = [];
    let release;
    let entered;
    let recoveries = 0;
    const blocked = new Promise((resolve) => { release = resolve; });
    const enterStage = new Promise((resolve) => { entered = resolve; });
    const executeMemoryTool = buildExecuteMemoryToolForTest({
      awaitWithAbort,
      initOnce: () => {
        if (stage === "initialization") {
          entered();
          return blocked;
        }
        return Promise.resolve();
      },
      refreshProjectDetection: async (_cwd, _fetch, signal) => {
        if (stage === "project detection") {
          entered();
          return awaitWithAbort(blocked, signal);
        }
      },
      callMemoryTool: () => {
        if (stage === "active memory work") {
          entered();
          return blocked;
        }
        return Promise.resolve({});
      },
      scheduleEngramSelfHeal: () => { recoveries += 1; },
    });

    const execution = executeMemoryTool("mem_search", {}, { ...sessionCtx("session", statuses), cwd: "/work" }, controller.signal);
    await enterStage;
    controller.abort();

    await assert.rejects(execution, /cancelled/);
    release();
    await blocked;
    await flush();
    assert.equal(statuses.some(([, text]) => text?.includes("error")), false, `${stage} cancellation must not show an error status`);
    assert.equal(recoveries, 0, `${stage} cancellation must not schedule recovery`);
  }
  assert.match(source, /catch \(error\) \{\s*if \(signal\?\.aborted\) throw error;/);
});

test("a rejected compatibility flow reports its error without scheduling a health probe", async () => {
  const statuses = [];
  let recoveries = 0;
  const executeMemoryTool = buildExecuteMemoryToolForTest({
    awaitWithAbort: buildAwaitWithAbortForTest(),
    initOnce: async () => {},
    refreshProjectDetection: async () => {},
    callMemoryTool: async () => { throw new Error("root resume compatibility rejected"); },
    scheduleEngramSelfHeal: () => { recoveries += 1; },
  });

  const result = await executeMemoryTool("mem_search", {}, { ...sessionCtx("session", statuses), cwd: "/work" });

  assert.equal(result.isError, true);
  assert.equal(result.details.error, "root resume compatibility rejected");
  assert.deepEqual(statuses, [["engram", "🧠 engram · mem_search…"], ["engram", "🧠 engram · error"]]);
  assert.equal(recoveries, 0);
});

test("a typed reachability failure still schedules self-heal", async () => {
  const statuses = [];
  let recoveries = 0;
  let unreachable;
  const executeMemoryTool = buildExecuteMemoryToolForTest({
    awaitWithAbort: buildAwaitWithAbortForTest(),
    initOnce: async () => {},
    refreshProjectDetection: async () => {},
    callMemoryTool: async () => { throw unreachable; },
    scheduleEngramSelfHeal: () => { recoveries += 1; },
  });
  unreachable = executeMemoryTool.reachabilityError();

  const result = await executeMemoryTool("mem_search", {}, { ...sessionCtx("session", statuses), cwd: "/work" });

  assert.equal(result.isError, true);
  assert.equal(recoveries, 1);
});

// Adapter-level execution of production bodies, not SDK/child-process integration.
// Only the owned startup acknowledgement is simulated; real recovery does not qualify
// metadata itself, so it must not recursively await the current qualification flight.
async function controlledOwnedQualification(incompatible = false) {
  const factory = new Function("runtimeContractIdentity", "runtimeContractID", "RuntimeContractMismatchError", "contract", "incompatible", stripTypeScriptTypes(`function build() {
    const coreProfile = false, diagnosticTool = "mem_doctor";
    let ENGRAM_URL = "http://retired.invalid", ownedToken = "synthetic-old";
    const SESSION_OWNED = true, SERVER_MODE = "session-owned", CONFIGURED_HTTP_TOKEN = "", CONFIGURED_ENGRAM_URL = undefined;
    let localEngramInstanceID = contract.instance_id;
    let acceptedRuntimeQualification, runtimeQualificationFlight;
    let initializationGeneration = 1, recoveredInitializationGeneration = 0, recoveryFlight;
    const ENGRAM_WRITE_TIMEOUT_MS = 3000;
    class DeterministicStartupError extends Error {}
    class RuntimeContractError extends DeterministicStartupError {}
    class EngramUnavailableError extends Error {}
    const effectiveTransportToken = () => SESSION_OWNED ? ownedToken : CONFIGURED_HTTP_TOKEN;
    function transportHeaders(json = false) { ${extractFunctionBody("transportHeaders", "{\n  if (SERVER_MODE")} }
    function runtimeContractFailure(reason) { ${extractFunctionBody("runtimeContractFailure", "{\n  return")} }
    function throwIfAborted(signal) { ${extractFunctionBody("throwIfAborted", "{\n  if (!signal")} }
    function awaitWithAbort(promise, signal) { ${extractFunctionBody("awaitWithAbort", "{\n  if (!signal")} }
    function isConnectionRefusedError(error) { return error?.code === "ECONNREFUSED"; }
    let refuse = false, recoveries = 0;
    const requests = [];
    async function fetch(url, init) {
      requests.push([url, new Headers(init.headers).get("authorization")]);
      if (refuse) { refuse = false; throw Object.assign(new Error("connection refused"), { code: "ECONNREFUSED" }); }
      return Response.json(contract);
    }
    async function initializeEngramServer() {
      // Model startOwnedTransportOnce's acknowledged fresh endpoint/token and instance.
      recoveries++;
      ENGRAM_URL = "http://replacement.invalid";
      ownedToken = "synthetic-new";
      localEngramInstanceID = contract.instance_id;
    }
    function recoverImplicitEngramServer() { ${extractFunctionBody("recoverImplicitEngramServer", "{\n  const generation")} }
    async function ensureRuntimeQualification(signal, startupDeadline) { ${extractFunctionBody("ensureRuntimeQualification", "{\n  throwIfAborted")} }
    return async () => {
      await ensureRuntimeQualification();
      if (incompatible) contract.operations = {};
      else refuse = true;
      let result = "qualified";
      try { await ensureRuntimeQualification(); } catch (error) { result = error.message; }
      return { requests, result, recoveries };
    };
  }`) + "\nreturn build();");
  return factory(runtimeContractIdentity, runtimeContractID, RuntimeContractMismatchError, fixtureContract(), incompatible)();
}

test("controlled owned qualification preserves the production mismatch diagnostic", async () => {
  const observed = await controlledOwnedQualification(true);
  assert.match(observed.result, /readable but incompatible contract/);
  assert.match(observed.result, /missing operations:/);
  assert.equal(observed.recoveries, 0);
});

test("controlled owned qualification retries a coherent current transport after refusal", async () => {
  const observed = await controlledOwnedQualification();
  assert.deepEqual(observed.requests, [
    ["http://retired.invalid/runtime-contract", "Bearer synthetic-old"],
    ["http://retired.invalid/runtime-contract", "Bearer synthetic-old"],
    ["http://replacement.invalid/runtime-contract", "Bearer synthetic-new"],
  ], "new private credentials must never be sent to the retired endpoint");
  assert.equal(observed.recoveries, 1);
  assert.equal(observed.result, "qualified", "same-instance acknowledged owned recovery stays usable");
});

test("already-cancelled preflight observes a later shared initialization rejection", async () => {
  const awaitWithAbort = buildAwaitWithAbortForTest();
  const controller = new AbortController();
  controller.abort();
  let rejectShared;
  const sharedInitialization = new Promise((_, reject) => {
    rejectShared = reject;
  });
  const waiting = awaitWithAbort(sharedInitialization, controller.signal);

  await assert.rejects(waiting, /cancelled/);
  rejectShared(new Error("shared startup failed"));
  await flush();

  assert.match(source, /if \(signal\.aborted\) \{\s*void promise\.then\(/);
  assert.match(source, /const data = await awaitWithAbort\(callMemoryTool\(toolName, params, ctx, transport\.fetch, appendEntry, transport\.transportFailure, endInvocation\), signal\);/);
});

test("transport policies bound read, doctor and registration retries independently of writes", () => {
  assert.match(source, /const ENGRAM_WRITE_TIMEOUT_MS = 3000;/);
  assert.match(source, /const ENGRAM_READ_TIMEOUT_MS = 10000;/);
  assert.match(source, /const ENGRAM_DOCTOR_TIMEOUT_MS = 15000;/);
  assert.match(source, /const ENGRAM_SESSION_REGISTRATION_TIMEOUT_MS = 5000;/);
  assert.match(source, /const ENGRAM_READ_MAX_ATTEMPTS = 3;/);
  assert.match(source, /const ENGRAM_SESSION_REGISTRATION_MAX_ATTEMPTS = 2;/);
  assert.match(source, /return \{ operation: "write", timeoutMs: ENGRAM_WRITE_TIMEOUT_MS, maxAttempts: 1, replaySafe: false \};/);
});

test("full doctor returns a report that takes longer than the filtered deadline", async () => {
  const originalFetch = globalThis.fetch;
  const deadlines = [];
  const waits = [];
  const report = { status: "blocked", checks: [{ key: "storage", status: "error" }] };
  globalThis.fetch = async (_url, init) => {
    deadlines.push(init.signal);
    return { status: 200, ok: true, async json() {
      if (init.signal <= 33000) throw new DOMException("deadline", "TimeoutError");
      return report;
    } };
  };

  try {
    const { engramFetchResult } = buildEngramFetchForTest({
      wait: async (ms) => { waits.push(ms); },
      abortSignal: { timeout: (ms) => ms },
    });
    assert.deepEqual(await engramFetchResult("/doctor?project=fixture"), { data: report });
    assert.deepEqual(deadlines, [45000]);
    assert.deepEqual(waits, []);
  } finally { globalThis.fetch = originalFetch; }
});

test("full doctor stops after one bounded GET when the server stalls", async () => {
  const originalFetch = globalThis.fetch;
  const deadlines = [];
  const waits = [];
  globalThis.fetch = async (_url, init) => {
    deadlines.push(init.signal);
    throw new DOMException("deadline", "TimeoutError");
  };

  try {
    const { engramFetchResult } = buildEngramFetchForTest({
      wait: async (ms) => { waits.push(ms); },
      abortSignal: { timeout: (ms) => ms },
    });
    assert.deepEqual(await engramFetchResult("/doctor?project=fixture&check=%20"), {
      data: null, transportFailure: { operation: "doctor", outcome: "timed_out", timeoutMs: 45000 },
    });
    assert.deepEqual(deadlines, [45000]);
    assert.deepEqual(waits, []);
  } finally { globalThis.fetch = originalFetch; }
});

test("full doctor does not redispatch after connection refusal and recovery", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  let recoveries = 0;
  globalThis.fetch = async () => {
    calls++;
    if (calls === 1) throw new Error("connection refused");
    return Response.json({ status: "ok" });
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest({
      recover: async () => { recoveries++; return true; },
    });
    await assert.rejects(() => engramFetchResult("/doctor"), /could not reach the Engram HTTP server/);
    assert.equal(calls, 1);
    assert.equal(recoveries, 1);
  } finally { globalThis.fetch = originalFetch; }
});

test("doctor body timeout retries within policy and preserves a successful second response", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  const waits = [];
  globalThis.fetch = async () => {
    calls++;
    return { status: 200, ok: true, async json() {
      if (calls === 1) throw new DOMException("deadline", "TimeoutError");
      return { status: "healthy" };
    } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest({ wait: async (ms) => waits.push(ms) });
    assert.deepEqual(await engramFetchResult("/doctor?project=fixture&check=storage"), { data: { status: "healthy" } });
    assert.equal(calls, 2);
    assert.deepEqual(waits, [150]);
  } finally { globalThis.fetch = originalFetch; }
});

test("generic GET body timeout exhausts three read attempts at 10000ms", async () => {
  const originalFetch = globalThis.fetch;
  const timeouts = [];
  const waits = [];
  globalThis.fetch = async (_url, init) => {
    timeouts.push(init.signal);
    return { status: 200, ok: true, async json() { throw new DOMException("deadline", "TimeoutError"); } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest({
      wait: async (ms) => { waits.push(ms); },
      abortSignal: { timeout: (ms) => ms },
    });
    assert.deepEqual(await engramFetchResult("/observations"), {
      data: null,
      transportFailure: { operation: "read", outcome: "timed_out", timeoutMs: 10000 },
    });
    assert.deepEqual(timeouts, [10000, 10000, 10000]);
    assert.deepEqual(waits, [150, 300]);
  } finally { globalThis.fetch = originalFetch; }
});

test("read body timeout exhausts exactly three attempts; registration body timeout retries only twice", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    return { status: 200, ok: true, async json() { throw new DOMException("deadline", "TimeoutError"); } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest({ wait: async () => {} });
    assert.deepEqual(await engramFetchResult("/doctor?project=fixture&check=storage"), { data: null, transportFailure: { operation: "doctor", outcome: "timed_out", timeoutMs: 15000 } });
    assert.equal(calls, 3);
    assert.deepEqual(await engramFetchResult("/sessions", { method: "POST" }), { data: null, transportFailure: { operation: "session-registration", outcome: "unknown", timeoutMs: 5000 } });
    assert.equal(calls, 5);
    assert.deepEqual(await engramFetchResult("/observations", { method: "POST" }), { data: null, transportFailure: { operation: "write", outcome: "unknown", timeoutMs: 3000 } });
    assert.equal(calls, 6);
  } finally { globalThis.fetch = originalFetch; }
});

test("non-success response retains known HTTP status when its body times out", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    return { status: 503, ok: false, async json() { throw new DOMException("deadline", "TimeoutError"); } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    await assert.rejects(() => engramFetchResult("/doctor?project=fixture&check=storage"), (error) => error.name === "EngramHttpError" && error.status === 503);
    await assert.rejects(() => engramFetchResult("/observations", { method: "POST" }), (error) => error.name === "EngramHttpError" && error.status === 503);
    assert.equal(calls, 2, "known HTTP errors must not be retried or called unknown");
  } finally { globalThis.fetch = originalFetch; }
});

test("a terminated successful write body is unknown without replay; safe reads retry", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    return { status: 200, ok: true, async json() { throw new TypeError("terminated", { cause: Object.assign(new Error("socket closed"), { code: "UND_ERR_SOCKET" }) }); } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest({ wait: async () => {} });
    assert.deepEqual(await engramFetchResult("/observations", { method: "POST" }), {
      data: null, transportFailure: { operation: "write", outcome: "unknown", timeoutMs: 3000 },
    });
    assert.equal(calls, 1, "an acknowledged write must never be replayed");
    await assert.rejects(() => engramFetchResult("/observations"), /could not reach the Engram HTTP server/);
    assert.equal(calls, 4, "read-body socket failures should exhaust the bounded retry policy");
  } finally { globalThis.fetch = originalFetch; }
});

test("a truncated successful write body may be committed even when JSON parsing throws SyntaxError", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    return { status: 200, ok: true, async json() { throw new SyntaxError("Unexpected end of JSON input"); } };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    assert.deepEqual(await engramFetchResult("/observations", { method: "POST" }), {
      data: null, transportFailure: { operation: "write", outcome: "unknown", timeoutMs: 3000 },
    });
    assert.equal(calls, 1);
    await assert.rejects(() => engramFetchResult("/observations"), SyntaxError, "malformed reads remain parse errors");
    assert.equal(calls, 2);
    const { engramFetchResult: registrationFetch } = buildEngramFetchForTest({ wait: async () => {} });
    assert.deepEqual(await registrationFetch("/sessions", { method: "POST" }), {
      data: null, transportFailure: { operation: "session-registration", outcome: "unknown", timeoutMs: 5000 },
    });
    assert.equal(calls, 4, "idempotent registration retries exactly once after truncated JSON");
  } finally { globalThis.fetch = originalFetch; }
});

test("caller abort propagates instead of being classified as transport timeout", async () => {
  const originalFetch = globalThis.fetch;
  const controller = new AbortController();
  globalThis.fetch = async (_url, init) => new Promise((_resolve, reject) => {
    // Qualification can yield before dispatch; match fetch's pre-aborted rejection.
    if (init.signal.aborted) {
      reject(init.signal.reason);
      return;
    }
    init.signal.addEventListener("abort", () => reject(init.signal.reason), { once: true });
  });
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    const pending = engramFetchResult("/observations", { method: "POST", body: { title: "t" }, signal: controller.signal });
    controller.abort(new DOMException("caller cancelled", "AbortError"));
    await assert.rejects(pending, /caller cancelled/);
  } finally { globalThis.fetch = originalFetch; }
});

test("safe reads and doctor retry timeouts, while socket failures leave writes unknown", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    const error = new Error("timeout"); error.name = "TimeoutError"; throw error;
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    for (const [path, operation] of [["/observations", "read"], ["/doctor?project=fixture&check=storage", "doctor"]]) {
      calls = 0;
      assert.deepEqual(await engramFetchResult(path), { data: null, transportFailure: { operation, outcome: "timed_out", timeoutMs: operation === "doctor" ? 15000 : 10000 } });
      assert.equal(calls, 3);
    }
    globalThis.fetch = async () => { calls++; throw new TypeError("fetch failed", { cause: Object.assign(new Error("reset"), { code: "ECONNRESET" }) }); };
    calls = 0;
    assert.deepEqual(await engramFetchResult("/observations", { method: "POST" }), { data: null, transportFailure: { operation: "write", outcome: "unknown", timeoutMs: 3000 } });
    assert.equal(calls, 1);
  } finally { globalThis.fetch = originalFetch; }
});

test("definite pre-dispatch failures are not mislabeled as committed writes", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    throw new TypeError("fetch failed", { cause: Object.assign(new Error("lookup failed"), { code: "ENOTFOUND" }) });
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    await assert.rejects(() => engramFetchResult("/observations", { method: "POST" }), /could not reach/);
    assert.equal(calls, 1);
  } finally { globalThis.fetch = originalFetch; }
});

test("session registration retries only the idempotent request", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    if (calls === 1) { const error = new Error("timeout"); error.name = "TimeoutError"; throw error; }
    return { status: 200, ok: true, json: async () => ({ status: "created" }) };
  };
  try {
    const { engramFetchResult } = buildEngramFetchForTest();
    assert.deepEqual(await engramFetchResult("/sessions", { method: "POST" }), { data: { status: "created" } });
    assert.equal(calls, 2);
  } finally { globalThis.fetch = originalFetch; }
});

test("a timed-out write is not re-sent, so a slow-but-applied mem_save cannot be duplicated", async () => {
  const originalFetch = globalThis.fetch;
  const sentBodies = [];
  globalThis.fetch = async (_url, init) => {
    sentBodies.push(init?.body);
    const timeout = new Error("The operation was aborted due to timeout");
    timeout.name = "TimeoutError";
    throw timeout;
  };
  try {
    const { engramFetch } = buildEngramFetchForTest();
    assert.equal(await engramFetch("/observations", { method: "POST", body: { title: "t" } }), null);
    assert.equal(sentBodies.length, 1, "a timeout must not re-send a non-idempotent write");
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("a timeout resolves to null like any other failure, so callers keep their fallthrough", async () => {
  // engramFetch's return contract must NOT change: ensureSession and ~20 other call sites
  // rely on the null fallthrough, and throwing here once aborted a mem_save before the
  // observation write was ever attempted.
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => {
    const timeout = new Error("The operation was aborted due to timeout");
    timeout.name = "TimeoutError";
    throw timeout;
  };
  try {
    const { engramFetch, engramFetchResult } = buildEngramFetchForTest();
    assert.equal(await engramFetch("/sessions", { method: "POST", body: { id: "s" } }), null);
    assert.deepEqual(await engramFetchResult("/sessions", { method: "POST", body: { id: "s" } }), { data: null, transportFailure: { operation: "session-registration", outcome: "unknown", timeoutMs: 5000 } });
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("an unsafe write connection failure reports the generic unavailable error", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls += 1;
    throw new Error("connection refused");
  };
  try {
    const { engramFetch } = buildEngramFetchForTest();
    await assert.rejects(() => engramFetch("/observations", { method: "POST", body: { title: "t" } }), /could not reach/);
    assert.equal(calls, 1, "an unsafe write is sent once before reporting the failure");
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("the tool layer distinguishes uncertain writes from safe reads and registration", () => {
  const factory = new Function("ENGRAM_URL", `const diagnosticTool = "mem_doctor"; return function unreachableMessage(failure) {
    ${extractFunctionBody("unreachableMessage", "{\n  if (failure")}
  };`);
  const unreachableMessage = factory("http://127.0.0.1:7437");
  const write = unreachableMessage({ operation: "write", outcome: "unknown", timeoutMs: 1000 });
  assert.match(write, /outcome is unknown/);
  assert.match(write, /do NOT blindly retry/);
  assert.match(write, /mem_search using match_mode: "all" and distinctive words from its content/);
  const registration = unreachableMessage({ operation: "session-registration", outcome: "unknown", timeoutMs: 5000 });
  assert.match(registration, /No memory write was sent/);
  assert.doesNotMatch(registration, /do NOT blindly retry/);
  for (const operation of ["read", "doctor"]) {
    const read = unreachableMessage({ operation, outcome: "timed_out", timeoutMs: 10000 });
    assert.match(read, /bounded read policy was exhausted/);
    assert.doesNotMatch(read, /outcome is unknown/);
  }
  assert.match(unreachableMessage(undefined), /could not reach the Engram HTTP server/);
});

test("session registration requires acknowledgement and failed acknowledgement remains retryable", async () => {
  let calls = 0;
  const { ensureSession, knownSessions } = buildEnsureSessionForTest(async () => {
    calls += 1;
    return calls === 1 ? null : { status: "created" };
  });

  await assert.rejects(ensureSession("runtime"), /could not confirm session registration/);
  assert.equal(knownSessions.has("engram:runtime"), false);
  await ensureSession("runtime");
  assert.equal(knownSessions.has("engram:runtime"), true);
  await ensureSession("runtime");
  assert.equal(calls, 2);
});

test("renewal bypasses the acknowledged session short-circuit while coalescing in-flight work", async () => {
  let releaseRenewal;
  const renewal = new Promise((resolve) => { releaseRenewal = resolve; });
  let calls = 0;
  const { ensureSession, knownSessions } = buildEnsureSessionForTest(async () => {
    calls += 1;
    if (calls === 2) await renewal;
    return { status: "created" };
  });

  await ensureSession("runtime");
  assert.equal(knownSessions.has("engram:runtime"), true, "initial registration stays cached for identity ownership");

  const firstRenewal = ensureSession("runtime", "engram", undefined, true);
  await Promise.resolve();
  const secondRenewal = ensureSession("runtime", "engram", undefined, true);
  assert.equal(calls, 2, "parallel renewal requests share one POST /sessions");

  releaseRenewal();
  await Promise.all([firstRenewal, secondRenewal]);
  await ensureSession("runtime", "engram", undefined, true);
  assert.equal(calls, 3, "a later activity renews the cached runtime session");
});

test("session compaction strictly registers before forwarding its summary", () => {
  const compactStart = source.indexOf('pi.on("session_compact"');
  const compactEnd = source.indexOf('\n  pi.on("before_agent_start"', compactStart);
  assert.notEqual(compactStart, -1, "session_compact handler not found");
  assert.notEqual(compactEnd, -1, "session_compact handler end not found");
  const compactHandler = source.slice(compactStart, compactEnd);

  const registration = compactHandler.indexOf("await registerEffectiveSession(");
  const summaryPost = compactHandler.indexOf("await archiveCompactionSummary(effectiveID, summary, sessionId, observed);");
  assert.notEqual(registration, -1, "session_compact must await strict session registration");
  assert.notEqual(summaryPost, -1, "session_compact summary post not found");
  assert.ok(registration < summaryPost, "strict registration must precede summary forwarding");
  assert.doesNotMatch(compactHandler, /ensureSessionBestEffort/, "session_compact must not hide registration failure");
  assert.match(source, /async function registerEffectiveSession[\s\S]*return register\(runtimeID, canPersist, true\)/);
  assert.match(source, /async function archiveCompactionSummary[\s\S]*engramFetchResult\("\/observations"/);
});

test("session compaction never captures or reads stale Pi context", () => {
  const compactStart = source.indexOf('pi.on("session_compact"');
  const compactEnd = source.indexOf('\n  pi.on("before_agent_start"', compactStart);
  assert.notEqual(compactStart, -1, "session_compact handler not found");
  assert.notEqual(compactEnd, -1, "session_compact handler end not found");

  const compactHandler = source.slice(compactStart, compactEnd);
  assert.doesNotMatch(compactHandler, /\bctx\b/, "session_compact must not capture or access stale Pi context");
});

test("four session-attributed writes ignore model session_id and require the Pi runtime ID", () => {
  for (const tool of ["mem_save", "mem_save_prompt", "mem_session_summary", "mem_capture_passive"]) {
    const schema = source.match(new RegExp(`${tool}: Type\\.Object\\(\\{([\\s\\S]*?)\\n  \\}\\),`));
    assert.ok(schema, `${tool} schema not found`);
    assert.doesNotMatch(schema[1], /session_id:/, `${tool} must not invite model-supplied session identity`);
  }
  assert.match(source, /function requireRuntimeSessionID/);
  assert.match(source, /ctx\.sessionManager\.getSessionId\(\)/);
  assert.match(source, /Pi runtime session ID is unavailable/);
  assert.doesNotMatch(source, /const activeSessionId = String\(params\.session_id/);
  assert.doesNotMatch(source, /manual-save-\$\{requestedProject\}/);
});

test("a timeout on the session leg does not mislabel an unrelated failure on the write leg", async () => {
  // mem_save issues two fetches. If /sessions times out and /observations then fails for an
  // unrelated reason, the write genuinely never reached the server — telling the agent it
  // "may already have been applied" would suppress a retry that is both safe and necessary.
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    if (new URL(url).pathname === "/sessions") {
      const timeout = new Error("The operation was aborted due to timeout");
      timeout.name = "TimeoutError";
      throw timeout;
    }
    throw new Error("connection refused");
  };
  try {
    const { engramFetch, engramFetchResult } = buildEngramFetchForTest();
    assert.deepEqual(
      await engramFetchResult("/sessions", { method: "POST", body: { id: "s" } }),
      { data: null, transportFailure: { operation: "session-registration", outcome: "unknown", timeoutMs: 5000 } },
    );
    await assert.rejects(
      () => engramFetch("/observations", { method: "POST", body: { title: "t" } }),
      /could not reach/,
    );
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("isTimeoutError matches what Node actually rejects with on a real AbortSignal.timeout", async () => {
  // Pins the runtime contract the whole no-retry-on-timeout guarantee depends on: if Node
  // ever stopped rejecting with an Error named TimeoutError, detection would silently fall
  // through to the retry path and reactivate the duplicate-write bug.
  const { createServer } = await import("node:http");
  const server = createServer(() => {});
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address();
  const factory = new Function(`
    return function isTimeoutError(error) {
      ${extractFunctionBody("isTimeoutError", "{\n  return error instanceof Error")}
    };
  `);
  const isTimeoutError = factory();
  try {
    await fetch(`http://127.0.0.1:${port}/health`, { signal: AbortSignal.timeout(150) });
    assert.fail("the hung server should have triggered the timeout");
  } catch (error) {
    assert.equal(isTimeoutError(error), true, `unrecognized timeout rejection: ${error.name}`);
  } finally {
    server.close();
  }
});

test("unsafe writes do not retry after a connection failure", async () => {
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = async () => {
    calls += 1;
    if (calls < 3) throw new Error("connection refused");
    return {
      ok: true,
      async json() {
        return { status: "ok" };
      },
    };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest();
    await assert.rejects(() => engramFetch("/observations", { method: "POST", body: { title: "t" } }), /could not reach/);
    assert.equal(calls, 1, "a write without an idempotency contract is never replayed");
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("a mid-session local refusal restarts once and replays a safe read", async () => {
  const originalFetch = globalThis.fetch;
  let fetches = 0;
  let recoveries = 0;
  globalThis.fetch = async () => {
    fetches += 1;
    if (fetches <= 3) throw new Error("connection refused");
    return { ok: true, async json() { return { observations: [] }; } };
  };
  try {
    const { engramFetch } = buildEngramFetchForTest({
      wait: () => Promise.resolve(),
      recover: async () => { recoveries += 1; return true; },
    });
    assert.deepEqual(await engramFetch("/search?q=recovered"), { observations: [] });
    assert.equal(recoveries, 1, "the failed initialized generation gets one recovery attempt");
    assert.equal(fetches, 4, "the safe read is replayed only after recovery reports readiness");
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("self-heal restores the ready engram status once the server becomes reachable again", async () => {
  const statusCalls = [];
  const ctx = { ui: { setStatus: (key, text) => statusCalls.push([key, text]) } };
  const { scheduleEngramSelfHeal, isInFlight } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => true,
  });
  scheduleEngramSelfHeal(ctx);
  assert.equal(isInFlight(), true);
  await flush();
  assert.deepEqual(statusCalls, [["engram", "🧠 healed-project · ready"]]);
  assert.equal(isInFlight(), false);
});

test("self-heal does not start a second probe while one is already in flight", async () => {
  let isEngramRunningCalls = 0;
  const { scheduleEngramSelfHeal, isInFlight } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => {
      isEngramRunningCalls += 1;
      return isEngramRunningCalls >= 2;
    },
  });
  const ctx = { ui: { setStatus: () => {} } };
  scheduleEngramSelfHeal(ctx);
  scheduleEngramSelfHeal(ctx);
  await flush();
  assert.equal(isEngramRunningCalls, 2);
  assert.equal(isInFlight(), false);
});

test("self-heal restores the ready status on every session that observed the outage", async () => {
  const sessionA = [];
  const sessionB = [];
  const { scheduleEngramSelfHeal } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => true,
  });
  scheduleEngramSelfHeal({ ui: { setStatus: (key, text) => sessionA.push([key, text]) } });
  scheduleEngramSelfHeal({ ui: { setStatus: (key, text) => sessionB.push([key, text]) } });
  await flush();
  assert.deepEqual(sessionA, [["engram", "🧠 healed-project · ready"]]);
  assert.deepEqual(sessionB, [["engram", "🧠 healed-project · ready"]], "second session must not keep a stale error label");
});

test("a session that shuts down mid-outage is dropped instead of having its dead UI touched", async () => {
  const alive = [];
  const shutDown = [];
  const { scheduleEngramSelfHeal, forgetSelfHealContext, trackedCount } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => true,
  });
  scheduleEngramSelfHeal(sessionCtx("session-alive", alive));
  scheduleEngramSelfHeal(sessionCtx("session-gone", shutDown));
  forgetSelfHealContext("session-gone");
  await flush();
  assert.deepEqual(alive, [["engram", "🧠 healed-project · ready"]]);
  assert.deepEqual(shutDown, [], "a shut-down session must not have its status touched");
});

test("repeated failures in one session are tracked once, not accumulated per tool call", async () => {
  const sink = [];
  const { scheduleEngramSelfHeal, trackedCount } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => false,
    maxAttempts: 1,
  });
  scheduleEngramSelfHeal(sessionCtx("session-a", sink));
  scheduleEngramSelfHeal(sessionCtx("session-a", sink));
  scheduleEngramSelfHeal(sessionCtx("session-a", sink));
  assert.equal(trackedCount(), 1, "one session must occupy one slot regardless of failure count");
});

test("self-heal gives up after exhausting its attempt budget without clearing the status", async () => {
  const statusCalls = [];
  const ctx = { ui: { setStatus: (key, text) => statusCalls.push([key, text]) } };
  const { scheduleEngramSelfHeal, isInFlight } = buildScheduleEngramSelfHealForTest({
    waitUnref: () => Promise.resolve(),
    isEngramRunning: async () => false,
    maxAttempts: 2,
  });
  scheduleEngramSelfHeal(ctx);
  await flush();
  assert.deepEqual(statusCalls, []);
  assert.equal(isInFlight(), false);
});

test("only typed reachability failures schedule self-heal", () => {
  assert.match(source, /return failure !== undefined \|\| error instanceof EngramUnavailableError;/);
  assert.match(source, /if \(shouldScheduleEngramSelfHeal\(error, failure\)\) scheduleEngramSelfHeal\(ctx\);/);
});

test("waitUnref schedules a background timer that does not keep the process alive", async () => {
  const body = extractFunctionBody("waitUnref", "{\n  return new Promise");
  const factory = new Function(`
    return function waitUnref(ms) {
      ${body}
    };
  `);
  const waitUnref = factory();

  const originalSetTimeout = globalThis.setTimeout;
  let unrefCalled = false;
  globalThis.setTimeout = (fn, ms) => {
    const timer = originalSetTimeout(fn, ms);
    const originalUnref = timer.unref.bind(timer);
    timer.unref = () => {
      unrefCalled = true;
      return originalUnref();
    };
    return timer;
  };
  try {
    await waitUnref(0);
    assert.equal(unrefCalled, true);
  } finally {
    globalThis.setTimeout = originalSetTimeout;
  }
});

test("native tool fetch preserves HTTP error status", async () => {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => ({
    ok: false,
    status: 503,
    async json() {
      return { error: "server warming up" };
    },
  });
  try {
    const { engramFetch } = buildEngramFetchForTest();
    await assert.rejects(
      () => engramFetch("/search"),
      (error) => error.name === "EngramHttpError" && error.status === 503 && error.message === "server warming up",
    );
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("native tool unavailable error names the Pi-native HTTP path", () => {
  assert.match(source, /gentle-engram could not reach the Engram HTTP server/);
  assert.match(source, /Pi-native mem_\* tools are registered/);
  assert.match(source, /const diagnosticTool = coreProfile .* "mem_doctor"/);
  assert.match(source, /Run \$\{diagnosticTool\} or restart Engram/);
});

test("mem_review is registered as a Pi-native executable memory tool", () => {
  assert.ok(JSON.parse(readFileSync(new URL("../runtime-contract.json", import.meta.url), "utf8")).operations.mem_review);
  assert.match(source, /mem_review: Type\.Object\(\{[\s\S]*action: Type\.String\(\{ description: "Action: list \| mark_reviewed" \}\)/);
  assert.match(source, /mem_review: Type\.Object\(\{[\s\S]*project: optionalString\("Optional project selector: filters list and scopes mark_reviewed; list remains global when omitted"\)/);
  assert.doesNotMatch(source, /project: optionalString\("Optional project filter for action=list"\)/);
  assert.match(source, /mem_review: Type\.Object\(\{[\s\S]*observation_id: optionalNumber\("Observation id for action=mark_reviewed"\)/);
  assert.match(source, /mem_review: Type\.Object\(\{[\s\S]*id: optionalNumber\("Alias for observation_id"\)/);
  assert.match(source, /case "mem_review":[\s\S]*action === "list"[\s\S]*fetch\(`\/review\$\{queryString\(\{ project: requestedProject, limit: params\.limit, all_projects: requestedProject \? undefined : true \}\)\}`\)/);
  assert.match(source, /case "mem_review":[\s\S]*action === "mark_reviewed"[\s\S]*if \(!requestedProject\) requireResolvedProject\(\);[\s\S]*fetch\(`\/review\/mark_reviewed\$\{queryString\(\{ project: activeProject \}\)\}`/);
  assert.match(source, /case "mem_review":[\s\S]*body: \{ observation_id: params\.observation_id \|\| params\.id \}/);
  assert.match(source, /for \(const toolName of ENGRAM_TOOL_NAMES\)[\s\S]*executeMemoryTool\(toolName/);
});

test("mem_stats explicitly requests its global aggregate contract", () => {
  assert.match(source, /case "mem_stats":[\s\S]*fetch\(`\/stats\$\{queryString\(\{ all_projects: true \}\)\}`\)/);
});

test("background diagnostics remain safe when formatting or delivery fails", () => {
  const body = extractFunctionBody("warnEngramFailure", "{\n  try");
  const stderr = [];
  const warn = new Function("process", "redactPrivateTags", "redactUrlPath", `
    return function(path, error, ctx) { ${body} };
  `)({ stderr: { write: (text) => stderr.push(text) } }, (text) => text.replace(/<private>.*?<\/private>/g, "[REDACTED]"), (path) => path);
  const notifications = [];
  warn("/prompts", new Error("hidden <private>secret</private>"), {
    hasUI: true, ui: { notify: (...args) => notifications.push(args) },
  });
  assert.deepEqual(notifications, [["[engram] background capture to /prompts failed: hidden [REDACTED]", "warning"]]);
  assert.doesNotThrow(() => warn("/prompts", { toString() { throw new Error("format failed"); } }));
  assert.doesNotThrow(() => warn("/prompts", "failure", { hasUI: true, ui: {} }));
  assert.equal(stderr.length, 0);
});

test("concurrent owned startups share one in-flight start so no child is orphaned", async () => {
  const body = extractFunctionBody("startOwnedTransport", "{\n  ownedStart");
  let starts = 0;
  let release;
  const startOwnedTransport = new Function("startOwnedTransportOnce", `
    let ownedStart;
    return function startOwnedTransport() {
      ${body}
    };
  `)(() => {
    starts += 1;
    return new Promise((resolve) => { release = resolve; });
  });
  const first = startOwnedTransport();
  const second = startOwnedTransport();
  assert.equal(starts, 1, "a second caller during startup must not spawn another child");
  release();
  await Promise.all([first, second]);
  const restart = startOwnedTransport();
  assert.equal(starts, 2, "a finished start does not block a later restart");
  release();
  await restart;
});

test("the detached serve spawn does not hand the session scratch temp to the server", () => {
  const start = source.indexOf('proc = spawn(ENGRAM_BIN, ["serve"]');
  assert.notEqual(start, -1, "detached serve spawn not found");
  const call = source.slice(start, source.indexOf("});", start));
  assert.match(call, /env: detachedServeEnv\(process\.env\)/);
  assert.doesNotMatch(call, /\.\.\.process\.env/);
  assert.match(source, /const SESSION_SCRATCH_NAME = \/\^\(\?:gp\|ga\)\[A-Za-z0-9\]\{6\}\$\//);
});

test("the injected protocol names the one tool that derives a topic_key (#2525)", () => {
  const protocol = source.split("### CANONICAL TOPIC WORKFLOW")[1].split("### NATIVE SESSION ATTRIBUTION")[0];
  assert.match(protocol, /mem_suggest_topic_key/, "step 4 must name the tool that produces a canonical topic_key");
  assert.match(protocol, /never invents one/, "the protocol must state that a save does not invent a key");
  const saveSchema = source.split("mem_save: Type.Object({")[1].split("\n  }),")[0];
  assert.match(saveSchema, /topic_key: optionalString\("[^"]*mem_suggest_topic_key/, "the mem_save schema must name the derivation path");
});
