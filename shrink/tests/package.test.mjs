import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const packageRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");

// npm writes prepack output to stdout ahead of the JSON manifest, and npm 12
// returns an object keyed by package name where older versions return an array
// of one entry. The manifest is always the pretty-printed JSON that starts on
// its own line, so parse from that line and normalize both shapes.
function packManifest(stdout) {
  const lines = stdout.split("\n");
  const start = lines.findIndex((line) => line === "[" || line === "{");
  assert.notEqual(start, -1, `no JSON manifest in npm pack output: ${stdout}`);
  const parsed = JSON.parse(lines.slice(start).join("\n"));
  return Array.isArray(parsed) ? parsed[0] : Object.values(parsed)[0];
}

// npm is npm.cmd on Windows, and spawning a .cmd requires a shell there.
const isWindows = process.platform === "win32";
const npmBin = isWindows ? "npm.cmd" : "npm";

test("packed caveman-shrink installs and launches an explicit verified binary", () => {
  const root = mkdtempSync(join(tmpdir(), "caveman-shrink-package-"));
  const packed = join(root, "packed");
  const consumer = join(root, "consumer");
  try {
    mkdirSync(packed, { recursive: true });
    const env = { ...process.env, NPM_CONFIG_CACHE: join(root, "npm-cache") };
    const pack = spawnSync(npmBin, ["pack", "--json", "--pack-destination", packed], {
      cwd: packageRoot,
      env,
      encoding: "utf8",
      shell: isWindows,
    });
    assert.equal(pack.status, 0, pack.stderr);
    const metadata = packManifest(pack.stdout);
    const names = new Set(metadata.files.map((entry) => entry.path));
    assert.ok(names.has("bin/caveman-shrink.mjs"));
    assert.ok(names.has("bin/binary-installer.generated.mjs"));
    assert.ok(names.has("bin/release.generated.mjs"));

    const tarball = join(packed, metadata.filename);
    const install = spawnSync(npmBin, [
      "install", "--ignore-scripts", "--no-audit", "--no-fund", "--prefix", consumer, tarball,
    ], { env, encoding: "utf8", shell: isWindows });
    assert.equal(install.status, 0, install.stderr);

    const manifest = JSON.parse(readFileSync(join(consumer, "node_modules", "caveman-shrink", "package.json"), "utf8"));
    assert.equal(manifest.name, "caveman-shrink");
    const launcher = join(consumer, "node_modules", "caveman-shrink", manifest.bin["caveman-shrink"]);
    const smoke = spawnSync(process.execPath, [launcher, "--version"], {
      env: { ...process.env, CAVEMAN_SHRINK_BIN: process.execPath },
      encoding: "utf8",
    });
    assert.equal(smoke.status, 0, smoke.stderr);
    assert.match(smoke.stdout, /^v\d+\./);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
