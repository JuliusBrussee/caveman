#!/usr/bin/env node
// caveman-stats — read the active Claude Code session log, print real token
// usage and mode attribution. A transcript alone cannot establish savings.
//
// Run directly:    node src/hooks/caveman-stats.js  (installed: next to the
//                  other hooks, wherever the installer or plugin put them)
// Inside Claude:   /caveman-stats triggers this via the UserPromptSubmit hook.
// Hook integration passes --session-file <transcript_path> so we always read
// the active session, not whichever JSONL was modified most recently.
// SessionEnd:      `--record` reads the hook payload on stdin and appends one
//                  snapshot to the lifetime history, silently, always exit 0.

const fs = require('fs');
const path = require('path');
const os = require('os');
// caveman-config.js is a mandatory sibling, but an incomplete install leaves
// it absent. A bare top-level require turns that into an uncaught
// MODULE_NOT_FOUND stack trace, which the calling mode-tracker hook can only
// report as an unexplained failure (#848). Print one actionable line instead.
//
// Deliberately inlined rather than extracted into a shared helper: a shared
// loader would itself be one more sibling that can go missing, which is the
// exact failure this guards against.
let cavemanConfig;
let configFailure = null;
try {
  cavemanConfig = require('./caveman-config');
} catch (primary) {
  // The opencode install layout renames the sibling to `.cjs` (its plugin dir
  // is "type": "module"), same fallback caveman-parse.js already does. Gate the
  // retry on the error naming THIS module: a MODULE_NOT_FOUND thrown by a
  // require *inside* a sibling that loaded fine must not be re-reported as
  // "./caveman-config.cjs is missing", blaming a file never meant to exist.
  const message = String((primary && primary.message) || primary);
  if (primary && primary.code === 'MODULE_NOT_FOUND' && message.includes("'./caveman-config'")) {
    try { cavemanConfig = require('./caveman-config.cjs'); } catch (e) { /* report primary */ }
  }
  if (!cavemanConfig) {
    const absent = !fs.existsSync(path.join(__dirname, 'caveman-config.js'))
                && !fs.existsSync(path.join(__dirname, 'caveman-config.cjs'));
    // Distinguish "the sibling is absent" from "the sibling loaded but its own
    // require failed" — naming the wrong cause is worse than no message. Only
    // the first line of error.message: Node appends a multi-line "Require
    // stack:" block, the very noise this guard exists to remove.
    configFailure = absent
      ? 'caveman-config.js is missing from ' + __dirname + ' — the install is incomplete.'
      : 'caveman-config could not load — ' + message.split('\n')[0];
  }
}
// A module that LOADS but exports the wrong shape is the plugin-cache-drift
// case #848 describes; without this check the first use dereferences undefined.
if (cavemanConfig && !(typeof cavemanConfig.readFlag === 'function'
    && typeof cavemanConfig.appendFlag === 'function'
    && typeof cavemanConfig.readHistory === 'function'
    && typeof cavemanConfig.safeWriteFlag === 'function'
    && Array.isArray(cavemanConfig.VALID_MODES))) {
  configFailure = 'caveman-config loaded but is missing expected exports — the install is inconsistent.';
}
if (configFailure) {
  // As a SessionEnd recorder there is no report to fail into; stderr or a
  // non-zero exit would surface as a hook error while the user quits.
  if (process.argv.includes('--record')) process.exit(0);
  process.stderr.write('caveman-stats: ' + configFailure + '\n'
    + 'Run `/plugin update caveman`, or rerun install.sh for standalone hooks.\n');
  // Unlike the two style hooks, stats has no useful degraded output — every
  // figure it prints comes from the flag/history the config module owns.
  // Exiting non-zero lets the mode-tracker's existing catch substitute its
  // "could not run stats script" message rather than injecting a half-report.
  process.exit(1);
}
const { readFlag, appendFlag, readHistory, safeWriteFlag, VALID_MODES, MODE_LOG_BASENAME } = cavemanConfig;

// Per-session helpers, resolved individually and NOT added to the shape check
// above: a config module from before per-session state still produces correct
// (machine-wide) figures, and hard-failing stats over the newer exports would
// turn a working report into an error. Each stub is the pre-per-session read.
const resolveActiveMode = cavemanConfig.resolveActiveMode
  || ((dir) => { const m = readFlag(path.join(dir, '.caveman-active')); return (!m || m === 'off') ? null : m; });
const validateSessionId = cavemanConfig.validateSessionId || (() => null);
const sessionActivePath = cavemanConfig.sessionActivePath || (() => null);
const legacyFlagPath = cavemanConfig.legacyFlagPath || ((dir) => path.join(dir, '.caveman-active'));
// Mode-log rows written before the three-skill model name the old levels
// (lite/full/ultra/wenyan*); attribute them to the skill each became.
const canonicalMode = cavemanConfig.canonicalMode
  || ((m) => (VALID_MODES.includes(m) ? m : null));
const writeBinaryChat = cavemanConfig.writeBinaryChat || (() => false);
const getChatBinarySave = cavemanConfig.getChatBinarySave || (() => true);

function findRecentSession(claudeDir) {
  const projectsDir = path.join(claudeDir, 'projects');

  // Session dirs are flat (UUID.jsonl files directly inside project slug dir).
  // Try CWD-scoped project first so multi-project setups don't bleed across.
  // Current Claude Code names the folder by replacing every non-alphanumeric
  // character with '-' (/a/my.repo → -a-my-repo, C:\x → C--x); older
  // versions replaced only the separators and kept dots. Try both.
  function newestInDir(dir) {
    let names;
    try { names = fs.readdirSync(dir); } catch { return null; }
    let best = null;
    for (const name of names) {
      if (!name.endsWith('.jsonl')) continue;
      const p = path.join(dir, name);
      let st;
      try { st = fs.statSync(p); } catch { continue; }
      if (!best || st.mtimeMs > best.mtime) best = { file: p, mtime: st.mtimeMs };
    }
    return best ? best.file : null;
  }

  const cwd = process.cwd();
  for (const slug of new Set([cwd.replace(/[^A-Za-z0-9]/g, '-'), cwd.replace(/[\\/]/g, '-')])) {
    const cwdResult = newestInDir(path.join(projectsDir, slug));
    if (cwdResult) return cwdResult;
  }

  // Fall back: global walk (original behaviour, covers non-standard CWDs)
  let entries;
  try { entries = fs.readdirSync(projectsDir, { withFileTypes: true }); }
  catch { return null; }

  let best = null;
  const stack = entries.map(e => path.join(projectsDir, e.name));
  while (stack.length) {
    const p = stack.pop();
    let st;
    try { st = fs.statSync(p); } catch { continue; }
    if (st.isDirectory()) {
      try {
        for (const child of fs.readdirSync(p)) stack.push(path.join(p, child));
      } catch {}
    } else if (p.endsWith('.jsonl') && (!best || st.mtimeMs > best.mtime)) {
      best = { file: p, mtime: st.mtimeMs };
    }
  }
  return best ? best.file : null;
}

const isTokenCount = (value) => Number.isSafeInteger(value) && value >= 0;

// A total contains only reported, valid counts. Availability travels with it
// so a known subtotal cannot become a complete total when history is read.
function totalCounts(counts) {
  let total = 0;
  let known = 0;
  let complete = true;
  for (const { value, availability } of counts) {
    const state = availability === undefined ? 'complete' : availability;
    if (!isTokenCount(value) || !['complete', 'partial'].includes(state)) {
      complete = false;
      continue;
    }
    total += value;
    if (!Number.isSafeInteger(total)) return { value: null, availability: 'unknown' };
    known++;
    if (state !== 'complete') complete = false;
  }
  return known === 0
    ? { value: null, availability: 'unknown' }
    : { value: total, availability: complete ? 'complete' : 'partial' };
}

const PARSE_CHUNK_BYTES = 256 * 1024;
const RECORD_BUDGET_MS = 3200;
const HARNESS_TAG_PREFIXES = [
  '<system-reminder>',
  '<ide_opened_file>',
  '<ide_selection>',
  '<local-command-caveat>',
  '<command-name>',
  '<command-message>',
  '<scheduled-task',
];

function isHarnessEnvelope(text) {
  const t = text.trimStart();
  return HARNESS_TAG_PREFIXES.some((prefix) => t.startsWith(prefix));
}

function extractChatText(content) {
  if (typeof content === 'string') {
    const trimmed = content.trim();
    return trimmed && !isHarnessEnvelope(trimmed) ? trimmed : '';
  }
  if (!Array.isArray(content)) return '';
  const parts = [];
  for (const block of content) {
    if (!block || typeof block !== 'object') continue;
    if (block.type !== 'text' || typeof block.text !== 'string') continue;
    const trimmed = block.text.trim();
    if (!trimmed || isHarnessEnvelope(trimmed)) continue;
    parts.push(trimmed);
  }
  return parts.join('\n').trim();
}

function parseSession(filePath, options = {}) {
  // The caller reports read failure separately from an empty conversation.
  // Stream in fixed chunks and pre-filter lines before JSON.parse so large
  // transcripts filled with tool_result/progress records never blow memory or
  // exceed Claude Code's 5s SessionEnd hook timeout (#1566).
  const budgetMs = Number.isFinite(options.budgetMs) ? options.budgetMs : Infinity;
  const deadline = Number.isFinite(budgetMs) ? Date.now() + budgetMs : Infinity;
  const includeChat = options.includeChat === true;
  const fd = fs.openSync(filePath, 'r');
  let model = null;
  let sessionCwd = null;
  const messages = []; // one response, including responses whose usage is absent
  const chatMessages = includeChat ? [] : null;
  // Claude Code writes one JSONL line PER CONTENT BLOCK of an API response
  // (text block, then each tool_use block), all sharing the same message.id +
  // requestId and repeating the same usage object. Summing every line counts
  // the same response's tokens once per block — 1.5-2.1x inflation measured
  // on real tool-heavy sessions. Count each (requestId, message.id) once.
  // Entries without a message.id (synthetic/legacy logs) keep per-line
  // counting — there is no key to dedupe on.
  const seenResponses = new Map();
  let timedOut = false;

  const pushChatMessage = (role, text, ts, response) => {
    if (!includeChat || !text) return;
    const clipped = text.length > 2000 ? text.slice(0, 2000) + '...' : text;
    if (response && response.chatEntry) {
      if (!response.chatEntry.text.includes(clipped)) {
        const combined = response.chatEntry.text + '\n' + clipped;
        response.chatEntry.text = combined.length > 2000 ? combined.slice(0, 2000) + '...' : combined;
      }
      return;
    }
    const item = Number.isFinite(ts) ? { role, text: clipped, ts } : { role, text: clipped };
    if (response) response.chatEntry = item;
    chatMessages.push(item);
    if (chatMessages.length > 40) chatMessages.shift();
  };

  const processLine = (line) => {
    if (!line) return;
    const hasAssistant = line.indexOf('"assistant"') !== -1;
    const hasUser = includeChat && line.indexOf('"user"') !== -1;
    if (!hasAssistant && !hasUser) return;
    let entry;
    try { entry = JSON.parse(line); } catch { return; }
    if (!entry || !entry.message || typeof entry.message !== 'object') return;
    if (includeChat && !sessionCwd && typeof entry.cwd === 'string' && entry.cwd) {
      sessionCwd = entry.cwd;
    }
    if (entry.type === 'user' && includeChat) {
      const ts = entry.timestamp ? Date.parse(entry.timestamp) : NaN;
      pushChatMessage('user', extractChatText(entry.message.content), ts, null);
      return;
    }
    if (entry.type !== 'assistant') return;
    if (!model && entry.message.model) model = entry.message.model;
    const key = entry.message.id ? (entry.requestId || '') + ':' + entry.message.id : null;
    let response = key ? seenResponses.get(key) : null;
    if (!response) {
      const ts = entry.timestamp ? Date.parse(entry.timestamp) : NaN;
      response = { ts: Number.isFinite(ts) ? ts : null, outputTokens: null, cacheReadTokens: null };
      messages.push(response);
      if (key) seenResponses.set(key, response);
    }
    if (includeChat) {
      pushChatMessage('assistant', extractChatText(entry.message.content), response.ts, response);
    }
    // Some content blocks omit usage that a later block supplies. Fill each
    // missing counter once, preserving the existing response deduplication.
    const usage = entry.message.usage || {};
    if (response.outputTokens === null && isTokenCount(usage.output_tokens)) {
      response.outputTokens = usage.output_tokens;
    }
    if (response.cacheReadTokens === null && isTokenCount(usage.cache_read_input_tokens)) {
      response.cacheReadTokens = usage.cache_read_input_tokens;
    }
  };

  try {
    const buf = Buffer.allocUnsafe(PARSE_CHUNK_BYTES);
    let carry = Buffer.alloc(0);
    let chunksRead = 0;
    for (;;) {
      if (Number.isFinite(deadline) && Date.now() >= deadline) {
        timedOut = true;
        break;
      }
      const bytesRead = fs.readSync(fd, buf, 0, PARSE_CHUNK_BYTES, null);
      if (bytesRead === 0) break;
      chunksRead++;
      const chunk = carry.length > 0
        ? Buffer.concat([carry, buf.subarray(0, bytesRead)])
        : buf.subarray(0, bytesRead);
      let start = 0;
      let nl = chunk.indexOf(0x0a, start);
      while (nl !== -1) {
        // Fast binary check before UTF-8 decoding huge non-assistant lines.
        const lineBuf = chunk.subarray(start, nl);
        if (lineBuf.length > 0 && (lineBuf.includes('"assistant"') || (includeChat && lineBuf.includes('"user"')))) {
          processLine(lineBuf.toString('utf8'));
        }
        start = nl + 1;
        nl = chunk.indexOf(0x0a, start);
      }
      carry = start < chunk.length ? Buffer.from(chunk.subarray(start)) : Buffer.alloc(0);
      if (Number.isFinite(deadline) && (chunksRead & 7) === 0 && Date.now() >= deadline) {
        timedOut = true;
        break;
      }
    }
    if (!timedOut && carry.length > 0 && (carry.includes('"assistant"') || (includeChat && carry.includes('"user"')))) {
      processLine(carry.toString('utf8'));
    }
  } finally {
    try { fs.closeSync(fd); } catch {}
  }

  const output = totalCounts(messages.map(m => ({ value: m.outputTokens })));
  const cacheRead = totalCounts(messages.map(m => ({ value: m.cacheReadTokens })));
  const result = {
    outputTokens: output.value, outputAvailability: output.availability,
    cacheReadTokens: cacheRead.value, cacheReadAvailability: cacheRead.availability,
    turns: messages.length, model, messages, timedOut,
  };
  if (includeChat) {
    result.cwd = sessionCwd;
    result.chatMessages = chatMessages;
  }
  return result;
}

// Detect *.original.md / *.md pairs left behind by caveman-compress. The
// presence of a *.original.md backup means the *.md sibling is a compressed
// memory file. Compare file bytes only: this does not establish whether an
// agent loaded either file, its token count, or a change in provider usage.
function findCompressedPairs(dirs) {
  const pairs = [];
  for (const dir of dirs) {
    let entries;
    try { entries = fs.readdirSync(dir, { withFileTypes: true }); }
    catch { continue; }
    for (const entry of entries) {
      if (!entry.isFile() || !entry.name.endsWith('.original.md')) continue;
      const base = entry.name.slice(0, -'.original.md'.length);
      const originalPath = path.join(dir, entry.name);
      const compressedPath = path.join(dir, `${base}.md`);
      let oSize, cSize;
      try {
        oSize = fs.statSync(originalPath).size;
        cSize = fs.statSync(compressedPath).size;
      } catch { continue; }
      if (oSize <= cSize) continue;
      pairs.push({ name: base, dir, originalSize: oSize, compressedSize: cSize });
    }
  }
  return pairs;
}

function summarizeCompressed(pairs) {
  if (!pairs || pairs.length === 0) return null;
  const totalOriginal = pairs.reduce((s, p) => s + p.originalSize, 0);
  const totalCompressed = pairs.reduce((s, p) => s + p.compressedSize, 0);
  return { count: pairs.length, totalOriginal, totalCompressed, bytesReduced: totalOriginal - totalCompressed };
}

// ── Per-mode attribution (#601) ─────────────────────────────────────────────
// The whole session's tokens must never be credited to whatever mode the flag
// happens to hold at stats time — a mid-session mode change would inflate the
// estimate (verbose tokens counted as compressed) or zero it (caveman tokens
// counted as uncompressed). The mode tracker + SessionStart hook append
// {ts, mode, prev} rows to .caveman-mode-log.jsonl on every actual transition;
// stats joins those timestamps against the session JSONL message timestamps.

// Read + validate the transition log. Returns rows sorted by ts.
//
// When sessionId is given, rows belonging to a DIFFERENT session are dropped.
// Without this the log is a machine-wide interleaving: a mode switch in window
// B lands between two of window A's messages and gets joined onto A's timeline,
// skewing A's savings estimate. Rows with no session_id predate the tagging and
// are kept — for a single-session user they are still the right answer, and
// discarding them would silently downgrade attribution to 'whole-session'.
function readModeLog(logPath, sessionId) {
  const wanted = validateSessionId(sessionId);
  const rows = [];
  for (const line of readHistory(logPath)) {
    let e;
    try { e = JSON.parse(line); } catch { continue; }
    if (!e || typeof e !== 'object' || !Number.isFinite(e.ts)) continue;
    if (wanted && e.session_id != null && e.session_id !== wanted) continue;
    const norm = (v) => (v == null ? null : (canonicalMode(String(v)) || undefined));
    const mode = norm(e.mode);
    const prev = norm(e.prev);
    if (mode === undefined || prev === undefined) continue; // reject non-whitelisted values
    rows.push({ ts: e.ts, mode, prev });
  }
  rows.sort((a, b) => a.ts - b.ts);
  return rows;
}

// Attribute each message's output tokens to the mode active when it was
// generated. Sources, most to least exact:
//   'log'           — the transition log covers the message (rows at/before its
//                     ts, or the first row's `prev` for the pre-inception span).
//   'flag-mtime'    — no log rows, but the flag was written mid-session: tokens
//                     from the write onward belong to the current mode; earlier
//                     tokens have UNKNOWN mode and are excluded, never guessed
//                     (no-fake-savings). Messages without timestamps are also
//                     unknown in this case.
//   'whole-session' — no log and no evidence of a mid-session change: the
//                     current mode covers the whole session (correct when the
//                     mode never changed; pre-#601 behavior).
// Returns { byMode: {modeKey: tokens}, unknownTokens, basis } where modeKey is
// a mode string or 'none' (caveman inactive).
function attributeByMode({ messages, modeLog, mode, flagMtimeMs, outputTokens }) {
  if (!isTokenCount(outputTokens)) return { byMode: {}, unknownTokens: 0, basis: 'unavailable' };
  const currentKey = mode || 'none';
  const msgs = messages || [];
  let firstTs = null;
  for (const m of msgs) {
    if (m.ts != null && (firstTs === null || m.ts < firstTs)) firstTs = m.ts;
  }

  let events = modeLog || [];
  let basis = 'log';
  let prefixMode; // mode for messages before the first event (undefined = unknown)
  if (events.length === 0) {
    if (flagMtimeMs != null && firstTs != null && flagMtimeMs > firstTs) {
      // Flag written mid-session with no transition log: only the span from
      // the write onward is attributable. The write may have been a
      // reaffirmation of the same mode, but assuming so would guess savings
      // into existence — exclude the prefix instead.
      events = [{ ts: flagMtimeMs, mode: mode || null }];
      basis = 'flag-mtime';
      prefixMode = undefined;
    } else {
      return { byMode: { [currentKey]: outputTokens || 0 }, unknownTokens: 0, basis: 'whole-session' };
    }
  } else {
    // Every transition since log inception is recorded, so the span before
    // the first row ran under that row's `prev` mode.
    prefixMode = events[0].prev;
  }

  const byMode = {};
  let unknownTokens = 0;
  const add = (key, tokens) => { byMode[key] = (byMode[key] || 0) + tokens; };
  for (const m of msgs) {
    if (!isTokenCount(m.outputTokens)) continue;
    if (m.ts == null) { unknownTokens += m.outputTokens; continue; }
    let active;
    for (const ev of events) {
      if (ev.ts <= m.ts) active = ev;
      else break;
    }
    if (active !== undefined) add(active.mode || 'none', m.outputTokens);
    else if (prefixMode !== undefined) add(prefixMode || 'none', m.outputTokens);
    else unknownTokens += m.outputTokens;
  }
  return { byMode, unknownTokens, basis };
}

// Attribution shape for callers without a session log to join against
// (kept for formatStats callers without a transcript).
function wholeSessionAttribution(mode, outputTokens) {
  if (!isTokenCount(outputTokens)) return { byMode: {}, unknownTokens: 0, basis: 'unavailable' };
  return { byMode: { [mode || 'none']: outputTokens || 0 }, unknownTokens: 0, basis: 'whole-session' };
}

// Pin grouping to en-US so token counts do not depend on the host locale.
const fmt = (n) => n.toLocaleString('en-US');
const SAVINGS_UNKNOWN = 'Savings: unknown — no measured comparison for this session.';

function formatCount(value, availability) {
  const count = totalCounts([{ value, availability }]);
  if (count.availability === 'unknown') return 'unknown (usage unavailable)';
  return fmt(count.value) + (count.availability === 'partial' ? ' known (partial; total unknown)' : '');
}

// Parse "7d", "12h" etc. to milliseconds. Returns null on invalid input.
function parseDuration(spec) {
  if (!spec) return null;
  const m = /^(\d+)([dh])$/.exec(spec.trim());
  if (!m) return null;
  const n = parseInt(m[1], 10);
  return m[2] === 'd' ? n * 86_400_000 : n * 3_600_000;
}

// Aggregate history into latest-per-session totals, optionally filtered to a
// time window. Preserve incomplete snapshots instead of claiming full totals.
function aggregateHistory(historyPath, sinceMs) {
  const lines = readHistory(historyPath);
  const cutoff = sinceMs ? Date.now() - sinceMs : null;
  const latestPerSession = new Map();
  for (const line of lines) {
    let entry;
    try { entry = JSON.parse(line); } catch { continue; }
    if (!entry || typeof entry !== 'object') continue;
    if (cutoff !== null && (entry.ts || 0) < cutoff) continue;
    const id = entry.session_id || '_';
    const prev = latestPerSession.get(id);
    if (!prev || (entry.ts || 0) >= (prev.ts || 0)) latestPerSession.set(id, entry);
  }
  // Legacy est_saved_* fields came from an unsupported fixed ratio. Keep
  // the source history intact, but never treat those fields as measurements.
  const output = totalCounts([...latestPerSession.values()].map(e => ({
    value: e.output_tokens, availability: e.output_tokens_availability,
  })));
  return { sessions: latestPerSession.size, outputTokens: output.value, outputAvailability: output.availability };
}

function formatHistory({ sessions, outputTokens, outputAvailability, since }) {
  const sep = '──────────────────────────────────';
  const window = since ? ` (last ${since})` : '';
  if (sessions === 0) {
    return `\nCaveman Stats — Lifetime${window}\n${sep}\nNo sessions logged yet — each session is recorded when it ends (or when you run /caveman-stats).\n${sep}\n`;
  }
  return `\nCaveman Stats — Lifetime${window}\n${sep}\n` +
    `Sessions:   ${fmt(sessions)}\n${sep}\n` +
    `Output tokens:         ${formatCount(outputTokens, outputAvailability)}\n` +
    'Savings: unknown — historical estimates are not verified measurements.\n' + sep + '\n';
}

// Share only observed transcript usage, with the missing comparison explicit.
function formatShare({ outputTokens, outputAvailability, turns }) {
  if (turns === 0) {
    return '🪨 No turns yet; savings unknown — caveman.sh';
  }
  const count = totalCounts([{ value: outputTokens, availability: outputAvailability }]);
  const usage = count.availability === 'unknown' ? 'output tokens unknown (usage unavailable)'
    : `${fmt(count.value)}${count.availability === 'partial' ? ' known' : ''} output tokens` +
      (count.availability === 'partial' ? ' (partial; total unknown)' : '');
  return `🪨 ${turns} turn${turns === 1 ? '' : 's'}, ${usage} this session; savings unknown — caveman.sh`;
}

// Pure formatter — separated from main() so tests can pass synthetic inputs.
// `attribution` (from attributeByMode, #601) splits output tokens per mode;
// when omitted, the current mode is assumed for the whole session.
function formatStats({ outputTokens, outputAvailability, cacheReadTokens, cacheReadAvailability, turns, mode, sessionPath, compressed, attribution }) {
  const sep = '──────────────────────────────────';
  const shortPath = sessionPath && sessionPath.length > 45
    ? '...' + sessionPath.slice(-45)
    : (sessionPath || '');

  if (turns === 0) {
    return `\nCaveman Stats\n${sep}\nNo conversation yet — stats available after first response.\n${sep}\n`;
  }

  const attr = attribution || wholeSessionAttribution(mode, outputTokens);
  const activeKeys = Object.keys(attr.byMode).filter(k => attr.byMode[k] > 0);
  // Uniform = every token ran under the CURRENT mode. Anything else — a
  // second mode, tokens under a mode the flag no longer shows, or spans we
  // could not attribute — gets the per-mode breakdown below.
  const uniform = attr.unknownTokens === 0 &&
    (activeKeys.length === 0 || (activeKeys.length === 1 && activeKeys[0] === (mode || 'none')));

  let modeDetails;
  if (!uniform) {
    const lines = [attr.basis === 'flag-mtime'
      ? 'Mode was set mid-session — only output after the change is attributed:'
      : 'Mode changed mid-session — output attributed per mode:'];
    for (const key of activeKeys) {
      const label = key === 'none' ? 'caveman off' : key;
      lines.push(`  ${label}: ${fmt(attr.byMode[key])} tokens`);
    }
    if (attr.unknownTokens > 0) {
      lines.push(`  unattributed: ${fmt(attr.unknownTokens)} tokens (mode unknown)`);
    }
    modeDetails = lines.join('\n');
  } else {
    modeDetails = `Mode: ${mode && mode !== 'off' ? mode : 'caveman off'}`;
    if (attr.basis === 'whole-session') {
      modeDetails += ' (current mode; no transition log)';
    }
  }
  if (outputAvailability === 'partial') modeDetails += '\nMode attribution covers known output tokens only.';

  let memoryLine = '';
  if (compressed && compressed.count > 0) {
    memoryLine = `${sep}\nMemory file sizes:     ${compressed.count} pair${compressed.count === 1 ? '' : 's'}, ` +
      `${fmt(compressed.totalOriginal)} original bytes → ${fmt(compressed.totalCompressed)} current bytes ` +
      `(${fmt(compressed.bytesReduced)} fewer bytes)\n` +
      'File sizes do not measure provider token or billing savings.\n';
  }

  return `\nCaveman Stats\n${sep}\n` +
    (shortPath ? `Session:  ${shortPath}\n` : '') +
    `Turns:    ${turns}\n${sep}\n` +
    `Output tokens:         ${formatCount(outputTokens, outputAvailability)}\n` +
    `Cache-read tokens:     ${formatCount(cacheReadTokens, cacheReadAvailability)}\n${sep}\n` +
    `${modeDetails}\n${SAVINGS_UNKNOWN}\n` +
    memoryLine;
}

// Resolve this session's mode and per-mode attribution, then append a snapshot
// to the lifetime history. Shared by /caveman-stats and SessionEnd --record.
function recordSnapshot({ claudeDir, historyPath, sessionFile, parsed, sessionIdArg, cwd }) {
  // Session id: from the UserPromptSubmit (--session-id) or SessionEnd hook
  // payload. Falling back to the transcript filename is not a guess — Claude
  // Code names transcripts by session id, which is why the lifetime history has
  // always keyed on it.
  const sessionId = validateSessionId(sessionIdArg)
    || validateSessionId(path.basename(sessionFile, '.jsonl'));

  // Read whichever layer holds this session's state, and take the mtime from
  // that same file so the 'flag-mtime' attribution fallback measures the right
  // thing. resolveActiveMode collapses a durable 'off' to null, matching the
  // pre-existing "no flag file means no mode" contract the formatters expect.
  const sessionPath = sessionActivePath(claudeDir, sessionId);
  const flagPath = (sessionPath && fs.existsSync(sessionPath))
    ? sessionPath
    : legacyFlagPath(claudeDir);
  const mode = resolveActiveMode(claudeDir, sessionId);

  // #601: attribute tokens to the mode active when each message happened,
  // via the transition log the hooks maintain (fallbacks documented on
  // attributeByMode). Never credit the whole session to the current flag.
  let flagMtimeMs = null;
  try { flagMtimeMs = fs.statSync(flagPath).mtimeMs; } catch (e) {}
  const modeLog = readModeLog(path.join(claudeDir, MODE_LOG_BASENAME), sessionId);
  const attribution = attributeByMode({
    messages: parsed.messages,
    modeLog,
    mode,
    flagMtimeMs,
    outputTokens: parsed.outputTokens,
  });

  // Append a snapshot of this session's totals to the lifetime log. Every
  // /caveman-stats call and the SessionEnd --record hook emit a line for the
  // same session_id; aggregateHistory keeps only the latest per session_id.
  const effectiveSessionId = sessionId || path.basename(sessionFile, '.jsonl');
  if (parsed.turns > 0) {
    appendFlag(historyPath, JSON.stringify({
      ts: Date.now(),
      session_id: effectiveSessionId,
      mode: mode || null,
      model: parsed.model || null,
      output_tokens: parsed.outputTokens,
      output_tokens_availability: parsed.outputAvailability,
      turns: parsed.turns,
      cache_read_input_tokens: parsed.cacheReadTokens,
      cache_read_input_tokens_availability: parsed.cacheReadAvailability,
      output_tokens_by_mode: attribution.byMode,
      unattributed_output_tokens: attribution.unknownTokens,
      mode_attribution: attribution.basis,
    }));

    // When Caveman is saving tokens (mode active or attributed to a caveman
    // mode), also persist the session chat in binary format so the next
    // Caveman session in the same workspace can retake it.
    const cavemanSaved = Boolean(mode) || Object.keys(attribution.byMode).some((k) => k !== 'none' && attribution.byMode[k] > 0);
    const chatCwd = (typeof cwd === 'string' && cwd) ? cwd : (parsed.cwd || null);
    if (cavemanSaved && Array.isArray(parsed.chatMessages) && parsed.chatMessages.length > 0 && getChatBinarySave(chatCwd || process.cwd())) {
      writeBinaryChat(claudeDir, {
        sessionId: effectiveSessionId,
        cwd: chatCwd,
        mode: mode || null,
        model: parsed.model || null,
        outputTokens: parsed.outputTokens,
        cacheReadTokens: parsed.cacheReadTokens,
        turns: parsed.turns,
        messages: parsed.chatMessages,
      });
    }
  }

  return { mode, attribution };
}

function detectHost(env = process.env) {
  if (env.GEMINI_CLI === '1') return 'gemini';
  if (env.CAVEMAN_HOST === 'omp' || env.OMP_PROFILE !== undefined || env.PI_CODING_AGENT_DIR !== undefined || env.PI_CONFIG_DIR === '.omp') {
    return 'omp';
  }
  return 'claude';
}

function main() {
  const args = process.argv.slice(2);
  const hostIdx = args.indexOf('--host');
  const host = hostIdx !== -1 ? args[hostIdx + 1] : detectHost(process.env);
  if (host === 'gemini') {
    // Gemini CLI's ShellExecutionService identifies child commands with
    // GEMINI_CLI=1. Its statistics live in the host session, not Claude JSONL.
    // Stop before reading or updating another host's history/flags (#403).
    process.stdout.write('Gemini CLI: use /stats model for current session token usage, or /stats session for session statistics.\nCaveman savings: unknown. Claude Code transcripts are not Gemini usage.\n');
    return;
  }
  if (host === 'omp') {
    // Oh My Pi (OMP) stores its own session transcripts outside Claude Code's
    // JSONL layout. Stop before reading or touching Claude Code history/flags (#1531).
    process.stdout.write('Oh My Pi (OMP): use /usage or your OMP session view for current session token usage.\nCaveman savings: unknown. Claude Code transcripts are not OMP usage.\n');
    return;
  }
  if (host !== 'claude') {
    process.stderr.write('caveman-stats: --host must be claude, gemini, or omp.\n');
    process.exitCode = 2;
    return;
  }
  const i = args.indexOf('--session-file');
  const sessionFileArg = i !== -1 ? args[i + 1] : null;
  const sessionIdIdx = args.indexOf('--session-id');
  const sessionIdArg = sessionIdIdx !== -1 ? args[sessionIdIdx + 1] : null;
  const share = args.includes('--share');
  const all = args.includes('--all');
  const sinceIdx = args.indexOf('--since');
  const sinceArg = sinceIdx !== -1 ? args[sinceIdx + 1] : null;

  const claudeDir = process.env.CLAUDE_CONFIG_DIR || path.join(os.homedir(), '.claude');
  const historyPath = path.join(claudeDir, '.caveman-history.jsonl');

  // Retire the old numeric badge even for lifetime, empty, or failed reads.
  // safeWriteFlag refuses symlinks; original history rows remain untouched.
  safeWriteFlag(path.join(claudeDir, '.caveman-statusline-suffix'), '');

  // Lifetime aggregation paths short-circuit before we need a live session.
  if (all || sinceArg) {
    const sinceMs = parseDuration(sinceArg);
    if (sinceArg && sinceMs === null) {
      process.stderr.write(`caveman-stats: --since takes Nh or Nd (e.g. 7d, 24h), got: ${sinceArg}\n`);
      process.exit(2);
    }
    const agg = aggregateHistory(historyPath, sinceMs);
    process.stdout.write(formatHistory({ ...agg, since: sinceArg || null }));
    return;
  }

  const sessionFile = sessionFileArg || findRecentSession(claudeDir);

  if (!sessionFile) {
    process.stderr.write('caveman-stats: no Claude Code session found.\n');
    process.exit(1);
  }

  let parsed;
  try { parsed = parseSession(sessionFile, { includeChat: true }); }
  catch (error) {
    process.stderr.write(`caveman-stats: could not read Claude Code session ${sessionFile} (${error.code || 'read failed'}). Usage unavailable.\n`);
    process.exitCode = 1;
    return;
  }

  const { mode, attribution } = recordSnapshot({ claudeDir, historyPath, sessionFile, parsed, sessionIdArg, cwd: parsed.cwd || process.cwd() });

  if (share) {
    process.stdout.write(formatShare({ ...parsed, mode, attribution }) + '\n');
  } else {
    const scanDirs = [claudeDir, process.cwd()].filter((d, i, a) => a.indexOf(d) === i);
    const compressed = summarizeCompressed(findCompressedPairs(scanDirs));
    process.stdout.write(formatStats({ ...parsed, mode, sessionPath: sessionFile, compressed, attribution }));
  }
}

// SessionEnd payload: { session_id, transcript_path, reason, ... }. Only the
// transcript the host names is read; never guess the newest one on disk.
function recordFromHook(payload) {
  let data;
  try { data = JSON.parse(payload); } catch (e) { return; }
  if (!data || typeof data.transcript_path !== 'string' || !data.transcript_path) return;
  const claudeDir = process.env.CLAUDE_CONFIG_DIR || path.join(os.homedir(), '.claude');
  const sessionFile = data.transcript_path;
  const parsed = parseSession(sessionFile, { budgetMs: RECORD_BUDGET_MS, includeChat: true });
  // Never write a truncated snapshot if the SessionEnd time budget expired.
  if (parsed.timedOut) return;
  recordSnapshot({
    claudeDir,
    historyPath: path.join(claudeDir, '.caveman-history.jsonl'),
    sessionFile,
    parsed,
    sessionIdArg: data.session_id,
    cwd: typeof data.cwd === 'string' ? data.cwd : undefined,
  });
}

// Same contour as caveman-activate.js: act on the first complete JSON object,
// never wait for EOF (the host's pipe close lags on Windows, #729/#833), and
// give up without recording if no payload completes in time.
const PAYLOAD_WATCHDOG_MS = 2000;

function readHookPayload(onPayload) {
  for (const stream of [process.stdout, process.stderr]) {
    stream.on('error', () => process.exit(0));
  }
  if (process.stdin.isTTY) return;
  let input = '';
  let done = false;
  const finish = (payload) => {
    if (done) return;
    done = true;
    clearTimeout(watchdog);
    // pause() alone leaves the handle referenced; unref() lets us exit while
    // the host still holds the write end open.
    try { process.stdin.pause(); } catch (e) {}
    try { process.stdin.unref(); } catch (e) {}
    if (payload) {
      try { onPayload(payload); } catch (e) { /* silent: never fail session exit */ }
    }
  };
  const watchdog = setTimeout(() => finish(null), PAYLOAD_WATCHDOG_MS);
  process.stdin.setEncoding('utf8');
  process.stdin.on('data', (chunk) => {
    input += chunk;
    try { JSON.parse(input); } catch (e) { return; }
    finish(input);
  });
  process.stdin.on('error', () => finish(null));
  process.stdin.on('end', () => finish(input));
}

if (require.main === module) {
  if (process.argv.includes('--record')) readHookPayload(recordFromHook);
  else main();
}

module.exports = {
  formatStats, formatShare, formatHistory, aggregateHistory, parseDuration,
  parseSession, findCompressedPairs, summarizeCompressed, readModeLog, attributeByMode,
};
