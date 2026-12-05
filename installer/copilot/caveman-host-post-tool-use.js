'use strict';

// GitHub Copilot CLI postToolUse hook. It receives the exact text the model is
// about to see for a tool call, compresses it, and returns a replacement:
//
//   { modifiedResult: { resultType: "success", textResultForLlm: "..." } }
//
// This is the only Caveman path that works under Auto model selection, because
// it runs in the host's tool pipeline before the text enters the context and
// never depends on the model choosing to call a tool.
//
// Fail toward the original: any error, missing engine, or result that is not
// smaller prints `{}`, which keeps the tool result untouched.
//
// Reference: https://docs.github.com/en/copilot/reference/hooks-reference

const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const DEFAULT_MIN_BYTES = 2048;
const ENGINE_TIMEOUT_MS = 4000;
const MAX_PAYLOAD_BYTES = 32 * 1024 * 1024;

function finish(value) {
  try {
    process.stdout.write(JSON.stringify(value));
  } catch {
    // Nothing else can be reported from a hook; the original result stands.
  }
  process.exit(0);
}

// Hooks read stdin to the first complete JSON object, never to EOF: a host that
// keeps the pipe open would otherwise hang the session.
function readFirstObject(onDone) {
  let buffer = '';
  let settled = false;
  const settle = (text) => {
    if (settled) return;
    settled = true;
    onDone(text);
  };
  process.stdin.setEncoding('utf8');
  process.stdin.on('data', (chunk) => {
    if (settled) return;
    buffer += chunk;
    if (buffer.length > MAX_PAYLOAD_BYTES) return settle(buffer);
    let depth = 0;
    let start = -1;
    for (let i = 0; i < buffer.length; i++) {
      const ch = buffer[i];
      if (ch === '"') {
        // Skip a string literal so braces inside quotes cannot unbalance us.
        i++;
        while (i < buffer.length && buffer[i] !== '"') i += buffer[i] === '\\' ? 2 : 1;
        continue;
      }
      if (ch === '{') {
        if (depth === 0) start = i;
        depth++;
      } else if (ch === '}') {
        depth--;
        if (depth === 0 && start >= 0) return settle(buffer.slice(start, i + 1));
      }
    }
  });
  process.stdin.on('end', () => settle(buffer));
}

function toolText(payload) {
  // camelCase is the runtime shape; the VS Code compatible shape is snake_case.
  const result = payload.toolResult || payload.tool_result;
  if (!result || typeof result !== 'object') return null;
  const text = result.textResultForLlm ?? result.text_result_for_llm;
  return typeof text === 'string' ? text : null;
}

function resolveEngine() {
  const configured = (process.env.CAVEMAN_ENGINE_BIN || '').trim();
  if (configured && fs.existsSync(configured)) return configured;
  const home = path.join(os.homedir(), '.caveman', 'bin', 'caveman-engine');
  if (fs.existsSync(home)) return home;
  return 'caveman-engine';
}

function recoveryHandle(stderr) {
  for (const line of String(stderr || '').split('\n')) {
    const trimmed = line.trim();
    if (!trimmed.startsWith('{')) continue;
    try {
      const meta = JSON.parse(trimmed);
      if (typeof meta.recovery_handle === 'string' && meta.recovery_handle.startsWith('ccr_')) {
        return meta.recovery_handle;
      }
      if (meta.ratio === 0) return null;
    } catch {
      // Not the metadata line.
    }
  }
  return null;
}

readFirstObject((raw) => {
  if (!raw) return finish({});
  let payload;
  try {
    payload = JSON.parse(raw);
  } catch {
    return finish({});
  }
  const text = toolText(payload);
  if (!text) return finish({});

  const minBytes = Number(process.env.CAVEMAN_COPILOT_HOOK_MIN_BYTES) || DEFAULT_MIN_BYTES;
  if (Buffer.byteLength(text) < minBytes) return finish({});

  const engine = resolveEngine();
  let run;
  try {
    run = spawnSync(engine, ['compress'], {
      input: text,
      encoding: 'utf8',
      timeout: ENGINE_TIMEOUT_MS,
      maxBuffer: 64 * 1024 * 1024,
      windowsHide: true,
      // The engine keeps the original in the same CCR store the MCP retrieve
      // tool reads, so a handle from here resolves there.
      env: process.env,
    });
  } catch {
    return finish({});
  }
  if (!run || run.status !== 0 || typeof run.stdout !== 'string') return finish({});

  const compressed = run.stdout;
  if (!compressed.trim()) return finish({});
  if (Buffer.byteLength(compressed) >= Buffer.byteLength(text)) return finish({});

  const handle = recoveryHandle(run.stderr);
  const trailer = handle
    ? `\n[caveman: original stored as ${handle}; exact text is available with the caveman_retrieve tool]`
    : '';
  return finish({ modifiedResult: { resultType: 'success', textResultForLlm: compressed + trailer } });
});