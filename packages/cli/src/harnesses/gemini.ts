import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { parseJsoncObject } from "./shared.js";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport } from "./types.js";

export function geminiConfigDir(env: NodeJS.ProcessEnv = process.env): string {
  // GEMINI_CLI_HOME replaces the home directory, not the .gemini directory.
  const base = env.GEMINI_CLI_HOME?.trim() ? env.GEMINI_CLI_HOME! : homedir();
  return resolve(base, ".gemini");
}

export function geminiSettingsPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(geminiConfigDir(env), "settings.json");
}

export function geminiEnvPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(geminiConfigDir(env), ".env");
}

export function validateGeminiConfigText(text: string): HarnessConfigValidation {
  const parsed = parseJsoncObject(text);
  if (!parsed.ok) return { ok: false, errors: [parsed.error ?? "invalid JSON settings"] };
  return { ok: true, errors: [] };
}

export const geminiAdapter: HarnessAdapter = {
  id: "gemini",
  envOverrideVar: "GEMINI_CLI_HOME",
  resolveConfigDir: (env = process.env) => geminiConfigDir(env),
  resolveConfigPath: (env = process.env) => geminiSettingsPath(env),
  resolveNativePluginPath: (env = process.env) => geminiEnvPath(env),
  validateConfigText: validateGeminiConfigText,
  doctor(env: NodeJS.ProcessEnv = process.env): HarnessDoctorReport {
    const configDir = geminiConfigDir(env);
    const configPath = geminiSettingsPath(env);
    const pluginPath = geminiEnvPath(env);
    const configExists = existsSync(configPath);
    const pluginExists = existsSync(pluginPath);
    let configValid = true;
    const errors: string[] = [];
    if (configExists) {
      try {
        const res = validateGeminiConfigText(readFileSync(configPath, "utf8"));
        configValid = res.ok;
        errors.push(...res.errors);
      } catch (error) {
        configValid = false;
        errors.push(error instanceof Error ? error.message : String(error));
      }
    }
    return { id: "gemini", configDir, configPath, configExists, pluginPath, pluginExists, configValid, errors };
  },
};
