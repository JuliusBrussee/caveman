// compile.mjs — the Copilot plugin package compiler (zero-dependency, build-time).
//
// Copies the canonical response skills and the existing Copilot CLI agents into
// the installable Agent Plugins 1.0 package under `.copilot-plugin/`, so the
// published package cannot drift from its sources.
//
//   .copilot/plugin.json          the manifest source (fields shared by every surface)
//   skills/<id>/                  the canonical skills, copied byte-for-byte
//   installer/lib/copilot-agents  the agent list and descriptions the installer already ships
//
// Output is deterministic (sorted paths), so re-running on unchanged input
// produces no diff. `--check` reports any missing, stale, or extra file and
// exits non-zero without writing.
//
// Run from the CLI build/test (`node ../.copilot/compile.mjs`).

import { createRequire } from "node:module";
import { existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(here, "..");
const outputDir = join(repoRoot, ".copilot-plugin");
const require = createRequire(import.meta.url);

function die(message) {
  console.error(`copilot plugin compile failed: ${message}`);
  process.exit(1);
}

// Agent Plugins 1.0 fixes the skill and agent locations; component path fields
// such as `skills` or `agents` are a legacy-plugin feature and are rejected here
// rather than silently ignored.
const MANIFEST_KEYS = new Set([
  "$schema", "name", "version", "description", "author", "homepage",
  "repository", "license", "keywords", "extensions",
]);
const SCHEMA = "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json";
const MARKETPLACE_SCHEMA = "https://agent-plugins.org/schemas/1.0.0/marketplace.schema.json";

// The response skills this plugin ships: the `output` suite — the modes that
// work in any chat with no CLI present.
const SKILL_IDS = ["caveman", "ultracave", "megacave"];

// Copilot-only skills, authored here rather than in skills/ because no other
// host receives them. They are behaviour for this host's session, not a voice.
const COPILOT_SKILL_IDS = ["blocks"];

const manifestSourcePath = join(here, "plugin.json");
let manifestSource;
try {
  manifestSource = JSON.parse(readFileSync(manifestSourcePath, "utf8"));
} catch (error) {
  die(`.copilot/plugin.json is not valid JSON — ${error.message}`);
}
if (!manifestSource || typeof manifestSource !== "object" || Array.isArray(manifestSource)) {
  die(".copilot/plugin.json must be a JSON object");
}
const unknownKeys = Object.keys(manifestSource).filter((key) => !MANIFEST_KEYS.has(key));
if (unknownKeys.length > 0) die(`.copilot/plugin.json has unknown keys: ${unknownKeys.sort().join(", ")}`);
if (manifestSource.$schema !== SCHEMA) die(`.copilot/plugin.json $schema must be ${SCHEMA}`);
if (typeof manifestSource.name !== "string" || !/^[a-z0-9-]+$/.test(manifestSource.name)) {
  die(".copilot/plugin.json name must be a lower-case slug");
}
// The version is single-sourced from the root package so the plugin cannot
// claim a release the repository is not on.
let repoVersion;
try {
  repoVersion = JSON.parse(readFileSync(join(repoRoot, "package.json"), "utf8")).version;
} catch (error) {
  die(`cannot read the root version — ${error.message}`);
}
if (typeof repoVersion !== "string" || !/^\d+\.\d+\.\d+$/.test(repoVersion)) {
  die(`root package.json version is not a semver release: ${JSON.stringify(repoVersion)}`);
}

const agentModes = require(join(repoRoot, "installer", "lib", "copilot-agents.js")).AGENT_MODES;
if (!Array.isArray(agentModes) || agentModes.length === 0) die("installer copilot agents export no modes");
for (const agent of agentModes) {
  if (!agent || typeof agent.name !== "string" || typeof agent.description !== "string") {
    die("every installer Copilot agent needs a string name and description");
  }
  if (!SKILL_IDS.includes(agent.name)) {
    die(`installer ships an agent named ${JSON.stringify(agent.name)} with no matching plugin skill`);
  }
}

// Frontmatter is what makes a skill discoverable; a body-less or header-less
// source would publish an empty skill, so both are build errors.
function skillBody(id) {
  const skillPath = join(repoRoot, "skills", id, "SKILL.md");
  if (!existsSync(skillPath)) die(`skills/${id}/SKILL.md is missing`);
  const source = readFileSync(skillPath, "utf8");
  const frontmatter = source.match(/^---\r?\n[\s\S]*?\r?\n---(?:\r?\n|$)/);
  if (!frontmatter) die(`skills/${id}/SKILL.md has no frontmatter`);
  const body = source.slice(frontmatter[0].length);
  if (!body.trim()) die(`skills/${id}/SKILL.md has an empty body`);
  return body;
}

function agentFile(agent) {
  return `---\nname: ${agent.name}\ndescription: ${agent.description}\n---\n\n${skillBody(agent.name)}`;
}

// Every emitted file, keyed by its package-relative path.
const files = new Map();
// `version` is written in schema order so the committed manifest reads like its source.
const manifest = {};
for (const key of Object.keys(manifestSource)) {
  manifest[key] = manifestSource[key];
  if (key === "name") manifest.version = repoVersion;
}
files.set("plugin.json", JSON.stringify(manifest, null, 2) + "\n");
for (const id of SKILL_IDS) {
  for (const entry of readdirSync(join(repoRoot, "skills", id)).sort()) {
    const source = join(repoRoot, "skills", id, entry);
    if (!statSync(source).isFile()) die(`skills/${id}/${entry} is not a file; the plugin ships flat skills`);
    files.set(`skills/${id}/${entry}`, readFileSync(source, "utf8"));
  }
}
for (const id of COPILOT_SKILL_IDS) {
  const dir = join(here, "skills", id);
  if (!existsSync(dir)) die(`.copilot/skills/${id} is missing`);
  for (const entry of readdirSync(dir).sort()) {
    const source = join(dir, entry);
    if (!statSync(source).isFile()) die(`.copilot/skills/${id}/${entry} is not a file; the plugin ships flat skills`);
    files.set(`skills/${id}/${entry}`, readFileSync(source, "utf8"));
  }
  // A copied directory with no SKILL.md would publish a skill the host ignores.
  if (!files.has(`skills/${id}/SKILL.md`)) die(`.copilot/skills/${id} has no SKILL.md`);
}
for (const agent of agentModes) {
  files.set(`com.github.copilot/agents/${agent.name}.agent.md`, agentFile(agent));
}

// Copilot resolves a repository marketplace from .github/plugin/marketplace.json.
// Pointing it at this package is what keeps `plugin@marketplace` — the only form
// the CLI has not deprecated — installing the same files as a direct install.
const marketplaceSourcePath = join(here, "marketplace.json");
let marketplaceSource;
try {
  marketplaceSource = JSON.parse(readFileSync(marketplaceSourcePath, "utf8"));
} catch (error) {
  die(`.copilot/marketplace.json is not valid JSON — ${error.message}`);
}
if (!marketplaceSource || typeof marketplaceSource !== "object" || Array.isArray(marketplaceSource)) {
  die(".copilot/marketplace.json must be a JSON object");
}
if (marketplaceSource.$schema !== MARKETPLACE_SCHEMA) {
  die(`.copilot/marketplace.json $schema must be ${MARKETPLACE_SCHEMA}`);
}
if (typeof marketplaceSource.name !== "string" || !/^[a-z0-9-]+$/.test(marketplaceSource.name)) {
  die(".copilot/marketplace.json name must be a lower-case slug");
}
// The CLI rejects a catalog with no owner.
if (!marketplaceSource.owner || typeof marketplaceSource.owner !== "object" || Array.isArray(marketplaceSource.owner)) {
  die(".copilot/marketplace.json needs an owner object; the CLI rejects a catalog without one");
}
if (!Array.isArray(marketplaceSource.plugins) || marketplaceSource.plugins.length === 0) {
  die(".copilot/marketplace.json must list at least one plugin");
}
for (const plugin of marketplaceSource.plugins) {
  if (!plugin || typeof plugin.name !== "string" || typeof plugin.source !== "string") {
    die("every marketplace plugin entry needs a string name and source");
  }
  // A catalog pointing anywhere else would publish a payload other than the one
  // this compiler just built.
  if (plugin.source !== "./.copilot-plugin") {
    die(`marketplace plugin ${JSON.stringify(plugin.name)} must have source "./.copilot-plugin"`);
  }
  if (plugin.source.includes("..") || plugin.source.startsWith("/")) {
    die(`marketplace plugin ${JSON.stringify(plugin.name)} must use a relative path inside the repository`);
  }
}
const marketplace = {};
for (const [key, value] of Object.entries(marketplaceSource)) {
  if (key !== "plugins") {
    marketplace[key] = value;
    continue;
  }
  marketplace.plugins = value.map((plugin) => {
    const entry = {};
    for (const [pluginKey, pluginValue] of Object.entries(plugin)) {
      entry[pluginKey] = pluginValue;
      if (pluginKey === "name") entry.version = repoVersion;
    }
    return entry;
  });
}
const marketplacePath = join(repoRoot, ".github", "plugin", "marketplace.json");
const marketplaceJson = JSON.stringify(marketplace, null, 2) + "\n";

function walk(dir) {
  if (!existsSync(dir)) return [];
  const found = [];
  for (const entry of readdirSync(dir).sort()) {
    const full = join(dir, entry);
    if (statSync(full).isDirectory()) found.push(...walk(full));
    else found.push(relative(outputDir, full).replaceAll("\\", "/"));
  }
  return found;
}

const check = process.argv.includes("--check");
const onDisk = new Set(walk(outputDir));
const expected = new Set(files.keys());
const missing = [...expected].filter((path) => !onDisk.has(path)).sort();
const extra = [...onDisk].filter((path) => !expected.has(path)).sort();
const stale = [...expected].filter((path) =>
  onDisk.has(path)
  && readFileSync(join(outputDir, path), "utf8") !== files.get(path)).sort();

if (check) {
  if (!existsSync(marketplacePath) || readFileSync(marketplacePath, "utf8") !== marketplaceJson) {
    stale.push(".github/plugin/marketplace.json");
  }
  if (missing.length + extra.length + stale.length === 0) {
    console.error(`copilot plugin is up to date (${files.size + 1} file(s))`);
    process.exit(0);
  }
  for (const path of stale) console.error(`stale: ${path.startsWith(".github") ? path : `.copilot-plugin/${path}`}`);
  for (const path of missing) console.error(`missing: .copilot-plugin/${path}`);
  for (const path of extra) console.error(`unexpected: .copilot-plugin/${path}`);
  die("run `node .copilot/compile.mjs` and commit the result");
}

rmSync(outputDir, { recursive: true, force: true });
for (const [path, contents] of [...files].sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))) {
  const target = join(outputDir, path);
  mkdirSync(dirname(target), { recursive: true });
  writeFileSync(target, contents);
}
mkdirSync(dirname(marketplacePath), { recursive: true });
writeFileSync(marketplacePath, marketplaceJson);
console.error(
  `compiled the Copilot plugin: ${SKILL_IDS.length + COPILOT_SKILL_IDS.length} skill(s), ${agentModes.length} agent(s), version ${repoVersion}`,
);
