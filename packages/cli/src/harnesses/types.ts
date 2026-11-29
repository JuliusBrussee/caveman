export type HarnessId =
  | "aider"
  | "claude"
  | "codex"
  | "gemini"
  | "hermes"
  | "kilo"
  | "openclaw"
  | "opencode"
  | "pi"
  | "qwen";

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
  // When true, an invalid or non-existent envOverrideVar must throw instead of
  // silently falling back to the default home directory (e.g. Codex CODEX_HOME).
  readonly strictEnvOverride?: boolean;
  resolveConfigDir(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  resolveConfigPath(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  resolveNativePluginPath(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): string;
  validateConfigText(text: string): HarnessConfigValidation;
  doctor(env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): HarnessDoctorReport;
}
