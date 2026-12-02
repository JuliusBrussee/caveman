# Caveman for GitHub Copilot

Everything this repository ships for Copilot, and how the pieces differ.
Copilot is a **direct host**: Caveman's native integrations never route,
compress, or meter Copilot model traffic. Only the explicit opt-in in
[Route one session through the proxy](#route-one-session-through-the-proxy)
sends a session through the local proxy.

## Install the plugin

Use the marketplace. It is the only install form the Copilot CLI has not
deprecated:

```bash
copilot plugin marketplace add JuliusBrussee/caveman
copilot plugin install caveman@caveman
```

The catalog is [`.github/plugin/marketplace.json`](.github/plugin/marketplace.json),
generated with the package and pointed at the committed `.copilot-plugin/`
directory.

A direct install reaches the same files and still works today, but the CLI warns
that this form is deprecated:

```bash
copilot plugin install JuliusBrussee/caveman:.copilot-plugin
```

Either way you get the three response skills (`caveman`, `ultracave`,
`megacave`) and three CLI agents (`caveman`, `ultracave`, `megacave`). Use
`/caveman` in a session, or select an agent through `/agent`.

Verified against Copilot CLI 1.0.118 with an isolated `COPILOT_HOME`:
`copilot plugin list --json` reports
`{"name":"caveman","marketplace":"caveman","version":"5.1.0","enabled":true}`,
the package loads with three skills and three agents, and
`copilot plugin uninstall caveman` removes it.

The package on its own is not the whole story: `copilot plugin marketplace add`
on a repository with no `.github/plugin/marketplace.json` falls back to the
Claude catalog at `.claude-plugin/marketplace.json`, whose one plugin sources the
repository root. That installs every skill in the repository instead of this
package, and no Copilot agent. The `.github/plugin/` catalog exists to prevent
that.

The package is generated and committed as `.copilot-plugin/`; its sources are in
[`.copilot/`](.copilot/README.md). Do not edit the package by hand.

## Pick the right integration

Four separate things, and they do not overlap:

| What you want | What to run | What it installs |
|---|---|---|
| Voice modes in the Copilot CLI | `copilot plugin marketplace add JuliusBrussee/caveman` then `copilot plugin install caveman@caveman` | Skills and CLI agents, from the plugin package |
| Voice modes plus a session hook in the Copilot CLI | `npx -y github:JuliusBrussee/caveman -- --only copilot` | Skills, CLI agents, and `$COPILOT_HOME/hooks/caveman.json`, so a new session starts in the configured mode |
| `/caveman` prompts in a repository's Copilot Chat | `npx -y github:JuliusBrussee/caveman -- --only copilot --with-init` | `.github/prompts/*.prompt.md` and `.github/copilot-instructions.md` in that repository |
| Every session through the proxy | `caveman tools provider install copilot --model <id>` | A BYOK provider entry, so the model shows in the picker |
| Caveman's own tools inside Copilot | `caveman tools mcp install copilot` | A Caveman MCP server registration in Copilot's user config |

The first three are alternatives for the *voice*; the last is unrelated and does
not change how Copilot talks to a model.

### Files in this repository

| Path | Role | Edit by hand? |
|---|---|---|
| `.copilot/plugin.json` | Agent Plugins 1.0 manifest source | Yes |
| `.copilot/marketplace.json` | Copilot marketplace catalog source | Yes |
| `.copilot/compile.mjs` | Builds the package and the catalog | Yes |
| `.copilot/README.md` | Records the source/package split | Yes |
| `.copilot-plugin/` | The installable package | **No** — generated |
| `.github/plugin/marketplace.json` | The catalog the CLI reads | **No** — generated |
| `skills/caveman-context/SKILL.md` | Teaches the agent to compress and retrieve through the MCP tools | Yes |
| `.copilot/skills/blocks/SKILL.md` | Copilot-only: use the repository blocks instead of retyping a script | Yes |
| `installer/lib/copilot-agents.js` | The CLI agents the installer writes to `$COPILOT_HOME/agents/` | Yes |
| `installer/install.js` | The `--only copilot` provider entry | Yes |
| `src/tools/caveman-init.js` | Generates the Copilot Chat prompt files | Yes |
| `packages/cli/src/index.ts` | `caveman run --copilot` and `caveman tools mcp install copilot` | Yes |

`copilot plugin install` and the `--only copilot` installer are independent
paths. Installing both gives you the skills twice; prefer one.

## Route every session through the proxy

Copilot CLI reads a user-level BYOK registry at
`$COPILOT_HOME/providers.json` (or the file named by `COPILOT_PROVIDERS_CONFIG`).
Registering the local proxy there puts it in front of a model for every session,
with no launcher:

```bash
caveman tools provider install copilot --model <model-id>
copilot --model caveman/<model-id>
```

The model then appears in the model picker as `caveman/<model-id>`.

What the command does, and does not do:

- It writes a provider entry of type `openai` with the proxy's `/compat/v1` base
  URL, plus one model. Re-running with another `--model` adds that model.
- It preserves sibling providers, their models, and any key it does not
  recognise in the file.
- It refreshes the base URL if the proxy listener moved.
- It refuses to replace a provider named `caveman` that it did not write.
- It writes **no credential**. Copilot stores entries in that file as plain text
  and does not expand environment variables, so a token there would be readable
  by anything that reads the file. The local proxy trusts a loopback caller
  unless the operator exported `CAVEMAN_AUTH_TOKEN`, and a token belongs in the
  environment.

Remove it with `caveman tools provider uninstall copilot`, which deletes only
the entry while it still looks like the one install wrote.

The proxy still has to be running in `compress` mode with `CAVEMAN_RECOVERY=mcp`
and a configured `providers.openai_compatible.base_url`; the registry only
decides where Copilot sends the request.

### Limits worth knowing

- **Auto model selection never routes to a locally registered provider.** The
  GitHub documentation lists models added for the picker among those Auto
  excludes. On a plan where Auto is the only choice, the proxy is bypassed —
  use [agent-side compression](#compress-in-the-agent) instead.
- **Copilot Fusion is not an extension point.** It routes between models it
  identifies; it does not accept an arbitrary provider or a custom plan.
- Only the CLI (and the other BYOK surfaces) read `providers.json`. VS Code
  configures BYOK through its own settings.

## Compress tool output before the model reads it

The installer registers a Copilot CLI `postToolUse` hook. It receives the exact
text a tool is about to hand to the model, compresses it, and returns a
replacement through `modifiedResult`. The original is stored in the local
recovery store, and the replacement ends with the handle so
`caveman_retrieve` can return the exact bytes.

This is the only Caveman path that works under **Auto model selection**, because
it runs in the host's tool pipeline before the text enters the context and never
depends on the model choosing to call a tool. It is also cache-safe: the
compressed form enters once and stays part of the stable prefix.

Behaviour, all fail-toward-the-original:

| Case | Result |
|---|---|
| Tool result under 2 KB | Untouched (`{}`) |
| Engine missing, failing, or slow | Untouched |
| Compressed form not smaller | Untouched |
| Malformed hook payload | Untouched, exit 0 |

Only shell and file-reading tools are matched (`bash`, `view`, `grep`, `glob`,
`shell`), since those are where bulk arrives. Raise or lower the size floor with
`CAVEMAN_COPILOT_HOOK_MIN_BYTES`.

## Compress in the agent

Two things work without a proxy, so they work under Auto model selection too.

**Keep bulk out of the context.** The `caveman-context` skill tells the agent to
run a command that may print a lot through the shrinker:

```bash
caveman tools shrink -- <command>
```

The original goes to the local recovery store, only a compact form enters the
context, and the exit code is preserved. Measured on a 121-line, 13.5 KB log in a
two-request session: provider input tokens went from 36,672 to 32,589, a saving
of 11% on the session and 4,087 tokens on every turn that would otherwise carry
the log.

**Compress text the agent already holds.** `caveman_compress` returns a smaller
form plus a `recovery_handle`. It does not refund tokens for a payload that
already entered the context, which is why the shrinker above is the better tool
when the agent controls the command.

`caveman_retrieve` returns the exact original for a handle, for answers that
depend on a value a compact form summarized away.

All three are MCP tools, so this needs `caveman tools mcp install copilot` and
nothing else.

## Route one session through the proxy (launcher)

Use this instead of the persistent provider when you want the routing to last
exactly one session. Optional and opt-in. This routes a single Copilot CLI session through the local
Caveman proxy to a user-owned OpenAI-compatible model, so that session's
requests can be transformed and recorded locally:

```bash
caveman run --copilot --proxy --model <model-id> [-- <copilot arguments>]
```

It fails closed unless the Copilot MCP registration matches Caveman's ownership
record, the installed MCP binary offers recovery, and the running proxy reports
`mode=compress` with `recovery_via_mcp=true` and a configured OpenAI-compatible
upstream. `CAVEMAN_AUTH_TOKEN`, when set, must be present in both the launcher's
and the proxy's environment, and is sent only in `x-cave-api-key`.

GitHub-hosted Copilot models, subscription sign-in, and Copilot Auto are not
routed this way. Plain `caveman run --copilot` is unchanged.

## Use the repository's blocks

Blocks are verified scripts a repository keeps under `.blocks/`. Copilot reaches
them two ways.

**Instructions.** `caveman-blocks init` creates `.blocks/` and writes a managed
section into `AGENTS.md`. Copilot reads `AGENTS.md`, and the nearest file in the
directory tree wins, so the rules and the block index arrive with no
Copilot-specific setup. Commit both files.

**The `blocks` skill** shipped by this plugin tells the agent to read
`.blocks/INDEX.md` and run a block instead of writing a Python heredoc. Blocks
live in the repository, so the skill only acts where `init` has run.

Verified in a real session: asked for the top-level keys of a JSON file, the agent
read `.blocks/`, ran `caveman-blocks run json-peek --path sample.json`, and
answered from that output.

`caveman-blocks` is not always on `PATH`. The skill falls back to
`$CAVEMAN_BLOCKS_BIN`, then `~/.caveman/bin/caveman-blocks`, then
`~/.local/share/caveman-blocks/bin/caveman-blocks`.

### The hint hook is not wired

Blocks documents a Copilot adapter — `postToolUse` returning `additionalContext`,
configured at `~/.copilot/hooks/blocks.json` — but its installer accepts
`--harness claude-code|codex|cursor|opencode` only. Driving
`caveman-blocks hook --harness generic` with a Copilot payload returned an empty
hint in every phase and payload shape tried, and `caveman-blocks stats` recorded
no session. This plugin therefore registers no block hook: the skill and
`AGENTS.md` are the paths that work today.

## Regenerate the plugin package

```bash
node .copilot/compile.mjs          # write .copilot-plugin/
node .copilot/compile.mjs --check  # fail if the committed package is stale
```

The compiler runs as part of `packages/cli/scripts/compile-registries.mjs`, and
`tests/verify_repo.py` fails on a stale or drifted package. Regenerate after
changing a shipped skill, the installer's agent list, or `plugin.json`.

## Reference

- [Creating a plugin for GitHub Copilot CLI](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/plugins-creating)
- [Installing plugins](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/plugins-finding-installing)
- [Plugin and marketplace reference](https://docs.github.com/en/copilot/reference/plugin-and-marketplace-reference)
