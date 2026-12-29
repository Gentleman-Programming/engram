import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { test } from "node:test";
import { importPluginFromSandbox, withPluginSandbox } from "./plugin-sandbox.mjs";

test("core registers six local tools and checks the exact contract before timeline reads", async t => {
  const expected = JSON.parse(await readFile(new URL("../core-http-v1.json", import.meta.url), "utf8"));
  const previous = { ...process.env };
  const original = globalThis.fetch;
  t.after(() => {
    globalThis.fetch = original;
    for (const key of ["ENGRAM_PROFILE","ENGRAM_URL","ENGRAM_SERVER_MODE"]) {
      if (previous[key] === undefined) delete process.env[key];
      else process.env[key] = previous[key];
    }
  });
  process.env.ENGRAM_PROFILE = "core";
  process.env.ENGRAM_URL = "http://127.0.0.1:17437";
  delete process.env.ENGRAM_SERVER_MODE;
  let compatible = true;
  const requests = [];
  globalThis.fetch = async url => {
    const parsed = new URL(url);
    requests.push(parsed.pathname + parsed.search);
    if (parsed.pathname === "/runtime-contract") {
      assert.equal(parsed.search, "?profile=core");
      return Response.json({ ...expected, instance_id: "1".repeat(32), ...(compatible ? {} : { digest: "wrong" }) });
    }
    if (parsed.pathname === "/project/current") return Response.json({project:"alpha"});
    return Response.json({focus:{id:7}});
  };
  await withPluginSandbox("core-profile-", async ({sandbox}) => {
    const register = await importPluginFromSandbox(sandbox);
    const tools = new Map();
    register({registerTool: tool => tools.set(tool.name,tool), on() {}});
    assert.deepEqual([...tools.keys()].sort(), ["mem_context","mem_get_observation","mem_save","mem_search","mem_timeline","mem_update"]);
    const ctx = {cwd:sandbox, sessionManager:{getSessionId:()=>"host",getBranch:()=>[]},ui:{setStatus(){}}};
    const timeline = () => tools.get("mem_timeline").execute("read",{observation_id:7,project:"alpha"},undefined,undefined,ctx);
    assert.ok(!(await timeline()).isError);
    assert.ok(requests.some(path=>path.startsWith("/timeline?observation_id=7")));
    requests.length = 0;
    compatible = false;
    assert.equal((await timeline()).isError,true);
    assert.deepEqual(requests,["/runtime-contract?profile=core"]);
    const {buildRecoveryNotice,ArchiveOutcome} = await import(pathToFileURL(join(sandbox,"compaction-recovery.js")));
    for (const outcome of Object.values(ArchiveOutcome)) {
      const text = buildRecoveryNotice("alpha","",outcome);
      assert.doesNotMatch(text,/mem_session_|mem_doctor|mem_current_project/);
      if (outcome === ArchiveOutcome.Unknown) assert.match(text,/Do not retry\. Verify with mem_search using match_mode: "all" and distinctive words from its content/);
      if (outcome === ArchiveOutcome.Confirmed) assert.match(text,/Do not save it again/);
    }
  });
});
