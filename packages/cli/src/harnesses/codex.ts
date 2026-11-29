import { existsSync, readFileSync, realpathSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport } from "./types.js";

export function codexHomeDir(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.CODEX_HOME;
  if (!configured) return join(homedir(), ".codex");
  // Match Codex's own home resolver: a nonempty override may be relative, but
  // must already be a directory and is canonicalized before use. Never fall
  // back to another account's default home when the override is invalid.
  let metadata: ReturnType<typeof statSync>;
  try {
    metadata = statSync(configured);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") {
      throw new Error(`CODEX_HOME points to ${JSON.stringify(configured)}, but that path does not exist`);
    }
    throw new Error(`failed to read CODEX_HOME ${JSON.stringify(configured)}: ${(error as Error).message}`);
  }
  if (!metadata.isDirectory()) {
    throw new Error(`CODEX_HOME points to ${JSON.stringify(configured)}, but that path is not a directory`);
  }
  try {
    return realpathSync(configured);
  } catch (error) {
    throw new Error(`failed to canonicalize CODEX_HOME ${JSON.stringify(configured)}: ${(error as Error).message}`);
  }
}

export function codexConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(codexHomeDir(env), "config.toml");
}

export function codexHooksPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(codexHomeDir(env), "hooks.json");
}

// Lightweight structural check for Codex config.toml without external deps.
// Tracks multiline array brackets (e.g. `args = [\n  "mcp",\n]`).
export function validateCodexConfigText(text: string): HarnessConfigValidation {
  const errors: string[] = [];
  const lines = text.split(/\r?\n/);
  let arrayDepth = 0;
  for (let idx = 0; idx < lines.length; idx++) {
    const trimmed = lines[idx]!.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    if (arrayDepth > 0) {
      arrayDepth += countBracketDelta(trimmed);
      if (arrayDepth < 0) {
        errors.push(`line ${idx + 1}: unexpected closing ']' in TOML array`);
        arrayDepth = 0;
      }
      continue;
    }
    if (trimmed.startsWith("[")) {
      const noComment = trimmed.replace(/\s+#.*$/, "");
      const validHeader = (noComment.startsWith("[[") && noComment.endsWith("]]"))
        || (!noComment.startsWith("[[") && noComment.endsWith("]"));
      if (!validHeader) {
        errors.push(`line ${idx + 1}: unclosed TOML table header`);
      }
      continue;
    }
    const eq = trimmed.indexOf("=");
    if (eq < 0) {
      errors.push(`line ${idx + 1}: expected key = value or [table] in TOML`);
      continue;
    }
    arrayDepth += countBracketDelta(trimmed.slice(eq + 1));
    if (arrayDepth < 0) {
      errors.push(`line ${idx + 1}: unexpected closing ']' in TOML value`);
      arrayDepth = 0;
    }
  }
  if (arrayDepth > 0) errors.push("unclosed '[' in TOML array");
  return { ok: errors.length === 0, errors };
}

function countBracketDelta(line: string): number {
  let delta = 0;
  let quote: string | null = null;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i]!;
    if (quote) {
      if (ch === "\\" && quote === '"') i++;
      else if (ch === quote) quote = null;
      continue;
    }
    if (ch === "#") break;
    if (ch === '"' || ch === "'") {
      quote = ch;
      continue;
    }
    if (ch === "[") delta++;
    else if (ch === "]") delta--;
  }
  return delta;
}

export const codexAdapter: HarnessAdapter = {
  id: "codex",
  envOverrideVar: "CODEX_HOME",
  strictEnvOverride: true,
  resolveConfigDir: (env = process.env) => codexHomeDir(env),
  resolveConfigPath: (env = process.env) => codexConfigPath(env),
  resolveNativePluginPath: (env = process.env) => codexHooksPath(env),
  validateConfigText: validateCodexConfigText,
  doctor(env: NodeJS.ProcessEnv = process.env): HarnessDoctorReport {
    const configDir = codexHomeDir(env);
    const configPath = codexConfigPath(env);
    const pluginPath = codexHooksPath(env);
    const configExists = existsSync(configPath);
    const pluginExists = existsSync(pluginPath);
    let configValid = true;
    const errors: string[] = [];
    if (configExists) {
      try {
        const res = validateCodexConfigText(readFileSync(configPath, "utf8"));
        configValid = res.ok;
        errors.push(...res.errors);
      } catch (error) {
        configValid = false;
        errors.push(error instanceof Error ? error.message : String(error));
      }
    }
    return { id: "codex", configDir, configPath, configExists, pluginPath, pluginExists, configValid, errors };
  },
};
