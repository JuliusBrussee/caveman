import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..');

function readPackage(...parts) {
  return JSON.parse(fs.readFileSync(path.join(ROOT, ...parts, 'package.json'), 'utf8'));
}

function packageBins(pkg) {
  if (typeof pkg.bin === 'string') {
    return { [pkg.name.replace(/^@[^/]+\//, '')]: pkg.bin };
  }
  return pkg.bin ?? {};
}

test('installer bin does not collide with the bundled CLI', () => {
  const installer = readPackage();
  const cli = readPackage('packages', 'cli');
  const installerBins = Object.entries(packageBins(installer));

  assert.deepEqual(
    installerBins.map(([, target]) => target),
    ['./installer/install.js'],
    'the GitHub package must expose only the unified installer',
  );

  const cliBinNames = new Set(Object.keys(packageBins(cli)));
  for (const [name] of installerBins) {
    assert.equal(
      cliBinNames.has(name),
      false,
      `installer bin ${name} is overwritten by @caveman-ai/cli during npm exec`,
    );
  }
});

// Claude Code installs a plugin's root dependencies only from a bun or npm
// lockfile, and only while it lists the same dependencies as package.json.
// Otherwise every plugin user sees a permanent note in /plugin > Errors (#1307).
test('root npm lockfile matches package.json', () => {
  const { dependencies } = readPackage();
  const lock = JSON.parse(fs.readFileSync(path.join(ROOT, 'package-lock.json'), 'utf8'));

  assert.ok([2, 3].includes(lock.lockfileVersion), 'Claude Code reads npm lockfile versions 2 and 3');
  assert.deepEqual(
    lock.packages[''].dependencies,
    dependencies,
    'run `npm install --package-lock-only --ignore-scripts` at the root and commit package-lock.json',
  );
  for (const name of Object.keys(dependencies)) {
    const locked = lock.packages[`node_modules/${name}`];
    assert.match(locked?.resolved ?? '', /^https:\/\/registry\.npmjs\.org\//, `${name} must resolve to a registry package`);
    assert.ok(locked.integrity, `${name} must have an integrity hash`);
  }
});
