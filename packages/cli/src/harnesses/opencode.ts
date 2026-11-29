import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { parseJsoncObject } from "./shared.js";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport } from "./types.js";

// OpenCode reads OPENCODE_CONFIG_DIR when set to a non-whitespace value
// (preserving trailing spaces in directory names per #1485), else
// $XDG_CONFIG_HOME/opencode, else ~/.config/opencode on every platform.
export function opencodeConfigDir(
  env: NodeJS.ProcessEnv = process.env,
  _platform: NodeJS.Platform = process.platform,
): string {
  const selected = env.OPENCODE_CONFIG_DIR ?? "";
  if (selected.trim()) return resolve(selected);
  return join(env.XDG_CONFIG_HOME || join(homedir(), ".config"), "opencode");
}

// OpenCode prefers opencode.jsonc over opencode.json when both exist.
export function opencodeConfigPath(
  env: NodeJS.ProcessEnv = process.env,
  platform: NodeJS.Platform = process.platform,
): string {
  const dir = opencodeConfigDir(env, platform);
  const jsonc = join(dir, "opencode.jsonc");
  return existsSync(jsonc) ? jsonc : join(dir, "opencode.json");
}

export function opencodeNativePluginPath(
  env: NodeJS.ProcessEnv = process.env,
  platform: NodeJS.Platform = process.platform,
): string {
  return join(opencodeConfigDir(env, platform), "plugins", "caveman-native.js");
}

export function validateOpencodeConfigText(text: string): HarnessConfigValidation {
  const parsed = parseJsoncObject(text);
  if (!parsed.ok) {
    return { ok: false, errors: [parsed.error ?? "invalid JSONC config"] };
  }
  const value = parsed.value ?? {};
  const errors: string[] = [];
  if (value.mcp !== undefined && (typeof value.mcp !== "object" || value.mcp === null || Array.isArray(value.mcp))) {
    errors.push("opencode config field 'mcp' must be an object");
  }
  if (value.provider !== undefined && (typeof value.provider !== "object" || value.provider === null || Array.isArray(value.provider))) {
    errors.push("opencode config field 'provider' must be an object");
  }
  return { ok: errors.length === 0, errors };
}

export const opencodeAdapter: HarnessAdapter = {
  id: "opencode",
  envOverrideVar: "OPENCODE_CONFIG_DIR",
  resolveConfigDir: opencodeConfigDir,
  resolveConfigPath: opencodeConfigPath,
  resolveNativePluginPath: opencodeNativePluginPath,
  validateConfigText: validateOpencodeConfigText,
  doctor(env: NodeJS.ProcessEnv = process.env, platform: NodeJS.Platform = process.platform): HarnessDoctorReport {
    const configDir = opencodeConfigDir(env, platform);
    const configPath = opencodeConfigPath(env, platform);
    const pluginPath = opencodeNativePluginPath(env, platform);
    const configExists = existsSync(configPath);
    const pluginExists = existsSync(pluginPath);
    let configValid = true;
    const errors: string[] = [];
    if (configExists) {
      try {
        const validation = validateOpencodeConfigText(readFileSync(configPath, "utf8"));
        configValid = validation.ok;
        errors.push(...validation.errors);
      } catch (error) {
        configValid = false;
        errors.push(error instanceof Error ? error.message : String(error));
      }
    }
    return {
      id: "opencode",
      configDir,
      configPath,
      configExists,
      pluginPath,
      pluginExists,
      configValid,
      errors,
    };
  },
};
