import {
  aiderAdapter,
  aiderConfigDir,
  aiderConfigPath,
  kiloAdapter,
  kiloConfigDir,
  kiloConfigLocation,
  kiloConfigPath,
  openClawConfigPath,
  openClawStateDir,
  openclawAdapter,
  piAdapter,
  piAgentDir,
  piConfigPath,
  piNativeExtensionPath,
  qwenAdapter,
  qwenConfigPathFromEnv,
  qwenResolveHomeRoot,
  type KiloConfigLocation,
} from "./additional.js";
import { claudeAdapter, claudeConfigDir, claudeGlobalConfigPath, claudeNativeHookPath, claudeSettingsPath, validateClaudeConfigText } from "./claude.js";
import { codexAdapter, codexConfigPath, codexHomeDir, codexHooksPath, validateCodexConfigText } from "./codex.js";
import { geminiAdapter, geminiConfigDir, geminiEnvPath, geminiSettingsPath, validateGeminiConfigText } from "./gemini.js";
import { hermesAdapter, hermesConfigPath, hermesHome, hermesNativePluginPath, validateHermesConfigText } from "./hermes.js";
import { opencodeAdapter, opencodeConfigDir, opencodeConfigPath, opencodeNativePluginPath, validateOpencodeConfigText } from "./opencode.js";
import type { HarnessAdapter, HarnessId } from "./types.js";

export type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport, HarnessId } from "./types.js";
export type { KiloConfigLocation };
export {
  formatShellInvocation,
  hasTopLevelYamlKey,
  parseJsoncObject,
  readTopLevelYamlScalar,
  stripJsoncComments,
  validateYamlStructure,
} from "./shared.js";
export {
  aiderAdapter,
  aiderConfigDir,
  aiderConfigPath,
  claudeAdapter,
  claudeConfigDir,
  claudeGlobalConfigPath,
  claudeNativeHookPath,
  claudeSettingsPath,
  codexAdapter,
  codexConfigPath,
  codexHomeDir,
  codexHooksPath,
  geminiAdapter,
  geminiConfigDir,
  geminiEnvPath,
  geminiSettingsPath,
  hermesAdapter,
  hermesConfigPath,
  hermesHome,
  hermesNativePluginPath,
  kiloAdapter,
  kiloConfigDir,
  kiloConfigLocation,
  kiloConfigPath,
  openClawConfigPath,
  openClawStateDir,
  openclawAdapter,
  opencodeAdapter,
  opencodeConfigDir,
  opencodeConfigPath,
  opencodeNativePluginPath,
  piAdapter,
  piAgentDir,
  piConfigPath,
  piNativeExtensionPath,
  qwenAdapter,
  qwenConfigPathFromEnv,
  qwenResolveHomeRoot,
  validateClaudeConfigText,
  validateCodexConfigText,
  validateGeminiConfigText,
  validateHermesConfigText,
  validateOpencodeConfigText,
};

export const HARNESS_ADAPTERS: Readonly<Record<HarnessId, HarnessAdapter>> = Object.freeze({
  aider: aiderAdapter,
  claude: claudeAdapter,
  codex: codexAdapter,
  gemini: geminiAdapter,
  hermes: hermesAdapter,
  kilo: kiloAdapter,
  openclaw: openclawAdapter,
  opencode: opencodeAdapter,
  pi: piAdapter,
  qwen: qwenAdapter,
});

export function getHarnessAdapter(id: HarnessId): HarnessAdapter {
  return HARNESS_ADAPTERS[id];
}
