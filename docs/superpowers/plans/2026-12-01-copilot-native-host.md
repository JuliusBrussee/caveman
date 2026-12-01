# Copilot Native Host Support Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make Copilot a supported direct Caveman host with MCP installation, full doctor repair, and visible terminal dispatch.

**Architecture:** Keep Copilot separate from `AgentProfile` so it never enters provider routing. Reuse the installer-owned hook and agent logic, bundle its runtime assets with the CLI, and add Copilot-specific MCP config handling under `$COPILOT_HOME`.

**Tech Stack:** Node.js 22+, TypeScript, CommonJS installer helpers, esbuild, built-in `node:test`.

**Spec:** `docs/superpowers/specs/2026-12-01-copilot-native-host-design.md`

## Global Constraints

- Keep Copilot out of routed provider profiles and do not inject proxy settings.
- Copilot MCP registration must not mark compression recovery or imply proxy traffic.
- Use `$COPILOT_HOME/mcp-config.json`, defaulting to `~/.copilot/mcp-config.json`.
- Preserve unrelated MCP config; do not overwrite malformed config or an unowned `caveman` entry.
- `doctor copilot --fix` repairs the native hook, agents, and MCP setup.
- Keep runtime dependencies at zero.

## Review Focus

- Missing `COPILOT_HOME`: default to the user's `~/.copilot` for MCP, hook, and agent files.
- Malformed `mcp-config.json`: fail clearly and leave the original bytes unchanged.
- Existing unrelated MCP servers: preserve them and make repeated installation idempotent.
- An unowned `mcpServers.caveman`: refuse to overwrite or remove it.
- Copilot must stay direct: forwarded args, environment, streams, exit status, and no new routing or recovery claim.

---

### Task 1: Share and package Copilot host assets

**Files:**
- Create: `installer/lib/copilot-host.js`
- Modify: `installer/install.js`
- Modify: `installer/lib/copilot-agents.js`
- Modify: `installer/lib/host-hooks.js`
- Create: `packages/cli/scripts/bundle-copilot-host.mjs`
- Modify: `packages/cli/package.json`
- Test: `tests/installer/copilot-cli.test.mjs`

**Interfaces:**
- Produces `installCopilotHost({ root, repoRoot, force, note })`, `uninstallCopilotHost({ root, dryRun, note, warn })`, and `copilotHostStatus({ root })`.
- The package build copies the required hook files and `caveman`, `ultracave`, and `megacave` skills into `packages/cli/dist/copilot-host-assets`; the shared installer helper uses that directory as `repoRoot`.

- [ ] **Step 1: Add failing installer tests** for the shared Copilot install path, ownership-aware repair, uninstall, and unchanged generated agent/hook contents.
- [ ] **Step 2: Run the focused installer test** with `node --test tests/installer/copilot-cli.test.mjs`; confirm the new cases fail.
- [ ] **Step 3: Extract the Copilot hook and agent operations** into `installer/lib/copilot-host.js`, and make `installer/install.js` call the shared functions.
- [ ] **Step 4: Add the CLI asset bundle step** and run it from `packages/cli/package.json` build and test scripts.
- [ ] **Step 5: Run `node --test tests/installer/copilot-cli.test.mjs` and `pnpm --filter @caveman-ai/cli build`; confirm installer tests pass and bundled assets exist.**
- [ ] **Step 6: Commit** with a signed-off message for the shared installer and bundle changes.

### Task 2: Add Copilot MCP and doctor support

**Files:**
- Create: `packages/cli/src/modules/copilot-host.ts`
- Modify: `packages/cli/src/index.ts`
- Modify: `packages/cli/package.json`
- Create: `packages/cli/tests/copilot-host.runtime.mjs`

**Interfaces:**
- `copilotMcpConfigPath(): string` resolves `$COPILOT_HOME/mcp-config.json`, otherwise `~/.copilot/mcp-config.json`.
- `installCopilotMcp(serverName: string, mcp: { command: string; args: string[] }): boolean` and `uninstallCopilotMcp(serverName: string): boolean` edit only Caveman-owned entries.
- `copilotDoctor(fix: boolean): Promise<Record<string, unknown>>` reports Copilot availability and native hook, agent, and MCP health; with `fix`, it repairs all three using Task 1's shared helper and MCP functions.

- [ ] **Step 1: Add failing runtime tests** for each supported MCP server name, custom/default `COPILOT_HOME`, preserving unrelated servers, idempotent install, safe uninstall, malformed JSON, unowned-name collision, and `doctor --fix` repairing hook, agents, and MCP without routing.
- [ ] **Step 2: Run `node --test --test-force-exit packages/cli/tests/copilot-host.runtime.mjs`; confirm the new cases fail.**
- [ ] **Step 3: Implement Copilot MCP config editing** with the documented local server shape (`type: "local"`, `command`, `args`, `env`, `tools`) and separate ownership state that is never read as proxy recovery.
- [ ] **Step 4: Add `doctor copilot [--fix]`** as a separate native-host path; do not add `copilot` to `NativeAgent` or `AgentProfile`.
- [ ] **Step 5: Make `mcp install|uninstall copilot` and no-target autodetection use the Copilot adapter**; suppress the streaming-compression success line for Copilot.
- [ ] **Step 6: Run `pnpm --filter @caveman-ai/cli run test:fast`; confirm all CLI runtime tests pass.**
- [ ] **Step 7: Commit** with a signed-off message for Copilot MCP and doctor support.

### Task 3: Expose the direct Copilot launcher

**Files:**
- Modify: `packages/cli/src/index.ts`
- Modify: `packages/cli/tests/copilot-launch.runtime.mjs`
- Modify: `packages/cli/tests/porcelain.runtime.mjs`
- Modify: `README.md`

**Interfaces:**
- `caveman copilot [args...]` and `caveman run --copilot [args...]` both call the existing `runCopilot(args)` direct launcher.
- The displayed agent count includes Copilot without adding it to `AGENTS`; help reports one more hidden agent, changing `+2 more` to `+3 more`.

- [ ] **Step 1: Add failing tests** for `caveman copilot` argument, environment, stream, and exit-status forwarding, plus help's `+3 more` count.
- [ ] **Step 2: Run `node --test --test-force-exit packages/cli/tests/copilot-launch.runtime.mjs packages/cli/tests/porcelain.runtime.mjs`; confirm the new cases fail.**
- [ ] **Step 3: Route the top-level `copilot` shortcut directly to `runCopilot`** and update help rendering without changing `AGENTS`.
- [ ] **Step 4: Update the README** to distinguish the direct Copilot launcher from routed agent shortcuts.
- [ ] **Step 5: Run the focused tests, `pnpm --filter @caveman-ai/cli run test:fast`, and `python3 tests/verify_repo.py`.**
- [ ] **Step 6: Commit** with a signed-off message for the direct shortcut and help.

## Self-review

- Spec coverage: Task 1 packages and reuses native installer assets; Task 2 implements MCP install/uninstall and full doctor repair without routing; Task 3 adds direct dispatch and accurate help/docs.
- Step scan: each implementation task has failing tests before code and a targeted pass check afterward.
- Type consistency: `installCopilotMcp` and `uninstallCopilotMcp` take the MCP server name; `copilotDoctor` takes the `--fix` state and returns JSON-compatible status.
- Review Focus: each listed failure mode has a runtime test in Task 2 or Task 3.
- Proportion: three tasks follow the shared-asset dependency and keep direct launcher UI separate from native repair.
