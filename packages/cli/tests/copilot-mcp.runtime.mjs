import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { runCli } from "./_cli.mjs";

const here = dirname(fileURLToPath(import.meta.url));

function fixture() {
  const root = mkdtempSync(join(here, ".copilot-mcp-test-"));
  const home = join(root, "user home");
  const cavemanHome = join(root, "caveman home");
  const bin = join(root, "host bin");
  const serverDir = join(root, "mcp bin");
  mkdirSync(home, { recursive: true });
  mkdirSync(bin, { recursive: true });
  mkdirSync(serverDir, { recursive: true });

  const copilotScript = join(bin, "copilot.mjs");
  writeFileSync(copilotScript, `import { appendFileSync, mkdirSync, rmSync } from "node:fs";
const args = process.argv.slice(2);
appendFileSync(process.env.COPILOT_LOG, JSON.stringify(args) + "\\n");
const action = args[1];
if (action === "list") {
  process.stdout.write(process.env.COPILOT_LIST_JSON ?? '{"mcpServers":{}}');
  process.exit(Number(process.env.COPILOT_LIST_EXIT ?? 0));
}
if (action === "get") {
  process.stdout.write(process.env.COPILOT_GET_JSON ?? "{}");
  process.exit(Number(process.env.COPILOT_GET_EXIT ?? 0));
}
if (action === "add") process.exit(Number(process.env.COPILOT_ADD_EXIT ?? 0));
if (action === "remove") {
  const replaceOwner = process.env.COPILOT_REMOVE_REPLACE_OWNER;
  if (replaceOwner) {
    rmSync(replaceOwner, { force: true });
    mkdirSync(replaceOwner);
  }
  process.exit(Number(process.env.COPILOT_REMOVE_EXIT ?? 0));
}
process.exit(2);
`);

  let copilot;
  if (process.platform === "win32") {
    copilot = join(bin, "copilot.cmd");
    writeFileSync(copilot, `@echo off\r\n"${process.execPath}" "${copilotScript}" %*\r\n`);
  } else {
    copilot = join(bin, "copilot");
    writeFileSync(copilot, `#!${process.execPath}\nimport "${copilotScript.replaceAll("\\", "\\\\")}";\n`);
    chmodSync(copilot, 0o755);
  }

  let mcpCommand;
  let mcpArgs = [];
  const mcpScript = join(serverDir, "caveman mcp server.mjs");
  writeFileSync(mcpScript, "process.exit(0);\n");
  if (process.platform === "win32") {
    mcpCommand = process.execPath;
    mcpArgs = [mcpScript];
  } else {
    mcpCommand = join(serverDir, "caveman-mcp");
    writeFileSync(mcpCommand, `#!${process.execPath}\nprocess.exit(0);\n`);
    chmodSync(mcpCommand, 0o755);
  }

  const log = join(root, "copilot-log.jsonl");
  const env = {
    ...process.env,
    HOME: home,
    USERPROFILE: home,
    CAVEMAN_HOME: cavemanHome,
    CAVEMAN_MCP_BIN: mcpCommand,
    COPILOT_LOG: log,
    PATH: bin,
    CI: "1",
    NO_COLOR: "1",
  };
  if (process.platform === "win32") env.PATHEXT = ".COM;.EXE;.BAT;.CMD";

  const recordPath = (serverName = "caveman") => join(cavemanHome, "integrations", "copilot-mcp", `${serverName}.json`);
  const calls = () => existsSync(log) ? readFileSync(log, "utf8").trim().split("\n").filter(Boolean).map(JSON.parse) : [];
  const cleanup = () => rmSync(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 50 });
  return { root, home, cavemanHome, bin, copilot, copilotScript, env, mcpCommand, mcpArgs, mcpScript, recordPath, calls, cleanup };
}

function registration(f) {
  return { source: "user", command: f.mcpCommand, args: f.mcpArgs };
}

function writeOwnership(f, value = registration(f), serverName = "caveman") {
  const path = f.recordPath(serverName);
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, JSON.stringify(value));
  return path;
}

async function install(f, serverName = "caveman") {
  const argv = ["mcp", "install", "copilot"];
  if (serverName !== "caveman") argv.push("--server", serverName);
  return runCli(argv, { env: f.env, prefix: "tools" });
}

async function uninstall(f, serverName = "caveman") {
  const argv = ["mcp", "uninstall", "copilot"];
  if (serverName !== "caveman") argv.push("--server", serverName);
  return runCli(argv, { env: f.env, prefix: "tools" });
}

test("Copilot install uses native add and records ownership after success", async () => {
  const f = fixture();
  try {
    const result = await install(f);
    assert.equal(result.code, 0, result.stderr);
    const calls = f.calls();
    assert.deepEqual(calls[0], ["mcp", "list", "--json"]);
    assert.deepEqual(calls[1], ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs]);
    const owner = JSON.parse(readFileSync(f.recordPath(), "utf8"));
    assert.deepEqual(owner, registration(f));
    assert.equal(calls.length, 2);
    assert.ok(
      [owner.command, ...owner.args].some((arg) => arg.includes(" ")),
      "the MCP executable or script path with spaces must remain a single argv value",
    );
  } finally {
    f.cleanup();
  }
});

test("an existing Copilot registration blocks install without changing it", async () => {
  const f = fixture();
  const existing = { source: "project", command: "other-mcp", args: ["--keep"] };
  f.env.COPILOT_LIST_JSON = JSON.stringify({ mcpServers: { caveman: existing } });
  try {
    const result = await install(f);
    assert.notEqual(result.code, 0);
    assert.deepEqual(f.calls(), [["mcp", "list", "--json"]]);
    assert.deepEqual(JSON.parse(f.env.COPILOT_LIST_JSON).mcpServers.caveman, existing);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("Copilot uninstall removes only a matching owned user registration", async () => {
  const f = fixture();
  writeOwnership(f);
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: registration(f) });
  try {
    const result = await uninstall(f);
    assert.equal(result.code, 0, result.stderr);
    assert.deepEqual(f.calls(), [["mcp", "get", "caveman", "--json"], ["mcp", "remove", "caveman"]]);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("absent or changed Copilot ownership preserves the registration", async () => {
  const absent = fixture();
  try {
    const result = await uninstall(absent);
    assert.notEqual(result.code, 0);
    assert.deepEqual(absent.calls(), []);
  } finally {
    absent.cleanup();
  }

  const changed = fixture();
  const owner = writeOwnership(changed);
  changed.env.COPILOT_GET_JSON = JSON.stringify({
    caveman: { source: "user", command: "changed-mcp", args: ["--keep"] },
  });
  try {
    const result = await uninstall(changed);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /preserving it and its ownership record/i);
    assert.deepEqual(changed.calls(), [["mcp", "get", "caveman", "--json"]]);
    assert.equal(existsSync(owner), true);
  } finally {
    changed.cleanup();
  }

  const absentRegistration = fixture();
  const absentOwner = writeOwnership(absentRegistration);
  absentRegistration.env.COPILOT_GET_JSON = JSON.stringify({});
  try {
    const result = await uninstall(absentRegistration);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /preserving it and its ownership record/i);
    assert.deepEqual(absentRegistration.calls(), [["mcp", "get", "caveman", "--json"]]);
    assert.equal(existsSync(absentOwner), true);
  } finally {
    absentRegistration.cleanup();
  }
});

test("Copilot install rolls back add when the ownership record cannot be saved", async () => {
  const f = fixture();
  mkdirSync(f.cavemanHome, { recursive: true });
  writeFileSync(join(f.cavemanHome, "integrations"), "not a directory");
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: registration(f) });
  try {
    const result = await install(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /was added.*registration was rolled back/i);
    assert.deepEqual(f.calls(), [
      ["mcp", "list", "--json"],
      ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs],
      ["mcp", "get", "caveman", "--json"],
      ["mcp", "remove", "caveman"],
    ]);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("Copilot install preserves a registration another process replaced before rollback", async () => {
  const f = fixture();
  mkdirSync(f.cavemanHome, { recursive: true });
  writeFileSync(join(f.cavemanHome, "integrations"), "not a directory");
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: { source: "user", command: "other-mcp", args: ["--keep"] } });
  try {
    const result = await install(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /changed before rollback/i);
    assert.match(result.stderr, /left in place/i);
    assert.deepEqual(f.calls(), [
      ["mcp", "list", "--json"],
      ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs],
      ["mcp", "get", "caveman", "--json"],
    ]);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("Copilot install preserves the registration when rollback cannot reverify it", async () => {
  const f = fixture();
  mkdirSync(f.cavemanHome, { recursive: true });
  writeFileSync(join(f.cavemanHome, "integrations"), "not a directory");
  f.env.COPILOT_GET_EXIT = "9";
  try {
    const result = await install(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /could not be verified/i);
    assert.deepEqual(f.calls(), [
      ["mcp", "list", "--json"],
      ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs],
      ["mcp", "get", "caveman", "--json"],
    ]);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("Copilot install gives manual recovery instructions if add rollback fails", async () => {
  const f = fixture();
  mkdirSync(f.cavemanHome, { recursive: true });
  writeFileSync(join(f.cavemanHome, "integrations"), "not a directory");
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: registration(f) });
  f.env.COPILOT_REMOVE_EXIT = "9";
  try {
    const result = await install(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /copilot mcp remove caveman/i);
    assert.deepEqual(f.calls(), [
      ["mcp", "list", "--json"],
      ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs],
      ["mcp", "get", "caveman", "--json"],
      ["mcp", "remove", "caveman"],
    ]);
    assert.equal(existsSync(f.recordPath()), false);
  } finally {
    f.cleanup();
  }
});

test("Copilot install failures are explicit and preserve ownership state", async (t) => {
  const cases = [
    ["missing Copilot", (f) => { f.env.PATH = join(f.root, "no copilot"); }, "not found"],
    ["missing MCP binary", (f) => { f.env.CAVEMAN_MCP_BIN = join(f.root, "missing mcp"); }, "MCP"],
    ["malformed Copilot listing", (f) => { f.env.COPILOT_LIST_JSON = '{"mcpServers":'; }, "JSON"],
    ["Copilot listing missing mcpServers", (f) => { f.env.COPILOT_LIST_JSON = "{}"; }, "mcpServers"],
    ["failed Copilot add", (f) => { f.env.COPILOT_ADD_EXIT = "7"; }, "add"],
  ];
  for (const [name, configure, expectedError] of cases) {
    await t.test(name, async () => {
      const f = fixture();
      try {
        configure(f);
        const result = await install(f);
        assert.notEqual(result.code, 0);
        assert.match(result.stderr, new RegExp(expectedError, "i"));
        assert.equal(existsSync(f.recordPath()), false);
        const calls = f.calls();
        if (name === "missing Copilot" || name === "missing MCP binary") assert.deepEqual(calls, []);
        if (name.includes("Copilot listing")) assert.deepEqual(calls, [["mcp", "list", "--json"]]);
        if (name === "failed Copilot add") {
          assert.deepEqual(calls, [
            ["mcp", "list", "--json"],
            ["mcp", "add", "caveman", "--", f.mcpCommand, ...f.mcpArgs],
          ]);
        }
      } finally {
        f.cleanup();
      }
    });
  }
});

test("failed Copilot remove keeps its ownership record", async () => {
  const f = fixture();
  const owner = writeOwnership(f);
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: registration(f) });
  f.env.COPILOT_REMOVE_EXIT = "9";
  try {
    const result = await uninstall(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /remove/i);
    assert.deepEqual(f.calls(), [["mcp", "get", "caveman", "--json"], ["mcp", "remove", "caveman"]]);
    assert.equal(existsSync(owner), true);
  } finally {
    f.cleanup();
  }
});

test("Copilot remove reports recovery if deleting its ownership record fails", async () => {
  const f = fixture();
  const owner = writeOwnership(f);
  f.env.COPILOT_GET_JSON = JSON.stringify({ caveman: registration(f) });
  f.env.COPILOT_REMOVE_REPLACE_OWNER = owner;
  try {
    const result = await uninstall(f);
    assert.notEqual(result.code, 0);
    assert.match(result.stderr, /registration was removed.*ownership record.*manually/i);
    assert.deepEqual(f.calls(), [["mcp", "get", "caveman", "--json"], ["mcp", "remove", "caveman"]]);
    assert.equal(existsSync(owner), true);
  } finally {
    f.cleanup();
  }
});
