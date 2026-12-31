import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';

const require = createRequire(import.meta.url);
const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const STATS = path.join(ROOT, 'src/hooks/caveman-stats.js');
const ACTIVATE = path.join(ROOT, 'src/hooks/caveman-activate.js');
const config = require(path.join(ROOT, 'src/hooks/caveman-config.js'));

function setupFixture(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'caveman-binchat-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const claudeDir = path.join(dir, 'claude');
  const repoA = path.join(dir, 'repo-a');
  const repoB = path.join(dir, 'repo-b');
  fs.mkdirSync(claudeDir, { recursive: true });
  fs.mkdirSync(repoA, { recursive: true });
  fs.mkdirSync(repoB, { recursive: true });
  const env = {
    ...process.env,
    HOME: dir,
    USERPROFILE: dir,
    CLAUDE_CONFIG_DIR: claudeDir,
    XDG_CONFIG_HOME: path.join(dir, 'xdg'),
    APPDATA: path.join(dir, 'appdata'),
  };
  delete env.CAVEMAN_DEFAULT_MODE;
  delete env.CAVEMAN_CHAT_BINARY;
  delete env.CAVEMAN_CHAT_RETAKE;
  delete env.CLAUDE_CODE_ENTRYPOINT;
  return { dir, claudeDir, repoA, repoB, env };
}

function makeTranscript(filePath, cwd) {
  const lines = [
    {
      type: 'user',
      cwd,
      timestamp: '2026-12-30T10:00:00.000Z',
      message: { role: 'user', content: '<system-reminder>ignore me</system-reminder>' },
    },
    {
      type: 'user',
      cwd,
      timestamp: '2026-12-30T10:00:01.000Z',
      message: { role: 'user', content: 'why does react re-render?' },
    },
    {
      type: 'assistant',
      requestId: 'req_1',
      timestamp: '2026-12-30T10:00:02.000Z',
      message: {
        id: 'msg_1',
        model: 'claude-sonnet-5-5',
        content: [{ type: 'text', text: 'New object ref each render. Wrap prop in useMemo.' }],
        usage: { output_tokens: 18, cache_read_input_tokens: 400 },
      },
    },
  ];
  fs.writeFileSync(filePath, lines.map((l) => JSON.stringify(l)).join('\n') + '\n');
}

test('binary codec round-trips and rejects tampered bytes', () => {
  const encoded = config.encodeBinaryChat({
    sessionId: 'sess-codec',
    cwd: '/tmp/proj',
    mode: 'caveman',
    model: 'claude-sonnet-5-5',
    outputTokens: 25,
    cacheReadTokens: 100,
    turns: 1,
    messages: [
      { role: 'user', text: 'check bug' },
      { role: 'assistant', text: 'Fixed null guard.' },
    ],
  });
  assert.ok(Buffer.isBuffer(encoded));
  assert.equal(encoded.subarray(0, 6).toString('ascii'), 'CVCHAT');
  assert.equal(encoded[6], 0x01);
  assert.equal(encoded[7], 0x01);

  const decoded = config.decodeBinaryChat(encoded);
  assert.equal(decoded.sessionId, 'sess-codec');
  assert.equal(decoded.mode, 'caveman');
  assert.equal(decoded.messages.length, 2);
  assert.equal(decoded.messages[1].text, 'Fixed null guard.');

  const tampered = Buffer.from(encoded);
  tampered[tampered.length - 1] ^= 0xff;
  assert.equal(config.decodeBinaryChat(tampered), null);
});

test('SessionEnd saves binary chat when caveman saves tokens and SessionStart retakes it in same workspace', (t) => {
  const { dir, claudeDir, repoA, repoB, env } = setupFixture(t);
  const transcript = path.join(dir, 'sess-1.jsonl');
  makeTranscript(transcript, repoA);

  // Activate session 1 in caveman mode.
  const start1 = spawnSync(process.execPath, [ACTIVATE], {
    env, input: JSON.stringify({ session_id: 'sess-1', cwd: repoA, source: 'startup' }), encoding: 'utf8',
  });
  assert.equal(start1.status, 0, start1.stderr);
  assert.match(start1.stdout, /CAVEMAN MODE ACTIVE/);
  assert.doesNotMatch(start1.stdout, /PREVIOUS CAVEMAN CHAT RESTORED/);

  // SessionEnd --record saves binary chat alongside lifetime stats.
  const end1 = spawnSync(process.execPath, [STATS, '--record'], {
    env, input: JSON.stringify({ session_id: 'sess-1', transcript_path: transcript, cwd: repoA }), encoding: 'utf8',
  });
  assert.equal(end1.status, 0, end1.stderr);

  const sessionBinPath = config.sessionChatPath(claudeDir, 'sess-1');
  const wsBinPath = config.workspaceChatPath(claudeDir, repoA);
  assert.ok(fs.existsSync(sessionBinPath), 'per-session .chat.bin should be saved');
  assert.ok(fs.existsSync(wsBinPath), 'per-workspace latest .chat.bin should be saved');

  const decoded = config.decodeBinaryChat(fs.readFileSync(wsBinPath));
  assert.equal(decoded.sessionId, 'sess-1');
  assert.equal(decoded.messages.length, 2);
  assert.equal(decoded.messages[0].text, 'why does react re-render?');

  // New session in repoA retakes the saved binary chat automatically.
  const start2 = spawnSync(process.execPath, [ACTIVATE], {
    env, input: JSON.stringify({ session_id: 'sess-2', cwd: repoA, source: 'startup' }), encoding: 'utf8',
  });
  assert.equal(start2.status, 0, start2.stderr);
  assert.match(start2.stdout, /PREVIOUS CAVEMAN CHAT RESTORED/);
  assert.match(start2.stdout, /Wrap prop in useMemo\./);
  assert.doesNotMatch(start2.stdout, /ignore me/);

  // /clear and resume do NOT re-inject the old chat.
  for (const source of ['clear', 'resume', 'compact']) {
    const res = spawnSync(process.execPath, [ACTIVATE], {
      env, input: JSON.stringify({ session_id: 'sess-2', cwd: repoA, source }), encoding: 'utf8',
    });
    assert.equal(res.status, 0, res.stderr);
    assert.doesNotMatch(res.stdout, /PREVIOUS CAVEMAN CHAT RESTORED/, `${source} must not retake`);
  }

  // Different workspace does NOT retake repoA's chat.
  const startOther = spawnSync(process.execPath, [ACTIVATE], {
    env, input: JSON.stringify({ session_id: 'sess-3', cwd: repoB, source: 'startup' }), encoding: 'utf8',
  });
  assert.equal(startOther.status, 0, startOther.stderr);
  assert.doesNotMatch(startOther.stdout, /PREVIOUS CAVEMAN CHAT RESTORED/);

  // Opt-out via CAVEMAN_CHAT_RETAKE=0 skips retake.
  const optOut = spawnSync(process.execPath, [ACTIVATE], {
    env: { ...env, CAVEMAN_CHAT_RETAKE: '0' },
    input: JSON.stringify({ session_id: 'sess-4', cwd: repoA, source: 'startup' }),
    encoding: 'utf8',
  });
  assert.equal(optOut.status, 0, optOut.stderr);
  assert.doesNotMatch(optOut.stdout, /PREVIOUS CAVEMAN CHAT RESTORED/);
});

test('off session does not save binary chat', (t) => {
  const { dir, claudeDir, repoA, env } = setupFixture(t);
  const transcript = path.join(dir, 'sess-off.jsonl');
  makeTranscript(transcript, repoA);

  const offEnv = { ...env, CAVEMAN_DEFAULT_MODE: 'off' };
  spawnSync(process.execPath, [ACTIVATE], {
    env: offEnv, input: JSON.stringify({ session_id: 'sess-off', cwd: repoA, source: 'startup' }), encoding: 'utf8',
  });
  spawnSync(process.execPath, [STATS, '--record'], {
    env: offEnv, input: JSON.stringify({ session_id: 'sess-off', transcript_path: transcript, cwd: repoA }), encoding: 'utf8',
  });

  assert.equal(fs.existsSync(config.sessionChatPath(claudeDir, 'sess-off')), false);
  assert.equal(fs.existsSync(config.workspaceChatPath(claudeDir, repoA)), false);
});
