// Antigravity CLI detection must find `agy` where Google's installer puts
// it, not only on PATH. See issue #1630.
//
// Google's Antigravity CLI installer drops the binary in ~/.local/bin on
// Linux/macOS and %LOCALAPPDATA%\Antigravity on Windows, and neither location
// is on PATH in every shell the installer runs in (a fresh shell, a
// non-interactive `sh -c`, or rc files that were never reloaded). The old
// probe was `command:agy` only, so an installed `agy` went undetected and the
// user saw no Antigravity install at all. The installer now also probes those
// documented locations and invokes the resolved binary for the plugin
// install, the plugin list probe, and the uninstall.
//
// A fake `agy` stands in for the real CLI: it records its arguments in
// CAVEMAN_TEST_RECORD and answers `plugin list` with a plugin list that
// names caveman, so the uninstall probe sees an installed plugin.

import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { isolatedEnv } from './_isolated-env.mjs';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(HERE, '..', '..');
const INSTALLER = path.join(REPO_ROOT, 'installer', 'install.js');
const IS_WIN = process.platform === 'win32';

function freshTmpDir() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'caveman-agy-'));
}

// Write a fake `agy` at `file`. The fake answers `plugin list` with a list
// that names caveman, and records every other call's arguments in
// CAVEMAN_TEST_RECORD.
//
// On Windows the installer starts a `.cmd` file only when it is a Node shim.
// `portableInvocation` reads the shim, finds the script, and starts it with
// `process.execPath`. So the Windows fake is `agy.js` plus a shim in the shape
// that `parseWindowsNodeShim` accepts. The off-PATH Windows location is a
// real `agy.exe`, which no script can stand in for, so the off-PATH tests
// that EXECUTE the fake run on POSIX only; the Windows dry run below only
// needs the file to exist for detection.
function writeFakeAgy(file, options = {}) {
  const { exitCode = 0 } = options;
  if (IS_WIN) {
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file.replace(/\.exe$/, '.js'),
      "const fs = require('node:fs');\n"
      + 'const args = process.argv.slice(2);\n'
      + "if (args[0] === 'plugin' && args[1] === 'list') { console.log('{\"name\": \"caveman\"}'); process.exit(0); }\n"
      + 'const lines = [...args];\n'
      + "fs.appendFileSync(process.env.CAVEMAN_TEST_RECORD, lines.join('\\n') + '\\n');\n"
      + `process.exit(${exitCode});\n`);
    fs.writeFileSync(file.replace(/\.exe$/, '.cmd'),
      '@echo off\r\n'
      + '"%~dp0\\node.exe" "%~dp0\\agy.js" %*\r\n');
  } else {
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file,
      '#!/bin/sh\n'
      + 'if [ "$1" = plugin ] && [ "$2" = list ]; then echo \'{"name": "caveman"}\'; exit 0; fi\n'
      + '{\n'
      + '  for a in "$@"; do echo "$a"; done\n'
      + '} >> "$CAVEMAN_TEST_RECORD"\n'
      + `exit ${exitCode}\n`);
    fs.chmodSync(file, 0o755);
  }
  return file;
}

// A fake `agy` on PATH, in its own directory. The directory goes first in
// PATH, and the first match wins. Thus a real `agy` on the machine needs no
// removal.
function fakeAgyOnPath(root, options = {}) {
  const dir = path.join(root, 'fake-bin');
  fs.mkdirSync(dir, { recursive: true });
  writeFakeAgy(path.join(dir, IS_WIN ? 'agy.exe' : 'agy'), options);
  return dir;
}

function runInstaller(root, args, binDirs = [], extraEnv = {}) {
  const home = path.join(root, 'home');
  fs.mkdirSync(home, { recursive: true });
  const record = path.join(root, 'record.txt');
  const r = spawnSync(process.execPath, [
    INSTALLER, ...args,
    '--config-dir', path.join(root, 'claude'),
    '--no-mcp-shrink',
  ], {
    env: {
      ...isolatedEnv(home, binDirs),
      CAVEMAN_TEST_RECORD: record,
      ...extraEnv,
    },
    input: '',
    encoding: 'utf8',
  });
  return { result: r, record, home };
}

function tokens(record) {
  return fs.readFileSync(record, 'utf8')
    .split(/\r?\n/)
    .filter(Boolean)
    .join(' ')
    .split(/\s+/)
    .filter(Boolean);
}

// ── 1. Detection: `agy` installed at its documented location, off PATH.
//      A default run (no --only) must detect it — with --only the user opts
//      in explicitly, so that would not prove detection. The dry run prints
//      the resolved binary in the would-run line and starts nothing. ──
test('antigravity install detects agy at its install location without PATH', () => {
  const root = freshTmpDir();
  try {
    const home = path.join(root, 'home');
    let agyPath;
    let extraEnv = {};
    if (IS_WIN) {
      // A dummy file is enough: detection only checks that it exists, and
      // the dry run never executes it.
      const localAppData = path.join(root, 'local-app-data');
      agyPath = path.join(localAppData, 'Antigravity', 'agy.exe');
      fs.mkdirSync(path.dirname(agyPath), { recursive: true });
      fs.writeFileSync(agyPath, 'not a real binary\n');
      extraEnv = { LOCALAPPDATA: localAppData };
    } else {
      agyPath = writeFakeAgy(path.join(home, '.local', 'bin', 'agy'));
    }
    const { result, record } = runInstaller(root, ['--dry-run', '--non-interactive'], [], extraEnv);
    assert.notEqual(result.status, 2, `argv error: ${result.stderr}`);
    assert.match(result.stdout, /Antigravity CLI detected/);
    assert.ok(result.stdout.includes(`would run: ${agyPath} plugin install '<staging>/caveman'`),
      `dry-run line does not use the resolved agy binary: ${result.stdout}`);
    assert.match(result.stdout, /installed/i);
    assert.equal(fs.existsSync(record), false, 'dry run started agy');
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// ── 2. Install with `agy` only at ~/.local/bin/agy (POSIX). The install must
//      succeed: a bare `agy` would fail with ENOENT there, so success proves
//      the resolved path was used. A real `agy.exe` cannot be faked on
//      Windows, so this execution path is POSIX-only. ──
test('antigravity install runs the off-PATH agy binary', { skip: IS_WIN }, () => {
  const root = freshTmpDir();
  try {
    const home = path.join(root, 'home');
    const agyPath = writeFakeAgy(path.join(home, '.local', 'bin', 'agy'));
    assert.ok(agyPath);
    const { result, record } = runInstaller(root, ['--only', 'antigravity-cli', '--force', '--non-interactive']);
    assert.notEqual(result.status, 2, `argv error: ${result.stderr}`);
    assert.equal(result.status, 0, `installer must exit 0: ${result.stdout}${result.stderr}`);
    assert.match(result.stdout, /Antigravity CLI detected/);
    assert.match(result.stdout, /installed/i);
    const t = tokens(record);
    assert.ok(t.includes('plugin') && t.includes('install'), `agy was not asked to install the plugin: ${t.join(' ')}`);
    assert.ok(t.some((tok) => tok.endsWith('/caveman')), `plugin directory missing: ${t.join(' ')}`);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// ── 3. Install with `agy` on PATH still works, and the bare name is used. ──
test('antigravity install still works with agy on PATH', () => {
  const root = freshTmpDir();
  try {
    const fakeBin = fakeAgyOnPath(root);
    const { result, record } = runInstaller(root, ['--only', 'antigravity-cli', '--force', '--non-interactive'], [fakeBin]);
    assert.notEqual(result.status, 2, `argv error: ${result.stderr}`);
    assert.equal(result.status, 0, `installer must exit 0: ${result.stdout}${result.stderr}`);
    assert.match(result.stdout, /installed/i);
    const t = tokens(record);
    assert.ok(t.includes('plugin') && t.includes('install'), `agy was not asked to install the plugin: ${t.join(' ')}`);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// ── 4. Uninstall with `agy` only at ~/.local/bin/agy (POSIX). The plugin
//      list probe must find the installed plugin through the resolved binary
//      and uninstall it. ──
test('antigravity uninstall finds the plugin through the off-PATH agy binary', { skip: IS_WIN }, () => {
  const root = freshTmpDir();
  try {
    const home = path.join(root, 'home');
    writeFakeAgy(path.join(home, '.local', 'bin', 'agy'));
    const { result, record } = runInstaller(root, ['--uninstall', '--non-interactive']);
    assert.equal(result.status, 0, `uninstall must exit 0: ${result.stdout}${result.stderr}`);
    assert.match(result.stdout, /removed the Antigravity CLI plugin/);
    assert.match(tokens(record).join(' '), /plugin uninstall caveman/);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

// ── 5. A failing `agy plugin install` is reported, not swallowed. ──
test('antigravity install reports a failure when agy rejects the install', { skip: IS_WIN }, () => {
  const root = freshTmpDir();
  try {
    const home = path.join(root, 'home');
    writeFakeAgy(path.join(home, '.local', 'bin', 'agy'), { exitCode: 1 });
    const { result, record } = runInstaller(root, ['--only', 'antigravity-cli', '--force', '--non-interactive']);
    assert.equal(result.status, 1, `installer must exit 1 when its only agent fails: ${result.stdout}${result.stderr}`);
    assert.match(result.stdout + result.stderr, /agy plugin install failed/);
    assert.ok(fs.existsSync(record), 'fake agy did not start');
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});
