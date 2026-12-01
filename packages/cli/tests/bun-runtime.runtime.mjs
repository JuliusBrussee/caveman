// Real Bun coverage for the built CLI. The rest of this suite runs under Node,
// so a Bun-only failure (a missing Node shim, a Node-only assumption in a
// launch path) would otherwise stay invisible. Gated on CAVEMAN_TEST_BUN like
// the installer's real-Bun tests; CI sets it when Bun is installed.
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { cpSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const cli = join(here, "..", "dist", "index.js");
const bun = process.env.CAVEMAN_TEST_BUN;

function runBun(args, { input, env }) {
  return new Promise((resolve, reject) => {
    const child = spawn(bun, [cli, ...args], { env });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("error", reject);
    child.on("exit", (code) => resolve({ code, stdout, stderr }));
    if (input === undefined) child.stdin.end();
    else child.stdin.end(input);
  });
}

// A HOME and a PATH that contain no node, npx, npm or bun. Bun itself is
// spawned by absolute path, so anything the CLI launches must be resolved
// without those names.
function isolatedEnv() {
  const home = mkdtempSync(join(tmpdir(), "caveman-bun-cli-"));
  const bin = join(home, "bin");
  return {
    ...process.env,
    HOME: home,
    USERPROFILE: home,
    CAVEMAN_HOME: join(home, ".caveman"),
    PATH: bin,
    DO_NOT_TRACK: "1",
    NO_COLOR: "1",
  };
}

test("status runs under Bun with no node or npx on PATH", { skip: !bun }, async () => {
  const out = await runBun(["status", "--json"], { env: isolatedEnv() });
  assert.equal(out.code, 0, out.stderr);
  const status = JSON.parse(out.stdout);
  assert.equal(typeof status.mode, "string");
  assert.ok(Array.isArray(status.off_states));
});

test("compress runs under Bun and forwards the engine's compressed bytes", { skip: !bun }, async () => {
  const engineDir = mkdtempSync(join(tmpdir(), "caveman-bun-engine-"));
  const engine = join(engineDir, "caveman-engine");
  writeFileSync(engine, `#!/bin/sh\n/bin/cat >/dev/null\nprintf '{"compressed":true}'\nprintf '{"ratio":0.8,"basis":"inferred"}' 1>&2\n`, { mode: 0o755 });
  const out = await runBun(["compress"], {
    input: '{"results":[1,2,3]}',
    env: { ...isolatedEnv(), CAVEMAN_ENGINE_BIN: engine },
  });
  assert.equal(out.code, 0, out.stderr);
  assert.equal(out.stdout, '{"compressed":true}');
  assert.equal(JSON.parse(out.stderr).ratio, 0.8);
});

// Bun links a global bin straight to the package's JS file, shebang included.
// On a machine without Node that shebang kills the command, so setup replaces
// the link with a launcher naming the Bun executable that installed it.
test("a Bun global link becomes a launcher that runs without node on PATH", { skip: !bun }, async () => {
  const home = mkdtempSync(join(tmpdir(), "caveman-bun-link-"));
  const target = join(home, "node_modules", "@caveman-ai", "cli", "dist", "index.js");
  cpSync(join(here, "..", "dist"), dirname(target), { recursive: true });
  cpSync(join(here, "..", "package.json"), join(home, "node_modules", "@caveman-ai", "cli", "package.json"));
  const link = join(home, "bin", "caveman");
  const alias = join(home, "bin", "cave");
  mkdirSync(dirname(link));
  symlinkSync(target, link);
  symlinkSync(target, alias);
  const script = join(home, "wrap.mjs");
  writeFileSync(script, `const mod = await import(process.argv[4]);\nfor (const link of process.argv.slice(2, 4)) mod.wrapBunInstalledCommand(link);\n`);
  const wrapped = spawnSync(bun, [script, link, alias, pathToFileURL(cli).href], {
    env: { ...process.env, HOME: home, PATH: "" }, encoding: "utf8", timeout: 30000,
  });
  assert.equal(wrapped.status, 0, wrapped.stderr);
  for (const command of [link, alias]) {
    assert.equal(lstatSync(command).isSymbolicLink(), false);
    const launcher = readFileSync(command, "utf8");
    assert.match(launcher, /^#!\/bin\/sh\n/);
    assert.ok(launcher.includes(realpathSync(bun)), launcher);
    const out = spawnSync(command, ["--version"], {
      env: { HOME: home, PATH: "", DO_NOT_TRACK: "1", NO_COLOR: "1" }, encoding: "utf8", timeout: 30000,
    });
    assert.equal(out.status, 0, out.stderr);
    assert.equal(JSON.parse(out.stdout).version, JSON.parse(readFileSync(join(here, "..", "package.json"), "utf8")).version);
  }
});

test("setup from bunx hands off to a Bun global install, not npm", { skip: !bun }, async () => {
  const env = isolatedEnv();
  const cached = join(env.HOME, ".bunx-1000", "@caveman-ai", "cli@5.1.0", "node_modules", "@caveman-ai", "cli");
  cpSync(join(here, "..", "dist"), join(cached, "dist"), { recursive: true });
  cpSync(join(here, "..", "package.json"), join(cached, "package.json"));
  const out = await new Promise((resolve, reject) => {
    const child = spawn(bun, [join(cached, "dist", "index.js"), "setup", "--dry-run"], { env });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("error", reject);
    child.on("exit", (code) => resolve({ code, stdout, stderr }));
  });
  assert.equal(out.code, 0, out.stderr);
  assert.match(out.stdout, /RUN +bun add -g @caveman-ai\/cli@\d+\.\d+\.\d+ +the caveman command, kept after this run/);
  assert.doesNotMatch(out.stdout, /npm install/);
});
