// GitHub Copilot CLI always-on: after `npx skills add -a github-copilot`, the
// installer owns $COPILOT_HOME/caveman/ (the shared sessionStart hook payload)
// and $COPILOT_HOME/hooks/caveman.json, which Copilot CLI loads as a user hook.
// Stubbed npx/copilot on PATH; HOME and COPILOT_HOME are temp dirs.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { nodeStub, stubEnv } from '../../packages/cli/tests/harness/stub-bin.mjs';
import { isolatedEnv } from './_isolated-env.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const INSTALLER = path.join(ROOT, 'installer/install.js');

function fixture(t, { copilotBin = true, copilotHome = true } = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'caveman copilot '));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const home = path.join(dir, 'home');
  const root = path.join(dir, 'copilot home');
  fs.mkdirSync(home);
  const bin = path.join(dir, 'bin');
  const npxLog = path.join(dir, 'npx.json');
  // Like the real skills CLI, whose github-copilot globalSkillsDir is
  // ~/.copilot/skills: a bare ~/.copilot says nothing about the Copilot CLI.
  nodeStub(bin, 'npx', `import fs from 'node:fs'; import os from 'node:os'; import path from 'node:path';
    fs.writeFileSync(${JSON.stringify(npxLog)}, JSON.stringify(ARGV));
    fs.mkdirSync(path.join(os.homedir(), '.copilot', 'skills', 'caveman'), { recursive: true });`);
  if (copilotBin) nodeStub(bin, 'copilot', 'process.exit(0);');
  // Only the stubs (and node, which Windows shims need by name) on PATH.
  const base = Object.fromEntries(Object.entries(isolatedEnv(home)).filter(([key]) =>
    !['caveman_default_mode', 'copilot_home'].includes(key.toLowerCase())));
  const env = stubEnv(base, bin);
  if (!copilotBin) {
    env.PATH = env.PATH.split(path.delimiter)
      .filter((entry) => !['', '.'].includes(entry) &&
        !['', '.exe', '.cmd', '.bat'].some((suffix) => fs.existsSync(path.join(entry, `copilot${suffix}`)))
      ).join(path.delimiter);
  }
  if (copilotHome) env.COPILOT_HOME = root;
  else delete env.COPILOT_HOME;
  const run = (...args) => spawnSync(process.execPath, [INSTALLER, ...args, '--non-interactive'], {
    encoding: 'utf8', cwd: dir, env,
  });
  return { dir, home, root, env, run, npxLog };
}

const hookPath = (root) => path.join(root, 'hooks', 'caveman.json');
const agentPath = (root, name) => path.join(root, 'agents', `${name}.agent.md`);
const skillBody = (name) => fs.readFileSync(path.join(ROOT, 'skills', name, 'SKILL.md'), 'utf8')
  .replace(/^---\r?\n[\s\S]*?\r?\n---\r?\n/, '');

function assertAgent(root, name) {
  const contents = fs.readFileSync(agentPath(root, name), 'utf8');
  assert.match(contents, new RegExp(`^---\\nname: ${name}\\ndescription: .+\\n---\\n\\n`));
  assert.equal(contents.replace(/^---\r?\n[\s\S]*?\r?\n---\r?\n\r?\n/, ''), skillBody(name));
}

test('installs an owned sessionStart hook that injects the ruleset; rerun and uninstall keep foreign hooks', (t) => {
  const { dir, root, env, run } = fixture(t);
  const foreign = path.join(root, 'hooks', 'mine.json');
  fs.mkdirSync(path.dirname(foreign), { recursive: true });
  fs.writeFileSync(foreign, '{"version":1,"hooks":{}}\n');

  let r = run('--only', 'copilot');
  assert.equal(r.status, 0, r.stdout + r.stderr);
  const config = JSON.parse(fs.readFileSync(hookPath(root), 'utf8'));
  assert.equal(config.version, 1);
  const [entry] = config.hooks.sessionStart;
  assert.equal(entry.type, 'command');
  assert.equal(entry.timeoutSec, 10);
  assert.match(entry.bash, /caveman-host-session-start\.js'? copilot$/);
  assert.match(entry.powershell, /^node ".+caveman-host-session-start\.js" copilot$/);
  assert.deepEqual(
    Object.keys(config.hooks).sort(),
    ['postToolUse', 'sessionStart'],
    'userPromptSubmitted output is dropped by Copilot; postToolUse replaces a tool result',
  );

  // The postToolUse hook is the only Caveman compression path that survives Auto
  // model selection, so its wiring is part of the contract.
  const [postTool] = config.hooks.postToolUse;
  assert.equal(postTool.type, 'command');
  assert.match(postTool.matcher, /bash/);
  assert.match(postTool.bash, /caveman-host-post-tool-use\.js'? copilot$/);
  assert.match(postTool.powershell, /^node ".+caveman-host-post-tool-use\.js" copilot$/);

  // A small result must pass through untouched, and an unparseable payload must
  // fail toward the original rather than break the session.
  const postToolCommand = process.platform === 'win32' ? postTool.powershell : postTool.bash;
  const keep = spawnSync(postToolCommand, {
    shell: true, cwd: dir, env,
    input: JSON.stringify({ sessionId: 's', toolName: 'bash', toolResult: { resultType: 'success', textResultForLlm: 'short' } }),
    encoding: 'utf8',
  });
  assert.equal(keep.status, 0, keep.stderr);
  assert.deepEqual(JSON.parse(keep.stdout), {}, 'a small tool result must be kept');

  const broken = spawnSync(postToolCommand, { shell: true, cwd: dir, env, input: 'not json', encoding: 'utf8' });
  assert.equal(broken.status, 0, broken.stderr);
  assert.deepEqual(JSON.parse(broken.stdout), {}, 'a malformed payload must keep the original');
  assertAgent(root, 'caveman');
  assertAgent(root, 'ultracave');

  const command = process.platform === 'win32' ? entry.powershell : entry.bash;
  const sh = spawnSync(command, { shell: true, cwd: dir, env, input: JSON.stringify({ cwd: dir, source: 'startup' }), encoding: 'utf8' });
  assert.match(JSON.parse(sh.stdout).additionalContext, /CAVEMAN MODE ACTIVE — mode: caveman/);

  const before = fs.readFileSync(hookPath(root), 'utf8');
  const modeNames = ['caveman', 'ultracave', 'megacave'];
  const agentsBefore = modeNames.map((name) => fs.readFileSync(agentPath(root, name), 'utf8'));
  r = run('--only', 'copilot');
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.equal(fs.readFileSync(hookPath(root), 'utf8'), before);
  assert.deepEqual(modeNames.map((name) => fs.readFileSync(agentPath(root, name), 'utf8')), agentsBefore);
  assert.equal(fs.existsSync(path.join(root, '.caveman-copilot-cli-backups')), false);

  r = run('--uninstall');
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.equal(fs.existsSync(hookPath(root)), false);
  assert.equal(fs.existsSync(path.join(root, 'caveman')), false);
  for (const name of modeNames) assert.equal(fs.existsSync(agentPath(root, name)), false);
  assert.equal(fs.readFileSync(foreign, 'utf8'), '{"version":1,"hooks":{}}\n');
});

test('a copilot binary on PATH is detected without --only', (t) => {
  const { dir, env, npxLog } = fixture(t);
  // Keep macOS system apps (Cursor.app etc.) out of detection.
  const preload = path.join(dir, 'hide-system-apps.cjs');
  fs.writeFileSync(preload, `const fs = require('fs'); const exists = fs.existsSync; fs.existsSync = p => String(p).startsWith('/Applications/') ? false : exists(p);`);
  const r = spawnSync(process.execPath, ['--require', preload, INSTALLER, '--non-interactive'], { encoding: 'utf8', cwd: dir, env });
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.ok(JSON.parse(fs.readFileSync(npxLog, 'utf8')).includes('github-copilot'));
});

test('no Copilot CLI and no COPILOT_HOME: skills only, no hook', (t) => {
  const { home, run } = fixture(t, { copilotBin: false, copilotHome: false });
  const r = run('--only', 'copilot');
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.equal(fs.existsSync(path.join(home, '.copilot', 'skills', 'caveman')), true, 'stub wrote the skills');
  assert.equal(fs.existsSync(path.join(home, '.copilot', 'hooks', 'caveman.json')), false);
  assert.equal(fs.existsSync(path.join(home, '.copilot', 'agents')), false);
  assert.deepEqual(fs.readdirSync(path.join(home, '.copilot')), ['skills']);
});

test('--no-hooks skips the hook but still installs native agents', (t) => {
  const { root, run } = fixture(t);
  const r = run('--only', 'copilot', '--no-hooks');
  assert.equal(r.status, 0, r.stdout + r.stderr);
  assert.equal(fs.existsSync(hookPath(root)), false);
  assertAgent(root, 'caveman');
  assertAgent(root, 'ultracave');
});

test('a user file at hooks/caveman.json is never overwritten', (t) => {
  const { root, run } = fixture(t);
  fs.mkdirSync(path.dirname(hookPath(root)), { recursive: true });
  fs.writeFileSync(hookPath(root), 'mine\n');
  const r = run('--only', 'copilot');
  assert.match(r.stderr, /ownership conflict/);
  assert.equal(fs.readFileSync(hookPath(root), 'utf8'), 'mine\n');
});

test('a foreign agent file conflicts without replacement', (t) => {
  const { root, run } = fixture(t);
  const foreign = agentPath(root, 'caveman');
  fs.mkdirSync(path.dirname(foreign), { recursive: true });
  fs.writeFileSync(foreign, 'mine\n');
  const r = run('--only', 'copilot');
  assert.match(r.stderr, /ownership conflict/);
  assert.equal(fs.readFileSync(foreign, 'utf8'), 'mine\n');
});

test('uninstall preserves modified native agent files', (t) => {
  const { root, run } = fixture(t);
  const installed = run('--only', 'copilot');
  assert.equal(installed.status, 0, installed.stdout + installed.stderr);
  const modified = agentPath(root, 'caveman');
  fs.appendFileSync(modified, '\nuser change\n');
  const removed = run('--uninstall');
  assert.equal(removed.status, 1, removed.stdout + removed.stderr);
  assert.equal(fs.readFileSync(modified, 'utf8').endsWith('\nuser change\n'), true);
  assert.equal(fs.existsSync(agentPath(root, 'ultracave')), false);
  assert.equal(fs.existsSync(agentPath(root, 'megacave')), false);
});
