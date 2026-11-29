export type HarnessId = "opencode" | "hermes";

export interface HarnessConfigValidation {
  ok: boolean;
  errors: string[];
}

export interface HarnessDoctorReport {
  id: HarnessId;
  configDir: string;
  configPath: string;
  configExists: boolean;
  pluginPath: string;
  pluginExists: boolean;
  configValid: boolean;
  errors: string[];
}

// Single-source contract for agent harness config resolution, config validation,
// and doctor diagnostics. Both setup/enable flows and `caveman doctor` derive
// their paths and verdicts from the same adapter methods so they cannot drift.
export interface HarnessAdapter {
  readonly id: HarnessId;
  readonly envOverrideVar: string;
  resolveConfigDir(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  resolveConfigPath(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  resolveNativePluginPath(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  validateConfigText(text: string): HarnessConfigValidation;
  doctor(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): HarnessDoctorReport;
}
