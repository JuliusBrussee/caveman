import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { extname, isAbsolute, join, normalize, resolve } from "node:path";
import { parseJsoncObject, validateYamlStructure } from "./shared.js";
import type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport, HarnessId } from "./types.js";

function expandHomeTilde(value: string): string {
  return value.replace(/^~(?=$|[\\/])/, homedir());
}

function buildDoctor(
  id: HarnessId,
  configDir: string,
  configPath: string,
  pluginPath: string,
  validate: (text: string) => HarnessConfigValidation,
): HarnessDoctorReport {
  const configExists = existsSync(configPath);
  const pluginExists = existsSync(pluginPath);
  let configValid = true;
  const errors: string[] = [];
  if (configExists) {
    try {
      const res = validate(readFileSync(configPath, "utf8"));
      configValid = res.ok;
      errors.push(...res.errors);
    } catch (error) {
      configValid = false;
      errors.push(error instanceof Error ? error.message : String(error));
    }
  }
  return { id, configDir, configPath, configExists, pluginPath, pluginExists, configValid, errors };
}

function validateJsonc(text: string): HarnessConfigValidation {
  const parsed = parseJsoncObject(text);
  if (!parsed.ok) return { ok: false, errors: [parsed.error ?? "invalid JSONC config"] };
  return { ok: true, errors: [] };
}

// --- Aider ---

export function aiderConfigDir(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.AIDER_CONF_DIR?.trim();
  return configured ? resolve(expandHomeTilde(configured)) : homedir();
}

export function aiderConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(aiderConfigDir(env), ".aider.conf.yml");
}

export const aiderAdapter: HarnessAdapter = {
  id: "aider",
  envOverrideVar: "AIDER_CONF_DIR",
  resolveConfigDir: (env = process.env) => aiderConfigDir(env),
  resolveConfigPath: (env = process.env) => aiderConfigPath(env),
  resolveNativePluginPath: (env = process.env) => join(aiderConfigDir(env), ".aider.caveman.md"),
  validateConfigText: validateYamlStructure,
  doctor(env = process.env) {
    return buildDoctor("aider", aiderConfigDir(env), aiderConfigPath(env), join(aiderConfigDir(env), ".aider.caveman.md"), validateYamlStructure);
  },
};

// --- Kilo ---

export type KiloConfigLocation = {
  path: string;
  jsonc: boolean;
  source: "KILO_CONFIG_DIR" | "KILO_CONFIG" | "XDG_CONFIG_HOME";
};

function kiloPathFromEnv(value: string, name: string): string {
  if (/[\0\r\n]/.test(value)) throw new Error(`${name} contains an invalid path character`);
  return normalize(isAbsolute(value) ? value : resolve(value));
}

function kiloConfigInDirectory(directory: string, source: KiloConfigLocation["source"]): KiloConfigLocation {
  const candidates = ["kilo.jsonc", "kilo.json", "opencode.jsonc", "opencode.json"];
  const selected = candidates.map((name) => join(directory, name)).find((path) => existsSync(path))
    ?? join(directory, "kilo.json");
  return { path: selected, jsonc: extname(selected).toLowerCase() === ".jsonc", source };
}

export function kiloConfigDir(env: NodeJS.ProcessEnv = process.env): string {
  const configuredDirectory = env.KILO_CONFIG_DIR;
  if (configuredDirectory) {
    if (/[\0\r\n]/.test(configuredDirectory)) throw new Error("KILO_CONFIG_DIR contains an invalid path character");
    if (configuredDirectory.trim()) {
      return kiloPathFromEnv(configuredDirectory, "KILO_CONFIG_DIR");
    }
  }
  const configuredRoot = env.XDG_CONFIG_HOME || join(homedir(), ".config");
  const cleanedRoot = configuredRoot.replace(/[\r\n]+/g, "");
  if (!cleanedRoot) throw new Error("Kilo config root resolves to an empty path");
  const root = normalize(isAbsolute(cleanedRoot) ? cleanedRoot : resolve(cleanedRoot));
  return join(root, "kilo");
}

export function kiloConfigLocation(env: NodeJS.ProcessEnv = process.env): KiloConfigLocation {
  const configuredDirectory = env.KILO_CONFIG_DIR;
  if (configuredDirectory) {
    if (/[\0\r\n]/.test(configuredDirectory)) throw new Error("KILO_CONFIG_DIR contains an invalid path character");
    if (configuredDirectory.trim()) {
      return kiloConfigInDirectory(kiloPathFromEnv(configuredDirectory, "KILO_CONFIG_DIR"), "KILO_CONFIG_DIR");
    }
  }
  const explicit = env.KILO_CONFIG;
  if (explicit) {
    if (/[\0\r\n]/.test(explicit)) throw new Error("KILO_CONFIG contains an invalid path character");
    if (explicit.trim()) {
      const path = kiloPathFromEnv(explicit, "KILO_CONFIG");
      return { path, jsonc: extname(path).toLowerCase() === ".jsonc", source: "KILO_CONFIG" };
    }
  }
  return kiloConfigInDirectory(kiloConfigDir(env), "XDG_CONFIG_HOME");
}

export function kiloConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  return kiloConfigLocation(env).path;
}

export const kiloAdapter: HarnessAdapter = {
  id: "kilo",
  envOverrideVar: "KILO_CONFIG_DIR",
  resolveConfigDir: (env = process.env) => kiloConfigDir(env),
  resolveConfigPath: (env = process.env) => kiloConfigPath(env),
  resolveNativePluginPath: (env = process.env) => join(kiloConfigDir(env), "plugins", "caveman-native.js"),
  validateConfigText: validateJsonc,
  doctor(env = process.env) {
    return buildDoctor("kilo", kiloConfigDir(env), kiloConfigPath(env), join(kiloConfigDir(env), "plugins", "caveman-native.js"), validateJsonc);
  },
};

// --- OpenClaw ---

export function openClawStateDir(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.OPENCLAW_STATE_DIR?.trim();
  return configured ? expandHomeTilde(configured) : join(homedir(), ".openclaw");
}

export function openClawConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.OPENCLAW_CONFIG_PATH?.trim();
  return configured ? expandHomeTilde(configured) : join(openClawStateDir(env), "openclaw.json");
}

export const openclawAdapter: HarnessAdapter = {
  id: "openclaw",
  envOverrideVar: "OPENCLAW_STATE_DIR",
  resolveConfigDir: (env = process.env) => openClawStateDir(env),
  resolveConfigPath: (env = process.env) => openClawConfigPath(env),
  resolveNativePluginPath: (env = process.env) => join(openClawStateDir(env), "plugins", "caveman-native.js"),
  validateConfigText: validateJsonc,
  doctor(env = process.env) {
    return buildDoctor("openclaw", openClawStateDir(env), openClawConfigPath(env), join(openClawStateDir(env), "plugins", "caveman-native.js"), validateJsonc);
  },
};

// --- Pi ---

export function piAgentDir(env: NodeJS.ProcessEnv = process.env): string {
  const configured = env.PI_CODING_AGENT_DIR?.trim();
  return configured ? resolve(expandHomeTilde(configured)) : join(homedir(), ".pi", "agent");
}

export function piConfigPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(piAgentDir(env), "settings.json");
}

export function piNativeExtensionPath(env: NodeJS.ProcessEnv = process.env): string {
  return join(piAgentDir(env), "extensions", "caveman-native.js");
}

export const piAdapter: HarnessAdapter = {
  id: "pi",
  envOverrideVar: "PI_CODING_AGENT_DIR",
  resolveConfigDir: (env = process.env) => piAgentDir(env),
  resolveConfigPath: (env = process.env) => piConfigPath(env),
  resolveNativePluginPath: (env = process.env) => piNativeExtensionPath(env),
  validateConfigText: validateJsonc,
  doctor(env = process.env) {
    return buildDoctor("pi", piAgentDir(env), piConfigPath(env), piNativeExtensionPath(env), validateJsonc);
  },
};

// --- Qwen ---

export function qwenResolveHomeRoot(value: string | undefined): string {
  const configured = value?.trim();
  const root = configured ? expandHomeTilde(configured) : join(homedir(), ".qwen");
  return isAbsolute(root) ? root : resolve(root);
}

export function qwenConfigPathFromEnv(env: NodeJS.ProcessEnv = process.env): string {
  return join(qwenResolveHomeRoot(env.QWEN_HOME), "settings.json");
}

export const qwenAdapter: HarnessAdapter = {
  id: "qwen",
  envOverrideVar: "QWEN_HOME",
  resolveConfigDir: (env = process.env) => qwenResolveHomeRoot(env.QWEN_HOME),
  resolveConfigPath: (env = process.env) => qwenConfigPathFromEnv(env),
  resolveNativePluginPath: (env = process.env) => join(qwenResolveHomeRoot(env.QWEN_HOME), "hooks", "caveman-native.js"),
  validateConfigText: validateJsonc,
  doctor(env = process.env) {
    const dir = qwenResolveHomeRoot(env.QWEN_HOME);
    return buildDoctor("qwen", dir, join(dir, "settings.json"), join(dir, "hooks", "caveman-native.js"), validateJsonc);
  },
};
