import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { parseJsoncObject } from "./shared.js";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport } from "./types.js";

export function claudeConfigDir(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.CLAUDE_CONFIG_DIR?.trim();
  return configured ? resolve(env.CLAUDE_CONFIG_DIR!) : join(homedir(), ".claude");
}

export function claudeGlobalConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  // Claude keeps its default global/MCP config beside ~/.claude, but moves
  // that file inside a nonempty CLAUDE_CONFIG_DIR override.
  return env.CLAUDE_CONFIG_DIR?.trim() ? join(claudeConfigDir(env), ".claude.json") : join(homedir(), ".claude.json");
}

export function claudeSettingsPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(claudeConfigDir(env), "settings.json");
}

export function claudeNativeHookPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(claudeConfigDir(env), "hooks", "caveman-activate.js");
}

export function validateClaudeConfigText(text: string): HarnessConfigValidation {
  const parsed = parseJsoncObject(text);
  if (!parsed.ok) return { ok: false, errors: [parsed.error ?? "invalid JSON settings"] };
  return { ok: true, errors: [] };
}

export const claudeAdapter: HarnessAdapter = {
  id: "claude",
  envOverrideVar: "CLAUDE_CONFIG_DIR",
  resolveConfigDir: (env = process.env) => claudeConfigDir(env),
  resolveConfigPath: (env = process.env) => claudeSettingsPath(env),
  resolveNativePluginPath: (env = process.env) => claudeNativeHookPath(env),
  validateConfigText: validateClaudeConfigText,
  doctor(env: NodeJS.ProcessEnv = process.env): HarnessDoctorReport {
    const configDir = claudeConfigDir(env);
    const configPath = claudeSettingsPath(env);
    const pluginPath = claudeNativeHookPath(env);
    const configExists = existsSync(configPath);
    const pluginExists = existsSync(pluginPath);
    let configValid = true;
    const errors: string[] = [];
    if (configExists) {
      try {
        const res = validateClaudeConfigText(readFileSync(configPath, "utf8"));
        configValid = res.ok;
        errors.push(...res.errors);
      } catch (error) {
        configValid = false;
        errors.push(error instanceof Error ? error.message : String(error));
      }
    }
    return { id: "claude", configDir, configPath, configExists, pluginPath, pluginExists, configValid, errors };
  },
};
