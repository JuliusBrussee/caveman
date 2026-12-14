'use strict';

// Oh My Pi extension for marketplace installs (`omp plugin install caveman@caveman`).
// package.json `omp.extensions` points here; the plugin root is the repo root,
// so the generated ruleset sits at src/rules/caveman-activate.md.
//
// Same behaviour as the extension installer/install.js writes for
// `--only omp`: a CAVEMAN badge on session start, and the ruleset re-appended on
// every before_agent_start so caveman stays active beyond the first prompt
// (#743). The entry text matches the installer's byte for byte, so a host that
// loads both extensions appends the ruleset once.
//
// .cjs on purpose: OMP transpiles .js as ESM.

const fs = require('fs');
const path = require('path');

const STATUS_LABEL = 'caveman';
const STATUS_TEXT = 'CAVEMAN';
const RULE_PATH = path.join(__dirname, '..', '..', 'rules', 'caveman-activate.md');

function readRule() {
  try {
    return fs.readFileSync(RULE_PATH, 'utf8');
  } catch (_) {
    return null;
  }
}

module.exports = function cavemanPlugin(pi) {
  if (!pi || typeof pi.on !== 'function') return;
  const rule = readRule();
  pi.on('session_start', async (_event, ctx) => {
    if (ctx && ctx.ui && typeof ctx.ui.setStatus === 'function') {
      ctx.ui.setStatus(STATUS_LABEL, STATUS_TEXT);
    }
  });
  // An unreadable ruleset leaves the prompt untouched; it never blocks a session.
  if (rule === null) return;
  const entry = 'CAVEMAN MODE ACTIVE - session ruleset applies.' + String.fromCharCode(10, 10) + rule;
  pi.on('before_agent_start', async (event) => {
    const base = event && Array.isArray(event.systemPrompt) ? event.systemPrompt : [];
    if (base.indexOf(entry) !== -1) return undefined;
    return { systemPrompt: base.concat([entry]) };
  });
};
