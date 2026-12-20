import assert from "node:assert/strict";
import { existsSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";
import test from "node:test";
import { pathToFileURL } from "node:url";
import { ModelRegistry, ModelRuntime } from "@earendil-works/pi-coding-agent";
import { ProviderRouter } from "../dist/testable.mjs";
import "./provider-compat.runtime.mjs";

// Test-only oracle: the pinned host's private helper is deliberately not
// imported by shipped code. Pi 1.6+ builds identity/attribution headers via
// client-identity.js + pi-ai utils/identity.js.
const { getClientIdentity } = await import(new URL("./core/client-identity.js", import.meta.resolve("@earendil-works/pi-coding-agent")));
const hostRequire = createRequire(import.meta.resolve("@earendil-works/pi-coding-agent"));
const sdkManifest = hostRequire.resolve.paths("@earendil-works/pi-ai")
  .map(root => join(root, "@earendil-works/pi-ai/package.json")).find(existsSync);
const { getIdentityHeaders, getOpenCodeSessionHeaders } = await import(pathToFileURL(join(dirname(sdkManifest), "dist/utils/identity.js")));

const GATEWAY = "http://127.0.0.1:8787";
const ROUTE = `${GATEWAY}/w/pi/compat/relay/v1`;
const MODELS = [
  { provider: "relay", id: "default", api: "openai-completions", baseUrl: "http://127.0.0.1:4000/v1" },
  { provider: "relay", id: "foreign", api: "openai-completions", baseUrl: "http://127.0.0.1:4001/v1" },
];
const NATIVE = { openai: "https://api.openai.com", "openai-codex": "https://chatgpt.com/backend-api" };
const CODEX_MODEL = { provider: "openai-codex", id: "gpt-fixture", api: "openai-codex-responses", baseUrl: "https://chatgpt.com/backend-api" };
const COMPAT = { relay: "http://127.0.0.1:4000" };

// Pi assigns the active model before emitting model_select. Keep that model
// separate from the registry and assert the endpoint used by the next request.
function harness(models = MODELS) {
  const registry = models.map((model) => ({ ...model }));
  const calls = [], notices = [];
  let active = { ...registry[0] }, oauth = false, selectBehavior, authBehavior;
  const ctx = {
    get model() { return active; },
    sessionManager: { getSessionId: () => "fixture-session" },
    modelRegistry: {
      getAll: () => registry,
      find: (provider, id) => registry.find((model) => model.provider === provider && model.id === id),
      isUsingOAuth: () => { if (oauth instanceof Error) throw oauth; return oauth; },
      getApiKeyAndHeaders: async () => authBehavior ? authBehavior() : { ok: true, apiKey: "fake-local-test-key" },
    },
  };
  const pi = {
    registerProvider() { assert.fail("routing must not alter another extension's provider registration"); },
    unregisterProvider() { assert.fail("direct mode must not delete provider registrations"); },
    async setModel(model) {
      calls.push(model);
      if (selectBehavior) return selectBehavior(model, (value) => { active = value; });
      active = model;
      await router.apply(model, ctx); // Host model_select echo.
      return true;
    },
  };
  const router = new ProviderRouter(pi, (message) => notices.push(message));
  return {
    router, ctx, calls, notices, registry,
    setOAuth: (value) => { oauth = value; },
    setSelectBehavior: (value) => { selectBehavior = value; },
    setAuthBehavior: (value) => { authBehavior = value; },
    setActive: (value) => { active = value; },
    async select(id) {
      active = { ...registry.find((model) => model.id === id) };
      await router.apply(active, ctx);
    },
  };
}

test("route only the selected model; a same-provider foreign endpoint stays direct", async () => {
  const h = harness();
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  assert.equal(h.ctx.model.baseUrl, ROUTE);
  assert.deepEqual(h.registry, MODELS);
  await h.select("foreign");
  assert.equal(h.router.routing(), false);
  assert.equal(h.ctx.model.baseUrl, MODELS[1].baseUrl);
  assert.match(h.notices.at(-1), /pass-through for relay\/foreign.*127\.0\.0\.1:4001.*127\.0\.0\.1:4000/);
  await h.select("default");
  assert.equal(h.router.routing(), true);
  assert.equal(h.ctx.model.baseUrl, ROUTE);
  assert.deepEqual(h.registry, MODELS);
});

// Pi's setModel re-derives thinking from settings; routing must not cost the
// user the level they started the session with.
test("routing and restoring keep the session's thinking level", async () => {
  let level = "high";
  let active = { ...MODELS[0] };
  const ctx = {
    get model() { return active; },
    modelRegistry: {
      getAll: () => MODELS,
      find: (provider, id) => MODELS.find((model) => model.provider === provider && model.id === id),
      isUsingOAuth: () => false,
      getApiKeyAndHeaders: async () => ({ ok: true, apiKey: "fake-local-test-key" }),
    },
  };
  const pi = {
    getThinkingLevel: () => level,
    setThinkingLevel: (value) => { level = value; },
    async setModel(model) { active = model; level = "low"; return true; },
  };
  const router = new ProviderRouter(pi, () => {});
  await router.openGate(GATEWAY, ctx, COMPAT, NATIVE);
  assert.equal(active.baseUrl, ROUTE);
  assert.equal(level, "high", "routing reset the thinking level");
  await router.closeGate(ctx);
  assert.equal(active.baseUrl, MODELS[0].baseUrl);
  assert.equal(level, "high", "restoring direct mode reset the thinking level");
});

test("provider switches and closeGate preserve registry and restore active endpoint", async () => {
  const models = [...MODELS, { provider: "openai", id: "gpt-fixture", api: "openai-responses", baseUrl: "https://api.openai.com/v1" }];
  const h = harness(models);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  await h.select("gpt-fixture");
  assert.equal(h.ctx.model.baseUrl, `${GATEWAY}/w/pi/openai/v1`);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, models[2]);
  assert.deepEqual(h.registry, models);
});

test("OAuth and unknown auth outside the verified subscription route stay direct", async () => {
  for (const [auth, reason] of [
    [true, /OAuth\/subscription credentials are not routed/],
    [new Error("auth status unavailable"), /authentication type could not be verified/],
  ]) {
    const h = harness();
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    h.setOAuth(auth);
    await h.router.apply(h.ctx.model, h.ctx);
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, MODELS[0]);
    assert.match(h.notices.at(-1), reason);
  }
});

test("verified openai-codex OAuth routes without resolving an API key", async () => {
  const h = harness([CODEX_MODEL]);
  h.setOAuth(true);
  h.setAuthBehavior(() => { throw new Error("OAuth route must not resolve an API key"); });
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  assert.equal(h.ctx.model.baseUrl, `${GATEWAY}/w/pi`);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.deepEqual(h.ctx.model, CODEX_MODEL);
});

test("openai-codex stays direct without proxy proof, OAuth certainty, or subscription auth", async () => {
  {
    const h = harness([CODEX_MODEL]);
    h.setOAuth(true);
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, { openai: NATIVE.openai });
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, CODEX_MODEL);
    assert.match(h.notices.at(-1), /not verified by the running proxy/);
  }
  {
    const h = harness([CODEX_MODEL]);
    h.setOAuth(new Error("auth status unavailable"));
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    assert.equal(h.router.routing(), false);
    assert.match(h.notices.at(-1), /authentication type could not be verified/);
  }
  {
    const h = harness([CODEX_MODEL]);
    h.setOAuth(false);
    h.setAuthBehavior(() => { throw new Error("subscription route must not resolve an API key"); });
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    assert.equal(h.router.routing(), false);
    assert.match(h.notices.at(-1), /ChatGPT subscription route requires OAuth/);
  }
});

test("resume and repeated gate openings reapply from the original endpoint", async () => {
  const h = harness();
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  const calls = h.calls.length;
  await h.router.apply(h.ctx.model, h.ctx);
  assert.equal(h.calls.length, calls, "unchanged turn events do not reselect the model");
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.equal(h.ctx.model.baseUrl, MODELS[0].baseUrl);
  await h.router.openGate("http://127.0.0.1:8788", h.ctx, COMPAT, NATIVE);
  assert.equal(h.ctx.model.baseUrl, "http://127.0.0.1:8788/w/pi/compat/relay/v1");
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.ctx.model.baseUrl, ROUTE);
  assert.deepEqual(h.registry, MODELS);
});

test("a non-loopback replacement gate restores the previous route", async () => {
  const h = harness();
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  await h.router.openGate("https://gateway.example", h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), false);
  assert.equal(h.ctx.model.baseUrl, MODELS[0].baseUrl);
  assert.match(h.notices.at(-1), /gateway is not loopback/);
  await h.router.apply(h.ctx.model, h.ctx);
  assert.equal(h.ctx.model.baseUrl, MODELS[0].baseUrl);
});

test("closeGate preserves an endpoint changed by another extension", async () => {
  const h = harness();
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  const changed = { ...h.ctx.model, baseUrl: "http://127.0.0.1:5000/v1" };
  h.setActive(changed);
  const calls = h.calls.length;
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.equal(h.ctx.model, changed);
  assert.equal(h.calls.length, calls);
  assert.equal(h.router.routing(), false);
});

test("failed selection and errors after assignment restore the original endpoint", async () => {
  for (const partial of [false, true]) {
    const h = harness();
    let first = true;
    h.setSelectBehavior((model, setActive) => {
      if (first) {
        first = false;
        if (partial) { setActive(model); throw new Error("selection failed after assignment"); }
        return false;
      }
      setActive(model);
      return true;
    });
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, MODELS[0]);
    assert.match(h.notices.at(-1), /direct mode.*model selection failed/);
    assert.deepEqual(h.registry, MODELS);
  }
});

test("failed direct restoration reports the unresolved route and permits retry", async () => {
  const h = harness();
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  h.setSelectBehavior(() => false);
  assert.equal(await h.router.closeGate(h.ctx), false);
  assert.equal(h.router.routing(), true);
  assert.equal(h.ctx.model.baseUrl, ROUTE);
  assert.match(h.notices.at(-1), /could not restore the model's direct endpoint/);
  assert.doesNotMatch(h.notices.at(-1), /direct mode|pass-through/);
  h.setSelectBehavior(undefined);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.equal(h.router.routing(), false);
  assert.equal(h.ctx.model.baseUrl, MODELS[0].baseUrl);
});

test("unlisted providers stay direct with an actionable mount notice", async () => {
  const h = harness([{ provider: "unlisted-relay", id: "m", api: "openai-completions", baseUrl: "http://127.0.0.1:1/v1" }]);
  await h.router.openGate(GATEWAY, h.ctx, {});
  assert.equal(h.router.routing(), false);
  assert.equal(h.ctx.model.baseUrl, "http://127.0.0.1:1/v1");
  assert.match(h.notices.at(-1), /no compat mount named "unlisted-relay".*add compat\.unlisted-relay\.base_url/);
});

// #1324: that remedy has to work for Pi's own DeepSeek provider, whose base is
// https://api.deepseek.com with no /v1. A mount on the same base routes it, and
// closing the gate gives the model its own endpoint back.
test("a compat mount routes a provider whose OpenAI base has no /v1", async () => {
  const deepseek = { provider: "deepseek", id: "deepseek-flash", api: "openai-completions", baseUrl: "https://api.deepseek.com" };
  const h = harness([deepseek]);
  await h.router.openGate(GATEWAY, h.ctx, { deepseek: "https://api.deepseek.com" }, NATIVE);
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  assert.equal(h.ctx.model.baseUrl, `${GATEWAY}/w/pi/compat/deepseek`);
  assert.deepEqual(h.notices, []);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.deepEqual(h.ctx.model, deepseek);
});

test("a provider whose baseUrl is a sentinel is not offered a compat mount", async () => {
  const bridge = { provider: "claude-bridge", id: "m", api: "anthropic-messages", baseUrl: "claude-bridge" };
  const h = harness([bridge]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, bridge);
  assert.match(h.notices.at(-1), /"claude-bridge" is not an HTTP URL/);
  assert.doesNotMatch(h.notices.at(-1), /compat\.claude-bridge\.base_url|no compat mount named/);
});

// #1212: before 2.x, routing a custom provider meant pointing its baseUrl at
// the gateway's own /w/pi wedge. Those configs survive the upgrade, and the
// compat lookup then fails on the provider NAME, so the user was told to add
// compat.<provider>.base_url — a remedy that cannot work here, because the
// value it configures is the proxy's own URL rather than an upstream. Naming
// the real cause is the difference between a fixable config and a dead end.
test("a provider already pointed at the Caveman proxy is told so, not to add a mount", async () => {
  const selfRouted = { provider: "lego-claude", id: "eu.anthropic.claude-opus-5-5", api: "anthropic-messages", baseUrl: `${GATEWAY}/w/pi` };
  const h = harness([selfRouted]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, selfRouted, "an unroutable model must keep its own endpoint");
  assert.match(h.notices.at(-1), /points at the Caveman proxy itself/);
  // The mount is step two, never the whole remedy: adding it while baseUrl still
  // names the proxy aims the proxy at itself, which is the dead end #1212 hit.
  assert.match(h.notices.at(-1), /set it to the real upstream and add compat\.lego-claude\.base_url/);
  assert.doesNotMatch(h.notices.at(-1), /no compat mount named/);
});

// The same confusion with a LISTED provider name reaches a different branch of
// the same chain (`expected` resolves, so the host mismatch answers first) and
// produced "provider endpoint 127.0.0.1:8787 is not api.anthropic.com" — true,
// but it buries the cause: that host IS the proxy the user is trying to use.
test("a listed provider pointed at the proxy names the proxy, not a host mismatch", async () => {
  const selfRouted = { provider: "anthropic", id: "claude-fixture", api: "anthropic-messages", baseUrl: `${GATEWAY}/w/pi/anthropic` };
  const h = harness([selfRouted]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, { ...NATIVE, anthropic: "https://api.anthropic.com" });
  assert.equal(h.router.routing(), false);
  assert.match(h.notices.at(-1), /points at the Caveman proxy itself/);
  assert.doesNotMatch(h.notices.at(-1), /is not api\.anthropic\.com/);
});

const CUSTOM_HEADERS = { "X-API-Tenant": "private-fixture-tenant", "CF-AIG-Authorization": "private-fixture-auth" };

test("undeclared model headers keep Pi direct with a names-only notice", async () => {
  const original = { ...MODELS[0], headers: CUSTOM_HEADERS };
  const h = harness([original]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, original);
  assert.match(h.notices.at(-1), /CF-AIG-Authorization, X-API-Tenant.*not forwarded.*compat\.relay\.forward_headers/);
  assert.doesNotMatch(h.notices.join("\n"), /private-fixture/);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.deepEqual(h.ctx.model, original);
});

test("declared headers on the exact compat mount route and restore the complete model", async () => {
  const original = { ...MODELS[0], headers: CUSTOM_HEADERS, compat: { supportsStore: false } };
  const h = harness([original]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE, { relay: ["x-api-tenant", "CF-AIG-AUTHORIZATION"] });
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  assert.equal(h.ctx.model.baseUrl, ROUTE);
  assert.equal(h.ctx.model.headers, CUSTOM_HEADERS);
  assert.deepEqual(h.ctx.model.headers, original.headers);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.deepEqual(h.ctx.model, original);
  assert.equal(h.ctx.model.headers, original.headers);
  assert.equal(h.ctx.model.compat, original.compat);
});

test("Mistral native routing verifies Bearer, affinity, mount, and restore", async () => {
  const original = {
    provider: "mistral", id: "mistral-5-flash", api: "mistral-conversations",
    baseUrl: "https://api.mistral.ai", reasoning: true,
    compat: { supportsStrictMode: false, supportsMidConvoSystemMessages: true },
  };
  const mounts = { mistral: "https://api.mistral.ai/v1" };
  const authBehavior = () => ({
    ok: true,
    apiKey: "fake-local-test-key",
    headers: { Authorization: "Bearer fake-local-test-key", "X-Affinity": "fixture-session" },
  });

  const routed = harness([original]);
  routed.setAuthBehavior(authBehavior);
  await routed.router.openGate(GATEWAY, routed.ctx, mounts, NATIVE, { mistral: ["x-affinity"] });
  assert.equal(routed.router.routing(), true, routed.notices.join("\n"));
  assert.equal(routed.ctx.model.baseUrl, `${GATEWAY}/w/pi/compat/mistral`);
  assert.deepEqual(routed.ctx.model.compat, original.compat);
  assert.equal(await routed.router.closeGate(routed.ctx), true);
  assert.deepEqual(routed.ctx.model, original);

  const direct = harness([original]);
  direct.setAuthBehavior(authBehavior);
  await direct.router.openGate(GATEWAY, direct.ctx, mounts, NATIVE, { mistral: [] });
  assert.equal(direct.router.routing(), false);
  assert.deepEqual(direct.ctx.model, original);
  assert.match(direct.notices.at(-1), /X-Affinity.*not forwarded.*compat\.mistral\.forward_headers/);
});

test("another mount's declaration and incomplete declarations cannot permit custom headers", async () => {
  for (const allowlists of [
    { other: ["x-api-tenant", "cf-aig-authorization"] },
    { relay: ["x-api-tenant"], other: ["cf-aig-authorization"] },
  ]) {
    const original = { ...MODELS[0], headers: CUSTOM_HEADERS };
    const h = harness([original]);
    await h.router.openGate(GATEWAY, h.ctx, { ...COMPAT, other: COMPAT.relay }, NATIVE, allowlists);
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, original);
    assert.match(h.notices.at(-1), /CF-AIG-Authorization.*not forwarded/);
    assert.doesNotMatch(h.notices.join("\n"), /private-fixture/);
  }
});

test("a matching allowlist without a compat mount cannot permit custom headers on a native route", async () => {
  const original = { provider: "openai", id: "fixture", api: "openai-responses", baseUrl: "https://api.openai.com/v1", headers: CUSTOM_HEADERS };
  const h = harness([original]);
  await h.router.openGate(GATEWAY, h.ctx, {}, NATIVE, { openai: ["x-api-tenant", "cf-aig-authorization"] });
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, original);
  assert.match(h.notices.at(-1), /not forwarded/);
});

test("unsupported authentication headers stay direct without suggesting a forwarding override", async () => {
  for (const headers of [{ Authorization: "Basic private-fixture-secret" }, { Authorization: null }, { Authorization: "" }]) {
    const original = { ...MODELS[0], headers }, h = harness([original]);
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE, { relay: ["authorization"] });
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, original);
    assert.match(h.notices.at(-1), /cannot preserve this authentication override; keep the provider direct/);
    assert.doesNotMatch(h.notices.join("\n"), /forward_headers|private-fixture-secret/);
  }
});

test("real Pi provider-level headers require the same exact mount declaration", async () => {
  const credentials = { read: async () => undefined, list: async () => [],
    modify: async () => assert.fail("unexpected credential write"), delete: async () => assert.fail("unexpected credential delete") };
  const runtime = await ModelRuntime.create({ credentials, modelsPath: null, allowModelNetwork: false });
  runtime.registerProvider("relay", {
    api: "openai-completions", baseUrl: "http://127.0.0.1:4000/v1", apiKey: "fake-local-test-key", headers: CUSTOM_HEADERS,
    models: [{ id: "custom-model", name: "Custom model", reasoning: false, input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 }, contextWindow: 32768, maxTokens: 1024 }],
  });
  const registry = new ModelRegistry(runtime), original = registry.find("relay", "custom-model");
  assert.equal(original.headers, undefined, "Pi resolves provider headers during request preparation");
  assert.deepEqual((await runtime.prepareRequest(original, {})).options.headers, CUSTOM_HEADERS);
  let selected = original;
  const ctx = { get model() { return selected; }, modelRegistry: registry }, notices = [];
  const router = new ProviderRouter({ async setModel(model) { selected = model; return true; } }, message => notices.push(message));
  await router.openGate(GATEWAY, ctx, COMPAT, NATIVE);
  assert.equal(router.routing(), false, "provider-level headers must be checked even when absent from selected model");
  assert.equal(selected, original);
  assert.match(notices.at(-1), /CF-AIG-Authorization, X-API-Tenant.*not forwarded/);
  assert.doesNotMatch(notices.join("\n"), /private-fixture/);
  await router.openGate(GATEWAY, ctx, COMPAT, NATIVE, { relay: ["x-api-tenant", "cf-aig-authorization"] });
  assert.equal(router.routing(), true);
  assert.deepEqual((await runtime.prepareRequest(selected, {})).options.headers, CUSTOM_HEADERS);
  assert.equal(await router.closeGate(ctx), true);
  assert.deepEqual(selected, original);
  assert.deepEqual(registry.find("relay", "custom-model"), original);
});

test("unresolved provider headers restore direct mode without exposing resolver details", async () => {
  for (const failure of [() => { throw new Error("private-fixture-auth"); }, () => ({ ok: false, error: "private-fixture-auth" })]) {
    const h = harness();
    await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    h.setAuthBehavior(failure);
    await h.router.apply(h.ctx.model, h.ctx);
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, MODELS[0]);
    assert.match(h.notices.at(-1), /provider request headers could not be resolved/);
    assert.doesNotMatch(h.notices.join("\n"), /private-fixture/);
  }
});

test("late auth resolution cannot reopen a closed gate or replace a newer model", async () => {
  for (const change of ["close", "switch"]) {
    const h = harness();
    let release;
    h.setAuthBehavior(() => new Promise(resolve => { release = resolve; }));
    const pending = h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
    // openGate first awaits closeGate, then enters the public auth resolver.
    for (let turn = 0; turn < 10 && !release; turn++) await new Promise(resolve => setImmediate(resolve));
    assert.equal(typeof release, "function", "routing must resolve request headers");
    if (change === "close") await h.router.closeGate(h.ctx);
    else h.setActive({ ...MODELS[1] });
    release({ ok: true, apiKey: "fake-local-test-key" });
    await pending;
    assert.equal(h.router.routing(), false);
    assert.deepEqual(h.ctx.model, MODELS[change === "close" ? 0 : 1]);
    assert.equal(h.calls.length, 0);
  }
});

const ATTRIBUTION_CASES = [
  { provider: "openrouter", url: "https://openrouter.ai/api/v1", headers: { "HTTP-Referer": "https://pi.dev", "X-OpenRouter-Title": "pi", "X-OpenRouter-Categories": "cli-agent" } },
  { provider: "nvidia", url: "https://integrate.api.nvidia.com/v1", headers: { "X-BILLING-INVOKE-ORIGIN": "Pi" } },
  { provider: "opencode", url: "https://opencode.ai/zen/v1", headers: { "x-opencode-session": "fixture-session", "x-opencode-client": "pi" }, session: true },
  { provider: "opencode-go", url: "https://opencode.ai/go/v1", headers: { "x-opencode-session": "fixture-session", "x-opencode-client": "pi" }, session: true },
];

function attributionWireHeaders(model, enabled, resolved) {
  const identity = getClientIdentity({ getEnableInstallTelemetry: () => enabled });
  const opencodeSession = getOpenCodeSessionHeaders(model, "fixture-session");
  return { ...getIdentityHeaders(model, identity), ...model.headers, ...opencodeSession, ...resolved };
}

test("Cloudflare aliases keep identical User-Agent through routing in Pi 1.6+", async () => {
  for (const url of ["https://api.cloudflare.com/fixture/v1", "https://gateway.ai.cloudflare.com/fixture/v1"]) {
    const original = { ...MODELS[0], baseUrl: url }, h = harness([original]);
    await h.router.openGate(GATEWAY, h.ctx, { relay: url });
    assert.equal(h.router.routing(), true, h.notices.join("\n"));
    for (const enabled of [true, false]) {
      assert.deepEqual(attributionWireHeaders(h.ctx.model, enabled), attributionWireHeaders(original, enabled));
    }
    assert.equal(await h.router.closeGate(h.ctx), true);
    assert.deepEqual(h.ctx.model, original);
  }
});

test("canonical Pi attribution stays identical with telemetry enabled or disabled", async () => {
  const saved = process.env.PI_TELEMETRY;
  try {
    for (const flag of ["1", "0"]) {
      process.env.PI_TELEMETRY = flag;
      for (const entry of ATTRIBUTION_CASES) {
        const original = { ...MODELS[0], provider: entry.provider, baseUrl: entry.url }, h = harness([original]);
        await h.router.openGate(GATEWAY, h.ctx, { [entry.provider]: entry.url });
        assert.equal(h.router.routing(), true, h.notices.join("\n"));
        assert.deepEqual(attributionWireHeaders(h.ctx.model, true), attributionWireHeaders(original, true));
        assert.equal(await h.router.closeGate(h.ctx), true);
        assert.deepEqual(h.ctx.model, original);
      }
    }
  } finally { if (saved === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = saved; }
});

test("URL-only aliases stay direct when original Pi attribution cannot be recovered", async () => {
  const saved = process.env.PI_TELEMETRY;
  try {
    for (const flag of ["1", "0", undefined]) {
      if (flag === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = flag;
      for (const entry of ATTRIBUTION_CASES) {
        const original = { ...MODELS[0], baseUrl: entry.url }, h = harness([original]);
        await h.router.openGate(GATEWAY, h.ctx, { relay: entry.url });
        if (flag === "0" && !entry.session) {
          assert.equal(h.router.routing(), true, h.notices.join("\n"));
          assert.deepEqual(attributionWireHeaders(h.ctx.model, true), attributionWireHeaders(original, true));
        } else {
          assert.equal(h.router.routing(), false);
          assert.deepEqual(h.ctx.model, original);
          assert.match(h.notices.at(-1), /cannot preserve URL-derived headers.*provider alias.*no compression/);
          // Actual host helper demonstrates the missing branch when enabled.
          assert.notDeepEqual(attributionWireHeaders({ ...original, baseUrl: ROUTE }, true), attributionWireHeaders(original, true));
          assert.doesNotMatch(h.notices.join("\n"), /fixture-session|https:\/\/pi\.dev/);
        }
      }
    }
  } finally { if (saved === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = saved; }
});

test("explicit final or identical model headers make alias attribution independent of telemetry", async () => {
  const saved = process.env.PI_TELEMETRY;
  try {
    for (const flag of ["1", "0", undefined]) {
      if (flag === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = flag;
      for (const entry of ATTRIBUTION_CASES) for (const source of ["model", "resolved"]) {
        const headers = source === "model" ? entry.headers : Object.fromEntries(Object.keys(entry.headers).map(name => [name, "private-fixture-override"]));
        const original = { ...MODELS[0], baseUrl: entry.url, ...(source === "model" ? { headers } : {}) }, h = harness([original]);
        const resolved = source === "resolved" ? headers : undefined;
        h.setAuthBehavior(() => ({ ok: true, apiKey: "fake-local-test-key", headers: resolved }));
        await h.router.openGate(GATEWAY, h.ctx, { relay: entry.url }, {}, { relay: Object.keys(headers) });
        assert.equal(h.router.routing(), true, h.notices.join("\n"));
        for (const enabled of [true, false]) assert.deepEqual(attributionWireHeaders(h.ctx.model, enabled, resolved), attributionWireHeaders(original, enabled, resolved));
        assert.equal(await h.router.closeGate(h.ctx), true);
        assert.deepEqual(h.ctx.model, original);
        assert.doesNotMatch(h.notices.join("\n"), /private-fixture-override/);
      }
    }
  } finally { if (saved === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = saved; }
});

test("explicit model identity headers override attribution while mismatched OpenCode session headers stay direct", async () => {
  const saved = process.env.PI_TELEMETRY;
  try {
    process.env.PI_TELEMETRY = "1";
    // Pi 1.6+ applies getIdentityHeaders below model.headers, so an explicit
    // model override produces identical wire headers direct and routed.
    const nvidia = { ...MODELS[0], baseUrl: "https://integrate.api.nvidia.com/v1", headers: { "X-BILLING-INVOKE-ORIGIN": "private-fixture-override" } };
    const nh = harness([nvidia]);
    await nh.router.openGate(GATEWAY, nh.ctx, { relay: nvidia.baseUrl }, {}, { relay: ["x-billing-invoke-origin"] });
    assert.equal(nh.router.routing(), true, nh.notices.join("\n"));
    for (const enabled of [true, false]) {
      assert.deepEqual(attributionWireHeaders(nh.ctx.model, enabled), attributionWireHeaders(nvidia, enabled));
    }

    // By contrast, getOpenCodeSessionHeaders runs in applyAuth optionsHeaders
    // above model.headers, so a different model header does NOT match direct wire bytes.
    const opencode = { ...MODELS[0], baseUrl: "https://opencode.ai/zen/v1", headers: { "x-opencode-client": "pi", "x-opencode-session": "other-session" } };
    const oh = harness([opencode]);
    await oh.router.openGate(GATEWAY, oh.ctx, { relay: opencode.baseUrl }, {}, { relay: ["x-opencode-client", "x-opencode-session"] });
    assert.equal(oh.router.routing(), false);
    assert.match(oh.notices.at(-1), /cannot preserve URL-derived headers x-opencode-session/);
    assert.notDeepEqual(attributionWireHeaders({ ...opencode, baseUrl: ROUTE }, true), attributionWireHeaders(opencode, true));
    assert.doesNotMatch(oh.notices.join("\n"), /other-session/);
  } finally { if (saved === undefined) delete process.env.PI_TELEMETRY; else process.env.PI_TELEMETRY = saved; }
});

test("real Pi preserves custom models, auth, and stream handlers through route and close", async () => {
  // In-memory credentials/models only. Catalog refresh cannot use the network;
  // prepareRequest constructs a request without dispatching provider inference.
  const credentials = {
    read: async () => undefined, list: async () => [],
    modify: async () => assert.fail("unexpected credential write"),
    delete: async () => assert.fail("unexpected credential delete"),
  };
  const runtime = await ModelRuntime.create({ credentials, modelsPath: null, allowModelNetwork: false });
  const registry = new ModelRegistry(runtime);
  const streamSimple = () => { throw new Error("provider inference forbidden in this test"); };
  runtime.registerProvider("relay", {
    api: "openai-completions", baseUrl: "http://127.0.0.1:4000/v1", apiKey: "fake-local-test-key", streamSimple,
    models: [{ id: "custom-model", name: "Custom model", reasoning: false, input: ["text"], cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 }, contextWindow: 32768, maxTokens: 1024 }],
  });
  const original = registry.find("relay", "custom-model");
  const registration = registry.getRegisteredProviderConfig("relay");
  let selected = original;
  const ctx = { get model() { return selected; }, modelRegistry: registry };
  const pi = {
    registerProvider: (name, config) => registry.registerProvider(name, config),
    unregisterProvider: (name) => registry.unregisterProvider(name),
    async setModel(model) { selected = model; return true; },
  };
  const notices = [];
  const router = new ProviderRouter(pi, (message) => notices.push(message));
  await router.openGate(GATEWAY, ctx, COMPAT, NATIVE);
  assert.equal(router.routing(), true, notices.join("\n"));
  assert.equal(selected.baseUrl, ROUTE);
  // The pinned Pi ModelRuntime.stream request-preparation seam verifies that
  // the copied model URL survives real auth resolution without sending data.
  const prepared = await runtime.prepareRequest(selected, {});
  assert.equal(prepared.model.baseUrl, ROUTE);
  assert.equal(prepared.options.apiKey, "fake-local-test-key");
  assert.equal(registry.getRegisteredProviderConfig("relay"), registration);
  assert.equal(registry.getRegisteredProviderConfig("relay").streamSimple, streamSimple);
  assert.equal(await router.closeGate(ctx), true);
  assert.deepEqual(selected, original);
  assert.deepEqual(registry.find("relay", "custom-model"), original);
  assert.equal(registry.getRegisteredProviderConfig("relay"), registration);
  assert.equal((await registry.getApiKeyAndHeaders(original)).apiKey, "fake-local-test-key");
});

// #1449: router/auto is a pi VIRTUAL model (api "pi-virtual", empty baseUrl).
// Pi resolves it to a physical model before any transport, so it never sends an
// HTTP request: there is no upstream to mount and no compat.<name>.base_url that
// could make it routable. Warning once per such model per session told the user
// to fix something that cannot be fixed, and claimed "no compression" for a
// request that never leaves the process.
test("a pi-virtual model is passed through without a warning", async () => {
  const virtual = { provider: "router", id: "auto", api: "pi-virtual", baseUrl: "" };
  const h = harness([virtual]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), false);
  assert.deepEqual(h.ctx.model, virtual);
  assert.deepEqual(h.notices, []);
});

// "router" is also a legitimately mountable compat name, so the guard has to key
// on the virtual API and not on the provider name: a provider called router with
// a real HTTP baseUrl must keep routing exactly as it does today.
test("a provider named router with a real endpoint still routes", async () => {
  const mounted = { provider: "router", id: "m", api: "openai-completions", baseUrl: "http://127.0.0.1:4000/v1" };
  const h = harness([mounted]);
  await h.router.openGate(GATEWAY, h.ctx, { router: "http://127.0.0.1:4000" }, NATIVE);
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  assert.equal(h.ctx.model.baseUrl, `${GATEWAY}/w/pi/compat/router/v1`);
  assert.deepEqual(h.notices, []);
  assert.equal(await h.router.closeGate(h.ctx), true);
  assert.deepEqual(h.ctx.model, mounted);
});

// A pi-virtual model selected while a route is live must restore the real
// endpoint, not merely stay quiet: silence plus a stale routed baseUrl would
// leave the previous model's route on an object the host still dispatches on.
test("selecting a pi-virtual model restores the previous route", async () => {
  const h = harness([
    { provider: "relay", id: "default", api: "openai-completions", baseUrl: "http://127.0.0.1:4000/v1" },
    { provider: "router", id: "auto", api: "pi-virtual", baseUrl: "" },
  ]);
  await h.router.openGate(GATEWAY, h.ctx, COMPAT, NATIVE);
  assert.equal(h.router.routing(), true, h.notices.join("\n"));
  await h.select("auto");
  assert.equal(h.router.routing(), false);
  assert.equal(h.ctx.model.baseUrl, "");
  assert.deepEqual(h.notices, []);
});

test("older Pi (<1.6.0) keeps api.openai.com OpenAI Chat direct to preserve prompt cache keys", async () => {
  const chatModel = { provider: "openai", id: "gpt-chat", api: "openai-completions", baseUrl: "https://api.openai.com/v1" };
  const responsesModel = { provider: "openai", id: "gpt-resp", api: "openai-responses", baseUrl: "https://api.openai.com/v1" };
  const registry = [chatModel, responsesModel];
  let active = { ...chatModel };
  const notices = [];
  const ctx = {
    get model() { return active; },
    sessionManager: { getSessionId: () => "fixture-session" },
    modelRegistry: {
      getAll: () => registry,
      find: (provider, id) => registry.find((m) => m.provider === provider && m.id === id),
      isUsingOAuth: () => false,
      getApiKeyAndHeaders: async () => ({ ok: true, apiKey: "sk-fake-local-test-key" }),
    },
  };
  const router = new ProviderRouter({ async setModel(model) { active = model; return true; } }, (msg) => notices.push(msg), {
    supportsOpenAIChatPromptCacheKeyMode: false,
  });
  await router.openGate(GATEWAY, ctx, COMPAT, NATIVE);
  assert.equal(router.routing(), false);
  assert.equal(active.baseUrl, chatModel.baseUrl);
  assert.match(notices.at(-1), /Pi <1\.6\.0 cannot preserve this OpenAI Chat endpoint's prompt cache keys/);
  // Responses API on api.openai.com is unaffected and still routes.
  active = { ...responsesModel };
  await router.apply(active, ctx);
  assert.equal(router.routing(), true);
  assert.equal(active.baseUrl, `${GATEWAY}/w/pi/openai/v1`);
});
