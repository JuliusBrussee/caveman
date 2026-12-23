import { test } from "node:test";
import assert from "node:assert";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { isolatedCliEnv, runCli } from "./_cli.mjs";

function validEntitlement() {
  return {
    entitled: true,
    plan: "free",
    telemetry_level: "metadata",
    seats_used: 1,
    seats_limit: 1,
    devices_used: 1,
    devices_limit: 3,
    evicted_device_hash: null,
    expires_at: new Date(Date.now() + 24 * 3600 * 1000).toISOString(),
  };
}

// The global config lives at $CAVEMAN_HOME/cloud.json (isolatedCliEnv sets
// CAVEMAN_HOME to the temp home).
function writeGlobal(home, value) {
  mkdirSync(home, { recursive: true });
  writeFileSync(join(home, "cloud.json"), JSON.stringify(value, null, 2), { mode: 0o600 });
  return join(home, "cloud.json");
}

function startEnvHarness(config, { yaml, overlay, extraEnv = {} } = {}) {
  const isolated = isolatedCliEnv();
  const capture = join(isolated.home, "proxy-env.json");
  const proxy = join(isolated.home, "proxy.mjs");
  writeFileSync(proxy, `#!/usr/bin/env node
import { writeFileSync } from "node:fs";
writeFileSync(${JSON.stringify(capture)}, JSON.stringify({
  mode: process.env.CAVEMAN_MODE || "<unset>",
  entitled: process.env.CAVEMAN_WRAP_ENTITLED || "<unset>",
  recovery: process.env.CAVEMAN_RECOVERY || "<unset>",
  toon: process.env.CAVE_ENGINE_TOON ?? "<unset>"
}));
`, { mode: 0o755 });
  isolated.env.CAVEMAN_PROXY_BIN = proxy;
  // Stub exits without binding. Use fixed closed discard-adjacent port so a
  // parallel test's random listener cannot make start mistake it for live proxy.
  isolated.env.CAVEMAN_LISTEN = "127.0.0.1:1";
  Object.assign(isolated.env, extraEnv);
  const configPath = writeGlobal(isolated.home, config);
  if (yaml !== undefined) writeFileSync(join(isolated.home, "caveman.yaml"), yaml);
  const cwd = mkdtempSync(join(tmpdir(), "cave-config-cwd-"));
  if (overlay !== undefined) {
    mkdirSync(join(cwd, ".caveman"), { recursive: true });
    writeFileSync(join(cwd, ".caveman", "config.json"), JSON.stringify(overlay, null, 2));
  }
  return { isolated, capture, configPath, cwd };
}

async function runStart(harness) {
  const out = await runCli(["start"], { env: harness.isolated.env, cwd: harness.cwd });
  const proxyEnv = existsSync(harness.capture) ? JSON.parse(readFileSync(harness.capture, "utf8")) : {};
  return { ...out, proxyEnv };
}

test("start preserves legacy wrap.mode record and global think.mode wins above it", async () => {
  const legacy = startEnvHarness({ wrap: { mode: "record" } });
  const global = startEnvHarness({ wrap: { mode: "record" }, think: { mode: "compress" } });
  try {
    const legacyOut = await runStart(legacy);
    const globalOut = await runStart(global);
    assert.equal(legacyOut.code, 0, legacyOut.stderr);
    assert.equal(globalOut.code, 0, globalOut.stderr);
    assert.equal(legacyOut.proxyEnv.mode, "record");
    assert.equal(globalOut.proxyEnv.mode, "compress");
  } finally {
    legacy.isolated.cleanup();
    global.isolated.cleanup();
  }
});

test("start leaves mode unstamped for built-in default and proxy yaml", async () => {
  const fresh = startEnvHarness({});
  const yaml = startEnvHarness({}, { yaml: "mode: record\n" });
  try {
    const freshOut = await runStart(fresh);
    const yamlOut = await runStart(yaml);
    assert.equal(freshOut.proxyEnv.mode, "<unset>");
    assert.equal(yamlOut.proxyEnv.mode, "<unset>");
  } finally {
    fresh.isolated.cleanup();
    yaml.isolated.cleanup();
  }
});

test("project overlay cannot change mode or forge account state at start door", async () => {
  const harness = startEnvHarness({
    think: { mode: "compress" },
    wrapEntitlement: validEntitlement(),
  }, {
    overlay: {
      think: { mode: "record", pixel: { density: "max" } },
      wrapEntitlement: { entitled: false },
      token: "repo-token",
      telemetry: { enabled: true },
    },
  });
  try {
    const out = await runStart(harness);
    assert.equal(out.code, 0, out.stderr);
    assert.equal(out.proxyEnv.mode, "compress");
    // There is no account signal in the child env at all any more.
    assert.equal(out.proxyEnv.entitled, "<unset>");
    const persisted = JSON.parse(readFileSync(harness.configPath, "utf8"));
    assert.equal(persisted.wrapEntitlement.entitled, true);
    assert.ok(!("token" in persisted));
    assert.ok(!("telemetry" in persisted));
  } finally {
    harness.isolated.cleanup();
  }
});

test("config set invalid mode exits 2 and leaves file byte-identical", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, { deviceId: "device-stable", think: { mode: "record" } });
  const before = readFileSync(path);
  try {
    const out = await runCli(["config", "set", "think.mode", "observe"], { env: isolated.env, prefix: "tools" });
    assert.equal(out.code, 2);
    assert.equal(out.stderr, 'not a mode: "observe" — valid: compress | record | pixel\n');
    assert.deepEqual(readFileSync(path), before);
  } finally {
    isolated.cleanup();
  }
});

test("config set refuses to replace an unparseable cloud.json and keeps a BOM file's keys", async () => {
  const isolated = isolatedCliEnv();
  const path = join(isolated.home, "cloud.json");
  try {
    // A hand edit left a trailing comma: the write must name the file and touch nothing.
    writeFileSync(path, '{"tokenStore":"file","telemetry":{"enabled":false,"decidedAt":"2026-10-01T00:00:00.000Z","promptVersion":3},}\n');
    const before = readFileSync(path);
    const bad = await runCli(["config", "set", "think.mode", "compress"], { env: isolated.env, prefix: "tools" });
    assert.equal(bad.code, 1, bad.stderr);
    assert.ok(bad.stderr.includes(path), bad.stderr);
    assert.deepEqual(readFileSync(path), before);
    // PowerShell's UTF-8 writes a BOM; that alone is not a broken file.
    writeFileSync(path, `\ufeff${JSON.stringify({ tokenStore: "file", deviceId: "device-stable" })}`);
    const bom = await runCli(["config", "set", "think.mode", "compress"], { env: isolated.env, prefix: "tools" });
    assert.equal(bom.code, 0, bom.stderr);
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(parsed.tokenStore, "file");
    assert.equal(parsed.deviceId, "device-stable");
    assert.equal(parsed.think.mode, "compress");
  } finally {
    isolated.cleanup();
  }
});

test("a broken cloud.json is named, never a raw SyntaxError: writes refuse, reads carry on", async () => {
  const isolated = isolatedCliEnv();
  const path = join(isolated.home, "cloud.json");
  try {
    writeFileSync(path, '{"tokenStore":"file","telemetry":{"enabled":false,"decidedAt":"2026-10-01T00:00:00.000Z","promptVersion":3},}\n');
    const before = readFileSync(path);
    const on = await runCli(["telemetry", "on"], { env: isolated.env });
    assert.equal(on.code, 1, on.stderr);
    assert.ok(on.stderr.includes(`${path} is not valid JSON, so Caveman left it untouched.`), on.stderr);
    assert.deepEqual(readFileSync(path), before);
    // whoami only reads: it says the same, then answers as signed out.
    const whoami = await runCli(["whoami"], { env: isolated.env });
    assert.ok(whoami.stderr.includes(`${path} is not valid JSON`), whoami.stderr);
    assert.match(whoami.stderr, /not logged in/);
    assert.doesNotMatch(whoami.stderr, /SyntaxError|Unexpected token|Expected/);
    assert.deepEqual(readFileSync(path), before);
    // Every reader takes the BOM the writers accept.
    writeFileSync(path, `\uFEFF${JSON.stringify({ think: { mode: "record" } })}`);
    const get = await runCli(["config", "get", "think.mode"], { env: isolated.env, prefix: "tools" });
    assert.match(get.stdout, /^think\.mode = record  \(global\)$/m);
  } finally {
    isolated.cleanup();
  }
});

test("config set writes grouped key, preserves deviceId, mode 0600, and reports source", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, {
    deviceId: "device-stable",
    telemetry: { enabled: false, decidedAt: "2026-07-26T00:00:00.000Z", promptVersion: 1 },
  });
  try {
    const set = await runCli(["config", "set", "think.mode", "compress"], { env: isolated.env, prefix: "tools" });
    assert.equal(set.code, 0, set.stderr);
    assert.equal(set.stdout, "think.mode = compress  (global)\n");
    const get = await runCli(["config", "get", "think.mode"], { env: isolated.env, prefix: "tools" });
    assert.equal(get.code, 0, get.stderr);
    assert.equal(get.stdout, "think.mode = compress  (global)\n");
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(parsed.deviceId, "device-stable");
    assert.equal(parsed.telemetry.enabled, false);
    assert.equal(parsed.think.mode, "compress");
    assert.equal(statSync(path).mode & 0o777, 0o600);
  } finally {
    isolated.cleanup();
  }
});

test("think.core is independently configurable without disabling compression", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, { think: { mode: "compress" } });
  try {
    const set = await runCli(["config", "set", "think.core", "off"], { env: isolated.env, prefix: "tools" });
    assert.equal(set.code, 0, set.stderr);
    assert.equal(set.stdout, "think.core = false  (global)\n");
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(parsed.think.mode, "compress");
    assert.equal(parsed.think.core, false);
    const get = await runCli(["config", "get", "think.core"], { env: isolated.env, prefix: "tools" });
    assert.equal(get.stdout, "think.core = false  (global)\n");
  } finally {
    isolated.cleanup();
  }
});

test("config unset removes one override, restores the default, and keeps every other key", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, {
    deviceId: "device-stable",
    telemetry: { enabled: false, decidedAt: "2026-07-26T00:00:00.000Z", promptVersion: 1 },
    think: { mode: "record", toon: false, pixel: { density: "max", models: ["claude-fable-5"] } },
    execute: { mcp: "marker-only" },
  });
  try {
    const unsets = [
      ["think.mode", "compress"],
      ["think.toon", "true"],
      ["think.pixel.density", "balanced"],
      ["think.pixel.models", "[]"],
      ["execute.mcp", "auto"],
    ];
    for (const [key, value] of unsets) {
      const out = await runCli(["config", "unset", key], { env: isolated.env, prefix: "tools" });
      assert.equal(out.code, 0, out.stderr);
      assert.equal(out.stdout, `${key} = ${value}  (default)\n`);
      const parsed = JSON.parse(readFileSync(path, "utf8"));
      assert.equal(parsed.deviceId, "device-stable");
      assert.equal(parsed.telemetry.enabled, false);
      assert.equal(key.split(".").reduce((value, part) => value?.[part], parsed), undefined, key);
    }
    // Empty parent groups are pruned so the file does not accumulate husks.
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(parsed.think, undefined);
    assert.equal(parsed.execute, undefined);
    const get = await runCli(["config", "get", "think.mode"], { env: isolated.env, prefix: "tools" });
    assert.equal(get.stdout, "think.mode = compress  (default)\n");
  } finally {
    isolated.cleanup();
  }
});

test("config unset reveals the project and env sources it was masking", async () => {
  const isolated = isolatedCliEnv({ CAVE_PIXEL_DENSITY: "max" });
  const path = writeGlobal(isolated.home, {
    deviceId: "device-stable",
    think: { toon: true, pixel: { density: "conservative" } },
  });
  const cwd = mkdtempSync(join(tmpdir(), "cave-unset-overlay-"));
  mkdirSync(join(cwd, ".caveman"), { recursive: true });
  writeFileSync(join(cwd, ".caveman", "config.json"), JSON.stringify({ think: { toon: false } }));
  try {
    const project = await runCli(["config", "unset", "think.toon"], { env: isolated.env, prefix: "tools", cwd });
    assert.equal(project.code, 0, project.stderr);
    assert.equal(project.stdout, "think.toon = false  (project)\n");
    const env = await runCli(["config", "unset", "think.pixel.density"], { env: isolated.env, prefix: "tools", cwd });
    assert.equal(env.code, 0, env.stderr);
    assert.equal(env.stdout, "think.pixel.density = max  (env)\n");
    const parsed = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(parsed.think, undefined);
    assert.equal(parsed.deviceId, "device-stable");
  } finally {
    isolated.cleanup();
  }
});

test("config unset without a global override leaves the config file alone", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, { deviceId: "device-stable" });
  const before = readFileSync(path);
  try {
    const out = await runCli(["config", "unset", "remember.recall"], { env: isolated.env, prefix: "tools" });
    assert.equal(out.code, 0, out.stderr);
    assert.equal(out.stdout, "remember.recall = false  (default)\n");
    assert.match(out.stderr, /no global override for remember\.recall/);
    assert.deepEqual(readFileSync(path), before);

    // A missing config file is not created by an unset either.
    const fresh = isolatedCliEnv();
    try {
      const clean = await runCli(["config", "unset", "think.mode"], { env: fresh.env, prefix: "tools" });
      assert.equal(clean.code, 0, clean.stderr);
      assert.equal(clean.stdout, "think.mode = compress  (default)\n");
      assert.equal(existsSync(join(fresh.home, "cloud.json")), false);
    } finally {
      fresh.cleanup();
    }
  } finally {
    isolated.cleanup();
  }
});

test("config unset rejects unknown, account, and malformed invocations without writing", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, { deviceId: "device-stable", think: { mode: "record" } });
  const before = readFileSync(path);
  try {
    for (const key of ["telemetry", "token", "wrapEntitlement", "deviceId", "think", "think.nope"]) {
      const out = await runCli(["config", "unset", key], { env: isolated.env, prefix: "tools" });
      assert.equal(out.code, 2);
      assert.match(out.stderr, new RegExp(`config key not settable: ${key}`));
    }
    const extra = await runCli(["config", "unset", "think.mode", "extra"], { env: isolated.env, prefix: "tools" });
    assert.equal(extra.code, 2);
    assert.match(extra.stderr, /config unset <key>/);
    assert.deepEqual(readFileSync(path), before);

    // A broken cloud.json is named, never overwritten, same as config set.
    writeFileSync(path, '{"think":{"mode":"record",},}');
    const broken = readFileSync(path);
    const out = await runCli(["config", "unset", "think.mode"], { env: isolated.env, prefix: "tools" });
    assert.equal(out.code, 1);
    assert.ok(out.stderr.includes(`${path} is not valid JSON, so Caveman left it untouched.`), out.stderr);
    assert.deepEqual(readFileSync(path), broken);
  } finally {
    isolated.cleanup();
  }
});

test("project allowlist contributes local capability sources only", async () => {
  const isolated = isolatedCliEnv({ CAVE_PIXEL_DENSITY: "max" });
  writeGlobal(isolated.home, { think: { mode: "record", core: true, toon: true } });
  const cwd = mkdtempSync(join(tmpdir(), "cave-overlay-"));
  mkdirSync(join(cwd, ".caveman"), { recursive: true });
  writeFileSync(join(cwd, ".caveman", "config.json"), JSON.stringify({
    think: { mode: "compress", core: false, toon: false, shrink: false, pixel: { density: "conservative" } },
    remember: { recall: true },
    execute: { browse_tool: false },
    deviceId: "repo-device",
  }));
  try {
    const get = await runCli(["config", "get"], { env: isolated.env, prefix: "tools", cwd });
    assert.equal(get.code, 0, get.stderr);
    assert.match(get.stdout, /^think\.mode = record  \(global\)$/m);
    assert.match(get.stdout, /^think\.core = true  \(global\)$/m);
    assert.match(get.stdout, /^think\.toon = false  \(project\)$/m);
    assert.match(get.stdout, /^think\.shrink = false  \(project\)$/m);
    assert.match(get.stdout, /^think\.pixel\.density = max  \(env\)$/m);
    assert.match(get.stdout, /^remember\.recall = true  \(project\)$/m);
    assert.match(get.stdout, /^execute\.browse_tool = false  \(project\)$/m);
  } finally {
    isolated.cleanup();
  }
});

// Hand-edited like the hooks' repo config: a BOM (or PowerShell 5.1's UTF-16LE),
// comments and trailing commas still apply the overlay.
for (const [label, encode] of [
  ["a BOM, comments and trailing commas", (text) => Buffer.from(`\uFEFF${text}`, "utf8")],
  ["UTF-16LE", (text) => Buffer.concat([Buffer.from([0xff, 0xfe]), Buffer.from(text, "utf16le")])],
]) {
  test(`project overlay with ${label} still applies`, async () => {
    const isolated = isolatedCliEnv();
    writeGlobal(isolated.home, { think: { toon: true } });
    const cwd = mkdtempSync(join(tmpdir(), "cave-overlay-"));
    mkdirSync(join(cwd, ".caveman"), { recursive: true });
    writeFileSync(join(cwd, ".caveman", "config.json"), encode('{\n  // team default\n  "think": { "toon": false, /* "//" in a value survives: */ "x": "a//b", },\n}\n'));
    try {
      const get = await runCli(["config", "get", "think.toon"], { env: isolated.env, prefix: "tools", cwd });
      assert.equal(get.code, 0, get.stderr);
      assert.match(get.stdout, /^think\.toon = false  \(project\)$/m);
    } finally {
      isolated.cleanup();
    }
  });
}

test("invalid stored mode fails closed to record and is surfaced", async () => {
  const harness = startEnvHarness({ think: { mode: "observe" } });
  try {
    const out = await runStart(harness);
    assert.equal(out.code, 0, out.stderr);
    assert.equal(out.proxyEnv.mode, "record");
    assert.match(out.stderr, /think\.mode "observe" is not a valid mode — running record \(pass-through\)/);
  } finally {
    harness.isolated.cleanup();
  }
});

test("config surface rejects account and consent keys without writing", async () => {
  const isolated = isolatedCliEnv();
  const path = writeGlobal(isolated.home, { deviceId: "device-stable" });
  const before = readFileSync(path);
  try {
    for (const key of ["telemetry", "token", "wrapEntitlement", "deviceId"]) {
      const out = await runCli(["config", "set", key, "bad"], { env: isolated.env, prefix: "tools" });
      assert.equal(out.code, 2);
      assert.match(out.stderr, new RegExp(`config key not settable: ${key}`));
      assert.deepEqual(readFileSync(path), before);
    }
  } finally {
    isolated.cleanup();
  }
});

// #1457: proxyYamlMode() read the proxy's top-level `mode:` with
// /^\s*mode\s*:/m. Under /m, `^` matches the start of EVERY line and `\s*`
// eats the indentation, so the pattern meant "`mode:` at any depth", not "a
// top-level key". caveman.yaml legitimately carries a second, nested one --
// `middleware.mode` (proxy/internal/config/middleware.go) -- and the proxy
// resolves keys by NAME (yaml.v3), so a textual first match let the two
// disagree about one file.
//
// `modeSource === "proxy-yaml"` is deliberately not stamped into CAVEMAN_MODE
// (the proxy reads the same file itself), so the resolved mode is observed
// through CAVE_ENGINE_TOON, which start derives from it at index.ts:2745.
test("start reads only the top-level proxy mode, never a nested middleware.mode", async () => {
  // Key order must not decide. yaml.v3 resolves by name -> compress; the
  // textual-first-match regex answered "record" off the nested key above it,
  // which also made `caveman status` report a mode mismatch that was not real.
  const nestedFirst = startEnvHarness({}, { yaml: "middleware:\n  mode: record\nmode: compress\n" });
  // A nested-only mode is not the proxy's mode, so it must not override the
  // resolved default (think.mode defaults to compress). Today it does: the
  // CLI resolves `pixel` from a key the proxy reads as middleware config.
  const nestedOnly = startEnvHarness({}, { yaml: "listen: 127.0.0.1:8787\nmiddleware:\n  mode: pixel\n" });
  // Guard against over-correcting to "first indented key wins": a real
  // top-level key still wins over a nested one that follows it.
  const topLevelFirst = startEnvHarness({}, { yaml: "mode: compress\nmiddleware:\n  mode: record\n" });
  try {
    const first = await runStart(nestedFirst);
    const only = await runStart(nestedOnly);
    const top = await runStart(topLevelFirst);
    assert.equal(first.code, 0, first.stderr);
    assert.equal(only.code, 0, only.stderr);
    assert.equal(top.code, 0, top.stderr);
    assert.equal(first.proxyEnv.toon, "best-of");
    assert.equal(only.proxyEnv.toon, "best-of");
    assert.equal(top.proxyEnv.toon, "best-of");
  } finally {
    nestedFirst.isolated.cleanup();
    nestedOnly.isolated.cleanup();
    topLevelFirst.isolated.cleanup();
  }
});
