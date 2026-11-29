import { hermesAdapter, hermesConfigPath, hermesHome, hermesNativePluginPath, validateHermesConfigText } from "./hermes.js";
import { opencodeAdapter, opencodeConfigDir, opencodeConfigPath, opencodeNativePluginPath, validateOpencodeConfigText } from "./opencode.js";
import type { HarnessAdapter, HarnessId } from "./types.js";

export type { HarnessAdapter, HarnessConfigValidation, HarnessDoctorReport, HarnessId } from "./types.js";
export {
  formatShellInvocation,
  hasTopLevelYamlKey,
  parseJsoncObject,
  readTopLevelYamlScalar,
  stripJsoncComments,
  validateYamlStructure,
} from "./shared.js";
export {
  opencodeAdapter,
  opencodeConfigDir,
  opencodeConfigPath,
  opencodeNativePluginPath,
  validateOpencodeConfigText,
};
export {
  hermesAdapter,
  hermesConfigPath,
  hermesHome,
  hermesNativePluginPath,
  validateHermesConfigText,
};

export const HARNESS_ADAPTERS: Readonly<Record<HarnessId, HarnessAdapter>> = Object.freeze({
  opencode: opencodeAdapter,
  hermes: hermesAdapter,
});

export function getHarnessAdapter(id: HarnessId): HarnessAdapter {
  return HARNESS_ADAPTERS[id];
}
