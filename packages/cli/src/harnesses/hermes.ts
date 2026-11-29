import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join, resolve } from "node:path";
import { validateYamlStructure } from "./shared.js";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport } from "./types.js";

export const HERMES_NATIVE_PLUGIN_DIR_NAME = "caveman_native";

// Hermes 0.21.5 hermes_constants.py: native Windows uses LOCALAPPDATA,
// overrides are stripped, then Path(expanduser(expandvars(value))).
// ponytail: no `~user` or Windows quote/escape forms; add if a user hits one.
export function hermesHome(
  env: NodeJS.ProcessEnv = process.env,
  platform: NodeJS.Platform = process.platform,
): string {
  const override = env.HERMES_HOME?.trim();
  if (override) {
    const lookup = (whole: string, name: string) => env[name] ?? whole;
    let expanded = override.replace(/\$(\w+)|\$\{([^{}$]*)\}/g, (whole, bare, braced) => lookup(whole, bare ?? braced));
    if (platform === "win32") expanded = expanded.replace(/%([^%]+)%/g, lookup);
    return resolve(expanded.replace(/^~(?=$|[\\/])/, homedir()));
  }
  if (platform === "win32") {
    return join(env.LOCALAPPDATA?.trim() || join(homedir(), "AppData", "Local"), "hermes");
  }
  return join(homedir(), ".hermes");
}

export function hermesConfigPath(
  env: NodeJS.ProcessEnv = process.env,
  platform: NodeJS.Platform = process.platform,
): string {
  return join(hermesHome(env, platform), "config.yaml");
}

export function hermesNativePluginPath(
  env: NodeJS.ProcessEnv = process.env,
  platform: NodeJS.Platform = process.platform,
): string {
  return join(hermesHome(env, platform), "plugins", HERMES_NATIVE_PLUGIN_DIR_NAME);
}

export function validateHermesConfigText(text: string): HarnessConfigValidation {
  return validateYamlStructure(text);
}

export const hermesAdapter: HarnessAdapter = {
  id: "hermes",
  envOverrideVar: "HERMES_HOME",
  resolveConfigDir: hermesHome,
  resolveConfigPath: hermesConfigPath,
  resolveNativePluginPath: hermesNativePluginPath,
  validateConfigText: validateHermesConfigText,
  doctor(env: NodeJS.ProcessEnv = process.env, platform: NodeJS.Platform = process.platform): HarnessDoctorReport {
    const configDir = hermesHome(env, platform);
    const configPath = hermesConfigPath(env, platform);
    const pluginPath = hermesNativePluginPath(env, platform);
    const configExists = existsSync(configPath);
    const pluginExists = existsSync(pluginPath);
    let configValid = true;
    const errors: string[] = [];
    if (configExists) {
      try {
        const validation = validateHermesConfigText(readFileSync(configPath, "utf8"));
        configValid = validation.ok;
        errors.push(...validation.errors);
      } catch (error) {
        configValid = false;
        errors.push(error instanceof Error ? error.message : String(error));
      }
    }
    return {
      id: "hermes",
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
