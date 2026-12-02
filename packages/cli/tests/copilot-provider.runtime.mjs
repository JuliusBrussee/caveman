import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { runCli } from "./_cli.mjs";

const here = dirname(fileURLToPath(import.meta.url));

function fixture() {
  const root = mkdtempSync(join(here, ".copilot-provider-test-"));
  const home = join(root, "user home");
  const copilotHome = join(root, "copilot home");
  const cavemanHome = join(root, "caveman home");
  mkdirSync(home, { recursive: true });
  mkdirSync(copilotHome, { recursive: true });
  mkdirSync(cavemanHome, { recursive: true });

  const env = {
    ...process.env,
    HOME: home,
    USERPROFILE: home,
    CAVEMAN_HOME: cavemanHome,
    COPILOT_HOME: copilotHome,
    CAVEMAN_LISTEN: "127.0.0.1:8799",
    NO_COLOR: "1",
    CI: "1",
  };
  delete env.COPILOT_PROVIDERS_CONFIG;

  const providersPath = join(copilotHome, "providers.json");
  const ownershipPath = () => join(cavemanHome, "integrations", "copilot-provider", "caveman.json");
  const readProviders = () => JSON.parse(readFileSync(providersPath, "utf8"));
  const writeProviders = (value) => writeFileSync(providersPath, JSON.stringify(value, null, 2) + "\n");
  const cleanup = () => rmSync(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 50 });
  return { root, home, copilotHome, cavemanHome, env, providersPath, ownershipPath, readProviders, writeProviders, cleanup };
}

function install(env, ...flags) {
  return runCli(["provider", "install", "copilot", ...flags], { env, prefix: "tools" });
}

function uninstall(env, ...flags) {
  return runCli(["provider", "uninstall", "copilot", ...flags], { env, prefix: "tools" });
}

test("provider install writes an owned entry and leaves siblings and unknown keys alone", async () => {
  const f = fixture();
  try {
    f.writeProviders({
      providers: [{ name: "ollama", type: "openai", baseUrl: "http://127.0.0.1:11434/v1" }],
      models: [{ id: "qwen3:8b", provider: "ollama" }],
      note: "keep me",
    });
    const result = await install(f.env, "--model", "gpt-4.1");
    assert.equal(result.code, 0, result.stderr);

    const written = f.readProviders();
    assert.deepEqual(written.providers.map((entry) => entry.name), ["ollama", "caveman"]);
    assert.deepEqual(
      written.providers.find((entry) => entry.name === "caveman"),
      { name: "caveman", type: "openai", baseUrl: "http://127.0.0.1:8799/compat/v1" },
    );
    assert.deepEqual(written.models, [
      { id: "qwen3:8b", provider: "ollama" },
      { id: "gpt-4.1", provider: "caveman" },
    ]);
    assert.equal(written.note, "keep me", "unknown top-level keys must survive");
    assert.equal(statSync(f.providersPath).mode & 0o777, 0o600, "the registry can hold credentials, so keep it private");

    const owner = JSON.parse(readFileSync(f.ownershipPath(), "utf8"));
    assert.deepEqual(owner.models, ["gpt-4.1"]);
    assert.equal(owner.provider.baseUrl, "http://127.0.0.1:8799/compat/v1");
  } finally {
    f.cleanup();
  }
});

test("provider install is idempotent and additive, and follows a moved listener", async () => {
  const f = fixture();
  try {
    assert.equal((await install(f.env, "--model", "a")).code, 0);
    assert.equal((await install(f.env, "--model", "b")).code, 0);
    assert.equal((await install(f.env, "--model", "b")).code, 0, "a repeat must not duplicate");
    assert.deepEqual(f.readProviders().models.map((entry) => entry.id), ["a", "b"]);
    assert.deepEqual(JSON.parse(readFileSync(f.ownershipPath(), "utf8")).models, ["a", "b"]);

    const moved = { ...f.env, CAVEMAN_LISTEN: "127.0.0.1:9000" };
    assert.equal((await install(moved, "--model", "a")).code, 0);
    assert.equal(
      f.readProviders().providers.find((entry) => entry.name === "caveman").baseUrl,
      "http://127.0.0.1:9000/compat/v1",
      "a moved proxy is the same provider, so the base URL is refreshed",
    );
  } finally {
    f.cleanup();
  }
});

test("provider install refuses to replace a provider Caveman did not write", async () => {
  const f = fixture();
  const foreign = {
    providers: [{ name: "caveman", type: "openai", baseUrl: "http://elsewhere.invalid/v1", apiKey: "theirs" }],
    models: [{ id: "theirs", provider: "caveman" }],
  };
  f.writeProviders(foreign);
  try {
    const result = await install(f.env, "--model", "gpt-4.1");
    assert.equal(result.code, 1, result.stderr);
    assert.match(result.stderr, /did not write|refusing/i);
    assert.deepEqual(f.readProviders(), foreign, "the foreign entry must be byte-identical afterwards");
    assert.equal(existsSync(f.ownershipPath()), false);
  } finally {
    f.cleanup();
  }
});

test("provider uninstall removes only the Caveman entry", async () => {
  const f = fixture();
  try {
    f.writeProviders({
      providers: [{ name: "ollama", type: "openai", baseUrl: "http://127.0.0.1:11434/v1" }],
      models: [{ id: "qwen3:8b", provider: "ollama" }],
    });
    assert.equal((await install(f.env, "--model", "gpt-4.1")).code, 0);
    const result = await uninstall(f.env);
    assert.equal(result.code, 0, result.stderr);

    const written = f.readProviders();
    assert.deepEqual(written.providers.map((entry) => entry.name), ["ollama"]);
    assert.deepEqual(written.models, [{ id: "qwen3:8b", provider: "ollama" }]);
    assert.equal(existsSync(f.ownershipPath()), false);
  } finally {
    f.cleanup();
  }
});

test("provider uninstall preserves an entry that changed", async () => {
  const f = fixture();
  try {
    assert.equal((await install(f.env, "--model", "gpt-4.1")).code, 0);
    const changed = f.readProviders();
    changed.providers.find((entry) => entry.name === "caveman").type = "anthropic";
    f.writeProviders(changed);

    const result = await uninstall(f.env);
    assert.equal(result.code, 1, result.stderr);
    assert.match(result.stderr, /changed or is absent|preserving/i);
    assert.equal(f.readProviders().providers.some((entry) => entry.name === "caveman"), true);
    assert.equal(existsSync(f.ownershipPath()), true);
  } finally {
    f.cleanup();
  }
});

test("provider honours COPILOT_PROVIDERS_CONFIG and refuses a malformed registry", async () => {
  const f = fixture();
  try {
    const override = join(f.root, "alt-providers.json");
    const env = { ...f.env, COPILOT_PROVIDERS_CONFIG: override };
    assert.equal((await install(env, "--model", "gpt-4.1")).code, 0);
    assert.equal(existsSync(override), true, "the explicit file wins over the default location");
    assert.equal(existsSync(f.providersPath), false);

    const broken = join(f.root, "broken.json");
    writeFileSync(broken, "{ not json");
    const result = await install({ ...f.env, COPILOT_PROVIDERS_CONFIG: broken }, "--model", "x");
    assert.equal(result.code, 1);
    assert.match(result.stderr, /not valid JSON/i);
    assert.equal(readFileSync(broken, "utf8"), "{ not json", "a malformed file is never rewritten");
  } finally {
    f.cleanup();
  }
});

test("provider usage errors exit 2", async () => {
  const f = fixture();
  try {
    const noModel = await install(f.env);
    assert.equal(noModel.code, 2);
    assert.match(noModel.stderr, /--model/i);

    const wrongTarget = await runCli(["provider", "install", "claude", "--model", "x"], { env: f.env, prefix: "tools" });
    assert.equal(wrongTarget.code, 2);
    assert.match(wrongTarget.stderr, /copilot only/i);

    const noVerb = await runCli(["provider"], { env: f.env, prefix: "tools" });
    assert.equal(noVerb.code, 2);
    assert.match(noVerb.stderr, /usage:/i);
  } finally {
    f.cleanup();
  }
});