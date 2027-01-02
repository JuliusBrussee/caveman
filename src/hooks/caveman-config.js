#!/usr/bin/env node
// caveman — shared configuration resolver
//
// KEEP THIS FILE LOADABLE WITHOUT THE MODULE LOADER. `src/plugins/opencode/
// plugin.js` cannot `require()` a file from disk (compiled Bun binary), so it
// reads this file's source and evaluates it through `new Function(...)` with a
// `createRequire` rooted at this file. Node built-ins (fs/path/os) resolve
// there; anything heavier does not. Consequence for mode-state work: keep it
// HERE. Parsing already lives in caveman-parse.js (#602) and is loaded the same
// way, so a second parser copy is no longer a risk — but a THIRD home for the
// state primitives would be, because opencode would keep its own drifting
// version of them (the drift #602 was created to end).
//
// Resolution order for default mode:
//   1. CAVEMAN_DEFAULT_MODE environment variable
//   2. Repo-local config (checked-in, per-project default):
//      - <cwd>/.caveman/config.json
//      - <cwd>/.caveman.json
//      Walks up from process.cwd() to the nearest file that names a
//      defaultMode (stops at filesystem root). A file without one — e.g. a
//      .caveman/config.json holding only CLI settings — is skipped. Lets a
//      team pin a project's default mode without polluting every
//      contributor's user-level config or env.
//   3. User config file defaultMode field:
//      - $XDG_CONFIG_HOME/caveman/config.json (any platform, if set; only file)
//      - ~/.config/caveman/config.json (macOS / Linux fallback)
//      - %APPDATA%\caveman\config.json, then ~/.config/caveman/config.json
//        (Windows fallback; the docs give the ~/.config path everywhere)
//   4. 'caveman'
// Config files may carry a BOM, be UTF-16LE, or hold comments and trailing
// commas (see parseConfigFile).
//
// The per-turn reinforcement switch (`reinforce`, #1468) resolves through the
// same sources in the same order: CAVEMAN_REINFORCE → repo-local config →
// user config → on. See getReinforce.

const fs = require('fs');
const path = require('path');
const os = require('os');
const zlib = require('zlib');
const crypto = require('crypto');

// One stored id per skill: skills/caveman, skills/ultracave, skills/megacave,
// plus the one-shot modes and the durable off.
const VALID_MODES = [
  'off', 'caveman', 'ultracave', 'megacave',
  'commit', 'review', 'compress'
];

// Startup policy only: manual starts inactive, but explicit activation uses
// caveman. Keep it out of flag validation and the selectable modes.
const VALID_DEFAULT_MODES = [...VALID_MODES, 'manual'];

// The six intensity levels that preceded the three skills. Session files,
// .caveman-active mirrors, config files, env vars and mode-log rows written
// before the switch still hold these, so every read maps them forward and no
// write ever emits one.
const LEGACY_MODES = {
  lite: 'caveman', full: 'caveman', ultra: 'ultracave',
  wenyan: 'megacave', 'wenyan-lite': 'megacave',
  'wenyan-full': 'megacave', 'wenyan-ultra': 'megacave',
};

// Stored/configured value → current mode id, or null when it is neither a
// mode nor a legacy level. The whitelist every read path goes through.
function canonicalMode(raw) {
  if (typeof raw !== 'string') return null;
  const m = raw.toLowerCase();
  if (VALID_MODES.includes(m)) return m;
  return Object.prototype.hasOwnProperty.call(LEGACY_MODES, m) ? LEGACY_MODES[m] : null;
}

// Same, for default-mode sources, which also accept the 'manual' policy.
function canonicalDefaultMode(raw) {
  if (typeof raw !== 'string') return null;
  const m = raw.toLowerCase();
  return VALID_DEFAULT_MODES.includes(m) ? m : canonicalMode(m);
}

// Legacy machine-wide flag. Kept as a last-write-wins MIRROR of whichever
// session wrote most recently, because INSTALL.md tells users to `cat` it and
// src/hooks/README.md ships a third-party statusline snippet that reads it.
// It never receives the literal string 'off' — see writeSessionMode.
const FLAG_BASENAME = '.caveman-active';
const PREV_BASENAME = '.caveman-active.prev';

// Per-session state lives here, one small file per session id. Dot-prefixed to
// match the rest of the caveman namespace in $CLAUDE_CONFIG_DIR and to avoid
// colliding with Claude Code's own directories (projects/, hooks/, ...).
const SESSIONS_DIRNAME = '.caveman-sessions';

function getConfigDir() {
  if (process.env.XDG_CONFIG_HOME) {
    return path.join(process.env.XDG_CONFIG_HOME, 'caveman');
  }
  if (process.platform === 'win32') {
    return path.join(
      process.env.APPDATA || path.join(os.homedir(), 'AppData', 'Roaming'),
      'caveman'
    );
  }
  return path.join(os.homedir(), '.config', 'caveman');
}

function getConfigPath() {
  return path.join(getConfigDir(), 'config.json');
}

// Walk up from `start` looking for a repo-local caveman config. Returns the
// absolute path of the first match, or null. Stops at the filesystem root.
// Candidates per dir (first wins): .caveman/config.json, .caveman.json.
// `accept(path)`, when given, must also return true for a file to match.
//
// Bounded to 64 levels to defend against symlink cycles on pathological mounts.
function findRepoConfigPath(start, accept) {
  try {
    let dir = path.resolve(start || process.cwd());
    const candidates = ['.caveman/config.json', '.caveman.json'];
    for (let i = 0; i < 64; i++) {
      for (const rel of candidates) {
        const p = path.join(dir, rel);
        try {
          const st = fs.lstatSync(p);
          // Refuse symlinks — symmetric with safeWriteFlag/readFlag policy.
          if (st.isSymbolicLink() || !st.isFile()) continue;
          if (accept && !accept(p)) continue;
          return p;
        } catch (e) {
          // not present, try next candidate
        }
      }
      const parent = path.dirname(dir);
      if (parent === dir) return null;
      dir = parent;
    }
  } catch (e) {
    // Defensive: any cwd / fs failure → no repo config
  }
  return null;
}

// Config files are hand-edited, often on Windows: PowerShell 5.1's `>` writes
// UTF-16LE with a BOM, `Set-Content -Encoding UTF8` a UTF-8 BOM, and people
// leave comments and trailing commas. Accept all of them — the JSONC
// tolerance installer/lib/settings.js gives settings.json — inlined because
// this file may load only node built-ins (see the top of this file).
function parseConfigFile(configPath) {
  const buf = fs.readFileSync(configPath);
  const text = (buf[0] === 0xff && buf[1] === 0xfe ? buf.toString('utf16le', 2) : buf.toString('utf8'))
    .replace(/^\uFEFF/, '');
  try {
    return JSON.parse(text);
  } catch (e) {
    // Strings match first and are kept whole, so "//" or ",}" inside a value
    // survives; outside strings, comments go and trailing commas go.
    return JSON.parse(text
      .replace(/("(?:[^"\\]|\\.)*")|\/\/[^\n]*|\/\*[\s\S]*?\*\//g, (m, s) => s || '')
      .replace(/("(?:[^"\\]|\\.)*")|,(\s*[}\]])/g, (m, s, close) => s || close));
  }
}

function readModeFromConfigFile(configPath) {
  try {
    const config = parseConfigFile(configPath);
    if (config && config.defaultMode) {
      return canonicalDefaultMode(String(config.defaultMode));
    }
  } catch (e) {
    // Missing / unreadable / invalid JSON → caller falls through
  }
  return null;
}

// One precedence for every setting: the env value, else the nearest repo
// config that names the setting, else the user config, else null. `readFile`
// returns null for a file that does not name it (missing, unreadable, invalid
// JSON, unrecognized value), so such a file never hides a farther one.
//
// startDir overrides the cwd the repo-config walk starts from (default
// process.cwd(), same as findRepoConfigPath's own fallback) — lets a caller
// resolve a setting for a directory other than its own process cwd (#634:
// the UserPromptSubmit hook's stdin carries the session's cwd, which can
// differ from the hook process's cwd). Every other resolution step is
// cwd-independent, so only the repo-config walk takes it.
function resolveSetting(envValue, readFile, startDir) {
  // 1. Environment variable (highest priority)
  if (envValue !== null) return envValue;

  // 2. Repo-local config (checked-in, per-project). The first file that names
  //    the setting wins: .caveman/config.json is also the CLI's project
  //    overlay, and one without it must not hide a .caveman.json.
  const repoConfigPath = findRepoConfigPath(startDir, (p) => readFile(p) !== null);
  if (repoConfigPath) return readFile(repoConfigPath);

  // 3. User config file. Windows also reads ~/.config/caveman/config.json,
  //    the path the docs give for every platform, after %APPDATA%.
  const user = readFile(getConfigPath());
  if (user !== null) return user;
  if (process.platform === 'win32' && !process.env.XDG_CONFIG_HOME) {
    return readFile(path.join(os.homedir(), '.config', 'caveman', 'config.json'));
  }
  return null;
}

function getDefaultMode(startDir) {
  return resolveSetting(canonicalDefaultMode(process.env.CAVEMAN_DEFAULT_MODE),
    readModeFromConfigFile, startDir) || 'caveman';
}

// true/false, or null for anything else. Accepts a JSON boolean and the usual
// env spellings, so `"reinforce": "off"` and CAVEMAN_REINFORCE=0 both work.
function parseSwitch(raw) {
  if (typeof raw === 'boolean') return raw;
  if (typeof raw !== 'string') return null;
  const v = raw.trim().toLowerCase();
  if (v === '1' || v === 'true' || v === 'on' || v === 'yes') return true;
  if (v === '0' || v === 'false' || v === 'off' || v === 'no') return false;
  return null;
}

function readSwitchFromConfigFile(configPath, field) {
  try {
    const config = parseConfigFile(configPath);
    return config && typeof config === 'object' ? parseSwitch(config[field]) : null;
  } catch (e) {
    return null;
  }
}

// Whether the UserPromptSubmit hook adds its one-line per-turn reminder
// (#1468). Off keeps caveman itself on: SessionStart still injects the ruleset
// and a mid-session switch still injects the new mode's ruleset; only the
// repeat on every prompt goes. Same sources and order as getDefaultMode.
function getReinforce(startDir) {
  const value = resolveSetting(parseSwitch(process.env.CAVEMAN_REINFORCE),
    (p) => readSwitchFromConfigFile(p, 'reinforce'), startDir);
  return value !== false;
}

// Whether Caveman saves session chats in binary format when token-saving stats
// are recorded. Default on; opt out via CAVEMAN_CHAT_BINARY=0 or
// `"chatBinarySave": false`.
function getChatBinarySave(startDir) {
  const value = resolveSetting(parseSwitch(process.env.CAVEMAN_CHAT_BINARY),
    (p) => readSwitchFromConfigFile(p, 'chatBinarySave'), startDir);
  return value !== false;
}

// Whether a new Caveman session automatically retakes the latest saved binary
// chat for the same workspace directory. Default on; opt out via
// CAVEMAN_CHAT_RETAKE=0 or `"chatRetake": false`.
function getChatRetake(startDir) {
  const value = resolveSetting(parseSwitch(process.env.CAVEMAN_CHAT_RETAKE),
    (p) => readSwitchFromConfigFile(p, 'chatRetake'), startDir);
  return value !== false;
}

// Symlink-safe flag file write.
// Uses O_NOFOLLOW where available, writes atomically via temp + rename with
// 0600 permissions. Protects against local attackers replacing the predictable
// flag path (~/.claude/.caveman-active) with a symlink to clobber other files.
//
// When the parent directory is itself a symlink (legitimate pattern: ~/.claude
// symlinked to another drive or shared config dir), resolves through to the
// real path and verifies ownership on Unix (uid match). This allows e.g.
//   ln -s /opt/shared-claude-config ~/.claude
// while still refusing attacker-planted symlinks pointing to dirs owned by
// another user.
//
// On Windows, uid checks are unavailable — falls back to verifying the resolved
// path lives under the user's home directory.
//
// The flag file itself must never be a symlink (that's the actual clobber vector).
//
// Set CAVEMAN_DEBUG=1 to emit stderr diagnostics when flag writes are refused.
//
// Silent-fails on any filesystem error — the flag is best-effort.
// Blocking sleep with no child process and no busy-wait. Used only to space
// out rename retries under Windows lock contention.
function sleepMs(ms) {
  try {
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
  } catch (e) { /* SharedArrayBuffer unavailable — skip the backoff */ }
}

function writeAtomicSafe(flagPath, payload, callerName, tempPrefix) {
  const debug = process.env.CAVEMAN_DEBUG === '1';
  try {
    const flagDir = path.dirname(flagPath);
    fs.mkdirSync(flagDir, { recursive: true });

    // When the parent directory is a symlink, resolve it and verify ownership.
    // This allows legitimate symlinked ~/.claude dirs while still refusing
    // attacker-planted symlinks pointing at dirs owned by another user.
    let realFlagDir;
    try {
      const lstat = fs.lstatSync(flagDir);
      if (lstat.isSymbolicLink()) {
        realFlagDir = fs.realpathSync(flagDir);
        const realStat = fs.statSync(realFlagDir);
        if (!realStat.isDirectory()) {
          if (debug) process.stderr.write(`[caveman] ${callerName}: symlink target ${realFlagDir} is not a directory\n`);
          return;
        }
        if (typeof process.getuid === 'function') {
          if (realStat.uid !== process.getuid()) {
            if (debug) process.stderr.write(`[caveman] ${callerName}: symlink target ${realFlagDir} owned by uid ${realStat.uid}, not current user ${process.getuid()}\n`);
            return;
          }
        } else {
          // The home-prefix check used to live here, comparing the resolved
          // symlink target against os.homedir(). That is the wrong proxy on
          // win32: a directory junction (e.g. ~/.claude junctioned to another
          // drive, the same "legitimate symlinked config dir" case this branch
          // exists to allow) resolves to a realpath that does not start with
          // the home directory, so the write was refused through the very
          // junction this code's own comments say it should tolerate. Test
          // what actually matters instead: can the current user write there.
          try {
            fs.accessSync(realFlagDir, fs.constants.W_OK);
          } catch (e) {
            if (debug) process.stderr.write(`[caveman] ${callerName}: symlink target ${realFlagDir} is not writable by current user\n`);
            return;
          }
        }
      } else {
        realFlagDir = flagDir;
      }
    } catch (e) {
      return;
    }

    // The target file itself must never be a symlink (that's the actual clobber vector).
    const realFlagPath = path.join(realFlagDir, path.basename(flagPath));
    try {
      if (fs.lstatSync(realFlagPath).isSymbolicLink()) return;
    } catch (e) {
      if (e.code !== 'ENOENT') return;
    }

    // tempPath is hoisted above the try so the finally below can always find
    // it. On Windows, renameSync onto an existing target throws EPERM/EBUSY/
    // EACCES/EEXIST when another process (statusline read, a concurrent
    // session's hook) holds the file open without FILE_SHARE_DELETE —
    // without the retry + guaranteed cleanup here, every such miss left an
    // orphaned temp file behind (#511/#578/#657).
    let tempPath;
    try {
      const nonce = crypto.randomBytes(4).toString('hex');
      tempPath = path.join(realFlagDir, `${tempPrefix}.${process.pid}.${Date.now()}.${nonce}`);
      const O_NOFOLLOW = typeof fs.constants.O_NOFOLLOW === 'number' ? fs.constants.O_NOFOLLOW : 0;
      const flags = fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | O_NOFOLLOW;
      let fd;
      try {
        fd = fs.openSync(tempPath, flags, 0o600);
        if (Buffer.isBuffer(payload)) {
          fs.writeSync(fd, payload, 0, payload.length);
        } else {
          fs.writeSync(fd, String(payload));
        }
        try { fs.fchmodSync(fd, 0o600); } catch (e) { /* best-effort on Windows */ }
      } finally {
        if (fd !== undefined) fs.closeSync(fd);
      }

      // Retry brief lock contention a few times, backing off between attempts.
      let renamed = false;
      for (let attempt = 0; attempt < 3; attempt++) {
        try {
          fs.renameSync(tempPath, realFlagPath);
          renamed = true;
          break;
        } catch (e) {
          const transient = e.code === 'EPERM' || e.code === 'EBUSY' ||
                             e.code === 'EACCES' || e.code === 'EEXIST';
          if (!transient) throw e;
          if (attempt < 2) sleepMs(10 * (attempt + 1));
        }
      }
      if (!renamed && debug) {
        process.stderr.write(`[caveman] ${callerName}: rename contended after 3 attempts; target not updated this write\n`);
      }
    } finally {
      if (tempPath) {
        try {
          fs.unlinkSync(tempPath);
        } catch (error) {
          if (debug && error.code !== 'ENOENT') {
            process.stderr.write(`[caveman] ${callerName}: failed to remove temp file ${tempPath}: ${error.message}\n`);
          }
        }
      }
    }
  } catch (e) {
    // Silent fail — flag is best-effort
  }
}

function safeWriteFlag(flagPath, content) {
  writeAtomicSafe(flagPath, String(content), 'safeWriteFlag', '.caveman-active');
}

function safeWriteBinary(filePath, buf) {
  if (!Buffer.isBuffer(buf) || buf.length === 0) return;
  writeAtomicSafe(filePath, buf, 'safeWriteBinary', '.caveman-chat');
}

function safeReadBinary(filePath, maxBytes) {
  try {
    const st = fs.lstatSync(filePath);
    if (st.isSymbolicLink() || !st.isFile()) return null;
    if (st.size <= 0 || st.size > maxBytes) return null;
    const O_NOFOLLOW = typeof fs.constants.O_NOFOLLOW === 'number' ? fs.constants.O_NOFOLLOW : 0;
    const flags = fs.constants.O_RDONLY | O_NOFOLLOW;
    let fd;
    try {
      fd = fs.openSync(filePath, flags);
      const buf = Buffer.allocUnsafe(st.size);
      let offset = 0;
      while (offset < st.size) {
        const n = fs.readSync(fd, buf, offset, st.size - offset, null);
        if (n <= 0) break;
        offset += n;
      }
      return offset === st.size ? buf : buf.subarray(0, offset);
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }
  } catch (e) {
    return null;
  }
}

// Symlink-safe flag file delete. Symmetric with safeWriteFlag: resolves
// through a symlinked/junctioned parent the same way (ownership check on
// Unix, writable-parent check on win32) and refuses to touch a target that
// is itself a symlink, before unlinking. Without this, any caller that wants
// to clear the flag could delete straight through a junction that
// safeWriteFlag would refuse to write through in the first place — a
// write/delete asymmetry that lets the flag be destroyed but never
// recreated on that machine.
//
// Silent-fails on any filesystem error — the flag is best-effort.
function safeDeleteFlag(flagPath) {
  const debug = process.env.CAVEMAN_DEBUG === '1';
  try {
    const flagDir = path.dirname(flagPath);

    let realFlagDir;
    try {
      const lstat = fs.lstatSync(flagDir);
      if (lstat.isSymbolicLink()) {
        realFlagDir = fs.realpathSync(flagDir);
        const realStat = fs.statSync(realFlagDir);
        if (!realStat.isDirectory()) {
          if (debug) process.stderr.write(`[caveman] safeDeleteFlag: symlink target ${realFlagDir} is not a directory\n`);
          return;
        }
        if (typeof process.getuid === 'function') {
          if (realStat.uid !== process.getuid()) {
            if (debug) process.stderr.write(`[caveman] safeDeleteFlag: symlink target ${realFlagDir} owned by uid ${realStat.uid}, not current user ${process.getuid()}\n`);
            return;
          }
        } else {
          try {
            fs.accessSync(realFlagDir, fs.constants.W_OK);
          } catch (e) {
            if (debug) process.stderr.write(`[caveman] safeDeleteFlag: symlink target ${realFlagDir} is not writable by current user\n`);
            return;
          }
        }
      } else {
        realFlagDir = flagDir;
      }
    } catch (e) {
      return;
    }

    const realFlagPath = path.join(realFlagDir, path.basename(flagPath));
    try {
      if (fs.lstatSync(realFlagPath).isSymbolicLink()) return;
    } catch (e) {
      return;
    }

    fs.unlinkSync(realFlagPath);
  } catch (e) {
    // Silent fail — flag is best-effort
  }
}

// Symlink-safe, size-capped, whitelist-validated flag file read.
// Symmetric with safeWriteFlag: refuses symlinks at the target, caps the read,
// and rejects anything that isn't a known mode. Returns null on any anomaly.
//
// Without this, a local attacker with write access to ~/.claude/ could replace
// the flag with a symlink to ~/.ssh/id_rsa (or any user-readable secret). Every
// reader — statusline, per-turn reinforcement — would slurp that content and
// either echo it to the terminal or inject it into model context.
//
// MAX_FLAG_BYTES is a hard cap. The longest legitimate value is the legacy
// "wenyan-ultra" (12 bytes); 64 leaves slack without enabling exfil.
const MAX_FLAG_BYTES = 64;

function readFlag(flagPath) {
  try {
    let st;
    try {
      st = fs.lstatSync(flagPath);
    } catch (e) {
      return null;
    }
    if (st.isSymbolicLink() || !st.isFile()) return null;
    if (st.size > MAX_FLAG_BYTES) return null;

    const O_NOFOLLOW = typeof fs.constants.O_NOFOLLOW === 'number' ? fs.constants.O_NOFOLLOW : 0;
    const flags = fs.constants.O_RDONLY | O_NOFOLLOW;
    let fd;
    let out;
    try {
      fd = fs.openSync(flagPath, flags);
      const buf = Buffer.alloc(MAX_FLAG_BYTES);
      const n = fs.readSync(fd, buf, 0, MAX_FLAG_BYTES, 0);
      out = buf.slice(0, n).toString('utf8');
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }

    // Legacy levels come back as their current id, so every caller of
    // readFlag (and the session helpers built on it) sees only VALID_MODES.
    return canonicalMode(out.trim());
  } catch (e) {
    return null;
  }
}

// Symlink-safe append. Same parent-dir + symlink-target rules as safeWriteFlag,
// but opens with O_APPEND so concurrent writers from different sessions don't
// clobber each other. Used for the lifetime stats log
// ($CLAUDE_CONFIG_DIR/.caveman-history.jsonl).
//
// Silent-fails on any filesystem error.
function appendFlag(filePath, line) {
  const debug = process.env.CAVEMAN_DEBUG === '1';
  try {
    const dir = path.dirname(filePath);
    fs.mkdirSync(dir, { recursive: true });

    let realDir;
    try {
      const lstat = fs.lstatSync(dir);
      if (lstat.isSymbolicLink()) {
        realDir = fs.realpathSync(dir);
        const realStat = fs.statSync(realDir);
        if (!realStat.isDirectory()) return;
        if (typeof process.getuid === 'function') {
          if (realStat.uid !== process.getuid()) {
            if (debug) process.stderr.write(`[caveman] appendFlag: symlink target ${realDir} owned by uid ${realStat.uid}\n`);
            return;
          }
        } else {
          // Same reasoning as safeWriteFlag's win32 branch: a directory
          // junction resolves to a realpath with no home-directory prefix, so
          // the old check refused the legitimate junctioned config dir it was
          // meant to allow — and silently stopped the lifetime stats log from
          // recording anything. Test what the guard actually cares about.
          try {
            fs.accessSync(realDir, fs.constants.W_OK);
          } catch (e) {
            if (debug) process.stderr.write(`[caveman] appendFlag: symlink target ${realDir} is not writable by current user\n`);
            return;
          }
        }
      } else {
        realDir = dir;
      }
    } catch (e) {
      return;
    }

    const realPath = path.join(realDir, path.basename(filePath));
    try {
      if (fs.lstatSync(realPath).isSymbolicLink()) return;
    } catch (e) {
      if (e.code !== 'ENOENT') return;
    }

    const O_NOFOLLOW = typeof fs.constants.O_NOFOLLOW === 'number' ? fs.constants.O_NOFOLLOW : 0;
    const flags = fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_APPEND | O_NOFOLLOW;
    let fd;
    try {
      fd = fs.openSync(realPath, flags, 0o600);
      fs.writeSync(fd, String(line).replace(/\n$/, '') + '\n');
      try { fs.fchmodSync(fd, 0o600); } catch (e) { /* best-effort on Windows */ }
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }
  } catch (e) {
    // Silent fail — history is best-effort
  }
}

// ─────────────────────────────────────────────────────────────────────────────
// Per-session mode state
//
// The mode is applied per session but used to be stored in ONE file per
// machine. That single fact caused four bugs: parallel sessions shared a mode,
// SessionStart re-derived the default and clobbered an explicit "stop caveman"
// after every auto-compaction, the statusline badge showed the same mode in
// every window, and "off" — expressed as file ABSENCE — could never survive a
// SessionStart.
//
// #691 fixed the compaction case for a mid-session LEVEL change by branching on
// the hook payload's `source`. It cannot fix the other three, because all of
// them are consequences of the storage shape rather than of when the hook
// re-derives: one file cannot hold two windows' modes, and an absent file
// cannot express "deliberately off" distinguishably from "never set".
//
// Storage: $CLAUDE_CONFIG_DIR/.caveman-sessions/<session_id>.mode (+ .prev),
// with the legacy flag kept as a compat mirror.
//
// Every function below accepts a sessionId that may be null or malformed and
// degrades to the previous machine-wide behavior in that case. That is the
// whole backward-compatibility story: the old code path IS the fallback
// branch, so a caller with no session id behaves exactly as it did before.
// ─────────────────────────────────────────────────────────────────────────────

// A session id becomes part of a filesystem path, so it is a path-traversal
// vector. Whitelist the alphabet rather than blacklisting separators — same
// philosophy as VALID_MODES. Claude Code sends a UUID, but the regex stays
// deliberately broad so a future id format degrades to the legacy path instead
// of throwing. Length-capped so a hostile id cannot blow past filename limits.
const SESSION_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;

function validateSessionId(id) {
  if (typeof id !== 'string' || !SESSION_ID_RE.test(id)) return null;
  return id;
}

function legacyFlagPath(claudeDir) {
  return path.join(claudeDir, FLAG_BASENAME);
}

function sessionsDir(claudeDir) {
  return path.join(claudeDir, SESSIONS_DIRNAME);
}

// Returns null for any id the whitelist rejects. The resolved-path containment
// check is redundant while SESSION_ID_RE holds, but it is cheap and it defends
// against a future edit loosening the regex — the same defense-in-depth style
// as the symlink checks in safeWriteFlag.
function sessionStatePath(claudeDir, sessionId, ext) {
  const sid = validateSessionId(sessionId);
  if (!sid) return null;
  const dir = sessionsDir(claudeDir);
  const candidate = path.join(dir, sid + ext);
  if (path.dirname(path.resolve(candidate)) !== path.resolve(dir)) return null;
  return candidate;
}

function sessionActivePath(claudeDir, sessionId) {
  return sessionStatePath(claudeDir, sessionId, '.mode');
}

function sessionPrevPath(claudeDir, sessionId) {
  return sessionStatePath(claudeDir, sessionId, '.prev');
}

// Both "no file" and the literal 'off' mean caveman is off. Collapsing them to
// a single null is what implements the dual-read compat requirement: a missing
// file is the old spelling, a literal 'off' the new durable one.
function offToNull(mode) {
  return (!mode || mode === 'off') ? null : mode;
}

// "What mode is in effect right now" — for every reader (per-turn
// reinforcement gate, ruleset re-emission, statusline, stats).
function resolveActiveMode(claudeDir, sessionId) {
  const sessionPath = sessionActivePath(claudeDir, sessionId);
  if (sessionPath) {
    const stored = readFlag(sessionPath);
    if (stored !== null) return offToNull(stored);
  }
  return offToNull(readFlag(legacyFlagPath(claudeDir)));
}

// "What is literally written for THIS session" — no legacy fallback, and 'off'
// comes back verbatim. Two callers need exactly this: recordModeChange (whose
// comparison against the shared mirror would diff against whatever some OTHER
// session wrote last and spam the log with phantom transitions) and the
// SessionStart continuation branch, which has to tell "this session chose off"
// apart from "this session has no state yet".
function readSessionModeRaw(claudeDir, sessionId) {
  const sessionPath = sessionActivePath(claudeDir, sessionId);
  if (!sessionPath) return readFlag(legacyFlagPath(claudeDir));
  return readFlag(sessionPath);
}

// Single writer for the active mode. Pass null (or 'off') to deactivate.
//
// The session file stores 'off' literally — that is what makes deactivation
// durable across SessionStart. The legacy mirror instead gets UNLINKED, and
// never holds the literal 'off', on purpose: 'off' is already in VALID_MODES,
// so an older caveman-mode-tracker.js reading it from the legacy path would
// clear its !INDEPENDENT_MODES check and inject "CAVEMAN MODE ACTIVE (off)",
// and an older caveman-statusline.sh would render [CAVEMAN:OFF] instead of
// staying silent. Mixed-version installs are real — plugin hooks and
// standalone hooks can both be registered, and settings.json holds a
// statusline path baked in at install time.
function writeSessionMode(claudeDir, sessionId, modeOrNull) {
  const canonical = modeOrNull ? canonicalMode(modeOrNull) : 'off';
  if (!canonical) return;

  const sessionPath = sessionActivePath(claudeDir, sessionId);
  if (sessionPath) safeWriteFlag(sessionPath, canonical);

  const legacy = legacyFlagPath(claudeDir);
  if (canonical === 'off') {
    safeDeleteFlag(legacy);
  } else {
    safeWriteFlag(legacy, canonical);
  }
}

// Displaced-prose-mode memory for one-shot independent modes (#599), scoped to
// the session. Without the scoping, two windows each running /caveman-commit
// would overwrite each other's "where to return to".
//
// Unlike the active mode, prev is stored in EXACTLY ONE place — the session
// file when there is a valid session id, the legacy file otherwise. It is not
// mirrored, and the read/clear helpers must not cross that line either.
//
// Falling back to the legacy prev whenever a session simply has none of its own
// is a real bug, not a convenience: a session where caveman was never on saves
// no prev (there is nothing to displace), so after /caveman-commit it would
// restore from whatever stale machine-wide prev another context left behind and
// switch itself on at that mode. Symmetrically, clearing must not reach across
// and delete machine-wide state on behalf of one session.
function writeSessionPrev(claudeDir, sessionId, mode) {
  const canonical = canonicalMode(mode);
  if (!canonical) return;
  const p = sessionPrevPath(claudeDir, sessionId) || path.join(claudeDir, PREV_BASENAME);
  safeWriteFlag(p, canonical);
}

function readSessionPrev(claudeDir, sessionId) {
  const p = sessionPrevPath(claudeDir, sessionId);
  if (p) return readFlag(p);
  return readFlag(path.join(claudeDir, PREV_BASENAME));
}

function clearSessionPrev(claudeDir, sessionId) {
  const p = sessionPrevPath(claudeDir, sessionId);
  if (p) {
    safeDeleteFlag(p);
    return;
  }
  safeDeleteFlag(path.join(claudeDir, PREV_BASENAME));
}

// Sweep stale per-session files. Called from SessionStart on a genuinely new
// session only — not on every compaction, which is frequent in a long session
// and would spend the 5s hook budget on directory walks.
//
// maxDeletes caps the first sweep on a machine that already accumulated many
// sessions. TTL is overridable via env so tests need not fake two weeks.
const SESSION_TTL_MS = 14 * 24 * 60 * 60 * 1000;

function gcSessionStore(claudeDir, opts) {
  const options = opts || {};
  const envTtl = Number(process.env.CAVEMAN_SESSION_TTL_MS);
  const maxAgeMs = options.maxAgeMs
    || (Number.isFinite(envTtl) && envTtl > 0 ? envTtl : SESSION_TTL_MS);
  const maxDeletes = options.maxDeletes || 500;

  try {
    const dir = sessionsDir(claudeDir);
    const entries = fs.readdirSync(dir);
    const cutoff = Date.now() - maxAgeMs;
    let deleted = 0;
    for (const name of entries) {
      if (deleted >= maxDeletes) break;
      const p = path.join(dir, name);
      try {
        const st = fs.lstatSync(p);
        // Refuse symlinks rather than following them into someone else's file.
        if (st.isSymbolicLink() || !st.isFile()) continue;
        if (st.mtimeMs < cutoff) { fs.unlinkSync(p); deleted++; }
      } catch (e) { /* vanished or unreadable — skip */ }
    }
    return deleted;
  } catch (e) {
    // Missing directory (fresh install) or any fs failure — nothing to do.
    return 0;
  }
}

// Mode-transition log (#601). Whenever the active mode actually changes,
// append {ts, mode, prev, session_id} to
// $CLAUDE_CONFIG_DIR/.caveman-mode-log.jsonl so caveman-stats can attribute
// output tokens to the mode that was active when each message was generated,
// instead of whatever mode the flag holds at stats time. mode/prev are a
// VALID_MODES string or null (null = caveman off). prev lets stats attribute
// messages that predate the first logged transition of a session. No-op when
// the mode is unchanged; best-effort like all flag IO.
//
// session_id is omitted (not null) when unknown, so JSON.stringify drops the
// key and readers written before this field existed see the old shape.
const MODE_LOG_BASENAME = '.caveman-mode-log.jsonl';

// Normalizing through offToNull before comparing matters here: without it a
// durable-off write looks like a transition from 'off' to null and lands a
// phantom entry in the log — and attributing output tokens to a mode named
// 'off' would be meaningless besides.
function recordModeChange(claudeDir, newMode, sessionId) {
  try {
    if (newMode && !canonicalMode(newMode)) return; // not a mode: log nothing
    const current = offToNull(readSessionModeRaw(claudeDir, sessionId));
    const next = offToNull(canonicalMode(newMode));
    if (current === next) return;
    const entry = { ts: Date.now(), mode: next, prev: current };
    const sid = validateSessionId(sessionId);
    if (sid) entry.session_id = sid;
    appendFlag(path.join(claudeDir, MODE_LOG_BASENAME), JSON.stringify(entry));
  } catch (e) {
    // Silent fail — the log is best-effort
  }
}

// Symlink-safe history read. Returns lines (untrimmed) or empty array on any
// anomaly. Caller is responsible for parsing JSON. Does NOT enforce a size cap
// the way readFlag does — history is expected to grow with use.
function readHistory(filePath) {
  try {
    const st = fs.lstatSync(filePath);
    if (st.isSymbolicLink() || !st.isFile()) return [];
    const O_NOFOLLOW = typeof fs.constants.O_NOFOLLOW === 'number' ? fs.constants.O_NOFOLLOW : 0;
    const flags = fs.constants.O_RDONLY | O_NOFOLLOW;
    let fd;
    let raw;
    try {
      fd = fs.openSync(filePath, flags);
      raw = fs.readFileSync(fd, 'utf8');
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }
    return raw.split('\n').filter(line => line.trim());
  } catch (e) {
    return [];
  }
}

// ---------------------------------------------------------------------------
// Caveman ruleset — skills/<mode>/SKILL.md, whole body
//
// Each prose mode is its own skill, so the stored id IS the skill id and the
// body needs no per-level filtering. caveman-activate.js injects it at
// SessionStart; caveman-mode-tracker.js re-injects it when the user switches
// mode mid-session (#975) and reads its thesis line for per-turn
// reinforcement.
//
// It lives here rather than in a new `caveman-ruleset.js` sibling for the reason
// the "Keep mode-state logic in caveman-config.js" rule gives: the hook file set
// is pinned in three places (checksums.sha256, verify_repo.py, the install
// lists) and src/plugins/opencode/plugin.js can only evaluate files it knows by
// name, so a second shared sibling is a standing drift risk. This module is
// already the one file every loader resolves.

const SKILL_MODES = ['caveman', 'ultracave', 'megacave'];

// Used when no SKILL.md resolves (standalone hook install without skills dir).
// Each is the first line under the skill's `# <id>` heading.
const FALLBACK_THESIS = {
  caveman: 'Respond terse like smart caveman. All technical substance stay. Only fluff die.',
  ultracave: 'Respond terse like smart caveman. All technical substance stay. Only fluff die. Then cut again.',
  megacave: '以文言答。技術之實皆存，唯贅言去之。',
};

// Candidate locations, tried in order (#587/#589 — the old single '..' path
// resolved to <plugin_root>/src/skills/, which does not exist, so plugin
// installs silently used the stale fallback ruleset):
//   1. $CLAUDE_PLUGIN_ROOT/skills/<id>/SKILL.md — Claude Code sets
//      CLAUDE_PLUGIN_ROOT when invoking plugin hooks; authoritative when present.
//   2. ../../skills/<id>/SKILL.md — hook at <plugin_root>/src/hooks/
//      (plugin.json layout) or a repo checkout.
//   3. ../skills/<id>/SKILL.md — standalone install with hooks at
//      $CLAUDE_CONFIG_DIR/hooks/ and the skill at $CLAUDE_CONFIG_DIR/skills/<id>/.
// skillId becomes a path segment: callers pass a SKILL_MODES id only.
function skillPathCandidates(hookDir, skillId) {
  const dir = hookDir || __dirname;
  const id = skillId || 'caveman';
  const candidates = [];
  if (process.env.CLAUDE_PLUGIN_ROOT) {
    candidates.push(path.join(process.env.CLAUDE_PLUGIN_ROOT, 'skills', id, 'SKILL.md'));
  }
  candidates.push(
    path.join(dir, '..', '..', 'skills', id, 'SKILL.md'),
    path.join(dir, '..', 'skills', id, 'SKILL.md')
  );
  return candidates;
}

// The mode's SKILL.md body with YAML frontmatter stripped, or null when the
// mode has no skill file (off, one-shot modes) or none resolves — callers
// then use fallbackRuleset() below.
function loadRuleset(mode, hookDir) {
  const id = canonicalMode(mode);
  if (!SKILL_MODES.includes(id)) return null;
  for (const candidate of skillPathCandidates(hookDir, id)) {
    try {
      return fs.readFileSync(candidate, 'utf8').replace(/^---[\s\S]*?---\s*/, '');
    } catch (e) { /* try next candidate */ }
  }
  return null;
}

// First non-empty line after the skill's `# <id>` heading — the one-sentence
// statement of the mode, used for per-turn reinforcement.
function thesisLine(mode, hookDir) {
  const id = canonicalMode(mode);
  if (!SKILL_MODES.includes(id)) return null;
  const lines = (loadRuleset(id, hookDir) || '').split(/\r?\n/);
  const heading = lines.findIndex((line) => line.trim() === '# ' + id);
  const line = heading === -1 ? null : lines.slice(heading + 1).find((l) => l.trim());
  return line ? line.trim() : FALLBACK_THESIS[id];
}

// The ruleset body when no SKILL.md resolves (standalone hook install without
// skills dir): the caveman thesis plus the nine rule headlines of
// skills/caveman, then the mode's own thesis for ultracave/megacave. Rule 8
// keeps its "never switch" sentence: a headline alone lost the #812 language
// rule for every fallback-install user. megacave answers in 文言 by design, so
// it gets its own rule 8 instead of one its thesis contradicts. Shared so a
// mid-session switch on that install carries the same rules SessionStart did.
function fallbackRuleset(mode, hookDir) {
  const id = canonicalMode(mode) || mode;
  const modeThesis = id !== 'caveman' ? thesisLine(id, hookDir) : null;
  return 'Respond terse like smart caveman. All technical substance stay. Only fluff die.\n\n' +
    '1. Answer first.\n' +
    '2. Kill ceremony.\n' +
    '3. Short word.\n' +
    '4. Articles optional, meaning never.\n' +
    '5. One idea per sentence.\n' +
    '6. Payload verbatim.\n' +
    '7. Tool runs: bounded status.\n' +
    (id === 'megacave'
      ? '8. Prose in 文言. Code, commands, paths, errors in their original script.\n'
      : "8. User's language. Compress the style, not the language. Never switch because of quoted text.\n") +
    '9. Never perform caveman.\n\n' +
    'Plain prose for security warnings, irreversible actions, and anything persisted outside chat (code, commits, PRs, docs).' +
    (modeThesis ? '\n\n' + modeThesis : '');
}

// The banner both loaders put above the ruleset, so the label the model reads
// cannot drift between SessionStart and a mid-session switch.
function rulesetBanner(mode) {
  return 'CAVEMAN MODE ACTIVE — mode: ' + (canonicalMode(mode) || mode);
}

// Binary chat snapshot codec and per-workspace retake storage.
// Format (44-byte header + zlib-deflate JSON payload):
//   0..5   "CVCHAT"
//   6      0x01 (format version)
//   7      0x01 (zlib deflate)
//   8..11  uint32BE compressed payload byte length
//   12..43 sha256 of the uncompressed UTF-8 JSON payload
//   44..   compressed payload bytes
const CHAT_BIN_MAGIC = Buffer.from([0x43, 0x56, 0x43, 0x48, 0x41, 0x54, 0x01, 0x01]);
const CHAT_BIN_HEADER_LEN = 44;
const MAX_CHAT_BIN_BYTES = 2 * 1024 * 1024;
const MAX_CHAT_JSON_BYTES = 512 * 1024;
const MAX_CHAT_MESSAGES = 40;
const MAX_CHAT_MSG_CHARS = 2000;
const MAX_RETAKE_CHARS = 6000;

function normalizeWorkspaceCwd(cwd) {
  if (typeof cwd !== 'string' || !cwd.trim()) return null;
  try {
    const resolved = path.resolve(cwd);
    return process.platform === 'win32' ? resolved.toLowerCase() : resolved;
  } catch (e) {
    return null;
  }
}

function workspaceChatHash(cwd) {
  const norm = normalizeWorkspaceCwd(cwd);
  if (!norm) return null;
  return crypto.createHash('sha256').update(norm, 'utf8').digest('hex').slice(0, 16);
}

function sessionChatPath(claudeDir, sessionId) {
  return sessionStatePath(claudeDir, sessionId, '.chat.bin');
}

function workspaceChatPath(claudeDir, cwd) {
  const hash = workspaceChatHash(cwd);
  if (!hash) return null;
  const dir = sessionsDir(claudeDir);
  const candidate = path.join(dir, `latest-${hash}.chat.bin`);
  if (path.dirname(path.resolve(candidate)) !== path.resolve(dir)) return null;
  return candidate;
}

function normalizeChatMessages(messages) {
  if (!Array.isArray(messages)) return [];
  const cleaned = [];
  for (const m of messages) {
    if (!m || typeof m !== 'object') continue;
    const role = m.role === 'user' || m.role === 'assistant' ? m.role : null;
    if (!role || typeof m.text !== 'string') continue;
    const trimmed = m.text.trim();
    if (!trimmed) continue;
    const text = trimmed.length > MAX_CHAT_MSG_CHARS
      ? trimmed.slice(0, MAX_CHAT_MSG_CHARS) + '...'
      : trimmed;
    const entry = { role, text };
    if (Number.isFinite(m.ts)) entry.ts = m.ts;
    cleaned.push(entry);
  }
  return cleaned.length > MAX_CHAT_MESSAGES
    ? cleaned.slice(cleaned.length - MAX_CHAT_MESSAGES)
    : cleaned;
}

function encodeBinaryChat(chat) {
  if (!chat || typeof chat !== 'object') return null;
  const messages = normalizeChatMessages(chat.messages);
  if (messages.length === 0) return null;
  const payload = {
    v: 1,
    sessionId: validateSessionId(chat.sessionId) || String(chat.sessionId || '').slice(0, 128),
    cwd: typeof chat.cwd === 'string' ? chat.cwd : '',
    mode: canonicalMode(chat.mode) || null,
    model: typeof chat.model === 'string' ? chat.model : null,
    savedAt: Number.isFinite(chat.savedAt) ? chat.savedAt : Date.now(),
    outputTokens: Number.isSafeInteger(chat.outputTokens) ? chat.outputTokens : null,
    cacheReadTokens: Number.isSafeInteger(chat.cacheReadTokens) ? chat.cacheReadTokens : null,
    turns: Number.isSafeInteger(chat.turns) ? chat.turns : messages.length,
    messages,
  };
  let jsonBuf = Buffer.from(JSON.stringify(payload), 'utf8');
  while (jsonBuf.length > MAX_CHAT_JSON_BYTES && payload.messages.length > 1) {
    payload.messages.shift();
    jsonBuf = Buffer.from(JSON.stringify(payload), 'utf8');
  }
  if (jsonBuf.length > MAX_CHAT_JSON_BYTES) return null;
  const digest = crypto.createHash('sha256').update(jsonBuf).digest();
  const compressed = zlib.deflateSync(jsonBuf, { level: 6 });
  const header = Buffer.allocUnsafe(CHAT_BIN_HEADER_LEN);
  CHAT_BIN_MAGIC.copy(header, 0);
  header.writeUInt32BE(compressed.length, 8);
  digest.copy(header, 12);
  return Buffer.concat([header, compressed]);
}

function decodeBinaryChat(buf) {
  try {
    if (!Buffer.isBuffer(buf) || buf.length < CHAT_BIN_HEADER_LEN || buf.length > MAX_CHAT_BIN_BYTES) {
      return null;
    }
    if (!buf.subarray(0, 8).equals(CHAT_BIN_MAGIC)) return null;
    const payloadLen = buf.readUInt32BE(8);
    if (payloadLen === 0 || CHAT_BIN_HEADER_LEN + payloadLen !== buf.length) return null;
    const expectedDigest = buf.subarray(12, 44);
    const compressed = buf.subarray(44);
    const jsonBuf = zlib.inflateSync(compressed, { maxOutputLength: MAX_CHAT_JSON_BYTES });
    const actualDigest = crypto.createHash('sha256').update(jsonBuf).digest();
    if (!crypto.timingSafeEqual(expectedDigest, actualDigest)) return null;
    const parsed = JSON.parse(jsonBuf.toString('utf8'));
    if (!parsed || typeof parsed !== 'object' || parsed.v !== 1 || !Array.isArray(parsed.messages)) {
      return null;
    }
    return parsed;
  } catch (e) {
    return null;
  }
}

function writeBinaryChat(claudeDir, chat) {
  try {
    const bin = encodeBinaryChat(chat);
    if (!bin) return false;
    const sessionPath = sessionChatPath(claudeDir, chat.sessionId);
    if (sessionPath) safeWriteBinary(sessionPath, bin);
    const wsPath = workspaceChatPath(claudeDir, chat.cwd);
    if (wsPath) safeWriteBinary(wsPath, bin);
    return Boolean(sessionPath || wsPath);
  } catch (e) {
    return false;
  }
}

function readLatestBinaryChat(claudeDir, cwd, currentSessionId) {
  const wsPath = workspaceChatPath(claudeDir, cwd);
  if (!wsPath) return null;
  const buf = safeReadBinary(wsPath, MAX_CHAT_BIN_BYTES);
  if (!buf) return null;
  const chat = decodeBinaryChat(buf);
  if (!chat || !Array.isArray(chat.messages) || chat.messages.length === 0) return null;
  const envTtl = Number(process.env.CAVEMAN_SESSION_TTL_MS);
  const maxAgeMs = Number.isFinite(envTtl) && envTtl > 0 ? envTtl : SESSION_TTL_MS;
  if (Number.isFinite(chat.savedAt) && (Date.now() - chat.savedAt) > maxAgeMs) return null;
  if (currentSessionId && chat.sessionId && chat.sessionId === currentSessionId) return null;
  return chat;
}

function formatRetakenChatContext(chat, maxChars = MAX_RETAKE_CHARS) {
  if (!chat || !Array.isArray(chat.messages) || chat.messages.length === 0) return null;
  const sid = chat.sessionId || 'unknown';
  const modeLabel = chat.mode || 'caveman';
  const header = `PREVIOUS CAVEMAN CHAT RESTORED (from binary snapshot, session ${sid}, mode: ${modeLabel}, ${chat.messages.length} messages):`;
  const selected = [];
  let used = header.length;
  for (let i = chat.messages.length - 1; i >= 0; i--) {
    const m = chat.messages[i];
    if (!m || (m.role !== 'user' && m.role !== 'assistant') || typeof m.text !== 'string') continue;
    const line = `[${m.role}] ${m.text.trim()}`;
    if (used + line.length + 1 > maxChars) {
      if (selected.length === 0) {
        const avail = Math.max(80, maxChars - header.length - 16);
        selected.push(`[${m.role}] ${m.text.trim().slice(0, avail)}...`);
      }
      break;
    }
    selected.push(line);
    used += line.length + 1;
  }
  if (selected.length === 0) return null;
  selected.reverse();
  return header + '\n' + selected.join('\n');
}

module.exports = {
  getDefaultMode, getReinforce, getChatBinarySave, getChatRetake,
  getConfigDir, getConfigPath, findRepoConfigPath, VALID_MODES,
  parseConfigFile,
  canonicalMode,
  safeWriteFlag, safeDeleteFlag, readFlag, appendFlag, readHistory,
  safeWriteBinary, safeReadBinary,
  recordModeChange, MODE_LOG_BASENAME,
  // Per-session state
  SESSIONS_DIRNAME, FLAG_BASENAME, PREV_BASENAME,
  validateSessionId, legacyFlagPath, sessionsDir,
  sessionActivePath, sessionPrevPath, sessionChatPath, workspaceChatPath,
  resolveActiveMode, readSessionModeRaw, writeSessionMode,
  writeSessionPrev, readSessionPrev, clearSessionPrev,
  gcSessionStore,
  // Binary chat snapshot & retake
  CHAT_BIN_MAGIC, encodeBinaryChat, decodeBinaryChat,
  writeBinaryChat, readLatestBinaryChat, formatRetakenChatContext,
  // Ruleset injection
  skillPathCandidates, loadRuleset, thesisLine, rulesetBanner, fallbackRuleset,
};
