import test from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import {
  HARNESS_ADAPTERS,
  formatShellInvocation,
  hasTopLevelYamlKey,
  opencodeConfigDir,
  parseJsoncObject,
  readTopLevelYamlScalar,
  validateYamlStructure,
} from "../dist/harnesses/index.js";

const EXPECTED_HARNESS_IDS = [
  "aider",
  "claude",
  "codex",
  "gemini",
  "hermes",
  "kilo",
  "openclaw",
  "opencode",
  "pi",
  "qwen",
];

test("HARNESS_ADAPTERS covers all 10 supported coding agent profiles", () => {
  assert.deepEqual(Object.keys(HARNESS_ADAPTERS).sort(), EXPECTED_HARNESS_IDS);
});

// Shared contract suite run against EVERY registered HarnessAdapter.
// Guarantees env override handling, invalid-override policy, malformed config
// rejection, and honest doctor() verdicts derived from the same primitives.
function registerHarnessContractSuite(adapter) {
  test(`harness contract [${adapter.id}]: env override resolves configDir, configPath, and pluginPath consistently`, () => {
    const root = mkdtempSync(join(tmpdir(), `caveman-harness-${adapter.id}-`));
    try {
      const env = { [adapter.envOverrideVar]: root };
      const dir = adapter.resolveConfigDir(env, "linux");
      const canonicalRoot = adapter.strictEnvOverride ? realpathSync(root) : resolve(root);
      assert.ok(
        dir === canonicalRoot || dir.startsWith(`${canonicalRoot}/`) || dir.startsWith(`${canonicalRoot}\\`),
        `expected ${dir} inside ${canonicalRoot}`,
      );
      assert.ok(adapter.resolveConfigPath(env, "linux").startsWith(dir));
      assert.ok(adapter.resolveNativePluginPath(env, "linux").startsWith(dir));

      const doc = adapter.doctor(env, "linux");
      assert.equal(doc.id, adapter.id);
      assert.equal(doc.configDir, dir);
      assert.equal(doc.configPath, adapter.resolveConfigPath(env, "linux"));
      assert.equal(doc.pluginPath, adapter.resolveNativePluginPath(env, "linux"));
      assert.equal(doc.configExists, false);
      assert.equal(doc.pluginExists, false);
      assert.equal(doc.configValid, true);
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });

  test(`harness contract [${adapter.id}]: empty/invalid env override honors adapter policy`, () => {
    if (adapter.strictEnvOverride) {
      assert.throws(() => adapter.resolveConfigDir({ [adapter.envOverrideVar]: "/nonexistent/caveman-missing-dir" }, "linux"));
    } else {
      const emptyEnv = { [adapter.envOverrideVar]: "" };
      const defaultEnv = {};
      assert.equal(
        adapter.resolveConfigDir(emptyEnv, "linux"),
        adapter.resolveConfigDir(defaultEnv, "linux"),
      );
    }
  });

  test(`harness contract [${adapter.id}]: doctor reports broken config honestly and rejects malformed overlays`, () => {
    const root = mkdtempSync(join(tmpdir(), `caveman-harness-bad-${adapter.id}-`));
    try {
      const env = { [adapter.envOverrideVar]: root };
      const dir = adapter.resolveConfigDir(env, "linux");
      mkdirSync(dir, { recursive: true });
      const broken = adapter.id === "hermes" || adapter.id === "aider"
        ? "mcp_servers: { broken"
        : adapter.id === "codex"
          ? "[unclosed_table"
          : "{ broken json";
      const validation = adapter.validateConfigText(broken);
      assert.equal(validation.ok, false);
      assert.ok(validation.errors.length > 0);

      writeFileSync(adapter.resolveConfigPath(env, "linux"), broken, "utf8");
      const doc = adapter.doctor(env, "linux");
      assert.equal(doc.configExists, true);
      assert.equal(doc.configValid, false);
      assert.ok(doc.errors.length > 0);
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
}

for (const adapter of Object.values(HARNESS_ADAPTERS)) {
  registerHarnessContractSuite(adapter);
}

test("opencodeConfigDir preserves trailing spaces in OPENCODE_CONFIG_DIR (#1485)", () => {
  const withTrailingSpace = join(tmpdir(), "opencode-dir-space ");
  const resolved = opencodeConfigDir({ OPENCODE_CONFIG_DIR: withTrailingSpace }, "linux");
  assert.equal(resolved, resolve(withTrailingSpace));
  assert.ok(resolved.endsWith(" "), `expected trailing space preserved, got ${JSON.stringify(resolved)}`);
});

test("opencodeAdapter prefers opencode.jsonc over opencode.json when present", () => {
  const root = mkdtempSync(join(tmpdir(), "caveman-opencode-jsonc-"));
  try {
    const env = { OPENCODE_CONFIG_DIR: root };
    assert.equal(HARNESS_ADAPTERS.opencode.resolveConfigPath(env), join(root, "opencode.json"));
    const jsoncPath = join(root, "opencode.jsonc");
    writeFileSync(jsoncPath, "{\n  // comment\n  \"mcp\": {},\n}\n", "utf8");
    assert.equal(HARNESS_ADAPTERS.opencode.resolveConfigPath(env), jsoncPath);
    const doc = HARNESS_ADAPTERS.opencode.doctor(env);
    assert.equal(doc.configExists, true);
    assert.equal(doc.configValid, true);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("hermesAdapter resolves win32 LOCALAPPDATA fallback and %VAR% overrides", () => {
  const base = HARNESS_ADAPTERS.hermes.resolveConfigDir({ LOCALAPPDATA: "C:/Users/dev/AppData/Local" }, "win32");
  assert.ok(base.endsWith("hermes"));
  const expanded = HARNESS_ADAPTERS.hermes.resolveConfigDir(
    { HERMES_HOME: "%CUSTOM_ROOT%/hermes-cfg", CUSTOM_ROOT: "/tmp/hroot" },
    "win32",
  );
  assert.equal(expanded, resolve("/tmp/hroot/hermes-cfg"));
});

test("parseJsoncObject handles comments, trailing commas, reordered keys, and rejects non-objects", () => {
  const a = parseJsoncObject(`{\n  // header\n  "b": 2,\n  /* block */\n  "a": "http://example.com//not-a-comment",\n}`);
  assert.equal(a.ok, true);
  assert.deepEqual(a.value, { a: "http://example.com//not-a-comment", b: 2 });

  const nonObject = parseJsoncObject("[1, 2, 3]");
  assert.equal(nonObject.ok, false);
});

test("parseJsoncObject keeps trailing-comma look-alikes inside string values", () => {
  const r = parseJsoncObject(`{ "cmd": "echo ,}", /* jsonc */ "list": [1, 2,], "tail": "a,]", }`);
  assert.equal(r.ok, true);
  assert.deepEqual(r.value, { cmd: "echo ,}", list: [1, 2], tail: "a,]" });
});

test("readTopLevelYamlScalar ignores nested keys and skips directives (#1457)", () => {
  const yaml = [
    "%YAML 1.2",
    "---",
    "middleware:",
    "  mode: balanced",
    "mode: aggressive # top-level wins",
  ].join("\n");
  assert.equal(readTopLevelYamlScalar(yaml, "mode"), "aggressive");

  const nestedOnly = "middleware:\n  mode: balanced\n";
  assert.equal(readTopLevelYamlScalar(nestedOnly, "mode"), undefined);
});

test("hasTopLevelYamlKey and validateYamlStructure handle block and flow YAML", () => {
  assert.equal(hasTopLevelYamlKey("mcp_servers: {}\n", "mcp_servers"), true);
  assert.equal(hasTopLevelYamlKey("nested:\n  mcp_servers: {}\n", "mcp_servers"), false);
  assert.equal(validateYamlStructure("mcp_servers:\n  caveman:\n    command: caveman\n").ok, true);
  assert.equal(validateYamlStructure("mcp_servers:\n\tbad: true\n").ok, false);
  assert.equal(validateYamlStructure("mcp_servers: { unclosed: true\n").ok, false);
});

test("formatShellInvocation escapes POSIX and Windows PowerShell safely and rejects newlines", () => {
  assert.equal(
    formatShellInvocation(["caveman", "wrap", "path with 'quotes'"], "linux"),
    "caveman wrap 'path with '\\''quotes'\\'''",
  );
  assert.equal(
    formatShellInvocation(["C:\\Program Files\\caveman.exe", "it's"], "win32"),
    "& 'C:\\Program Files\\caveman.exe' 'it''s'",
  );
  assert.throws(() => formatShellInvocation(["caveman", "bad\ninjection"], "linux"));
});
