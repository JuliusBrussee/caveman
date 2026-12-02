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
| `installer/lib/copilot-agents.js` | The CLI agents the installer writes to `$COPILOT_HOME/agents/` | Yes |
| `installer/install.js` | The `--only copilot` provider entry | Yes |
| `src/tools/caveman-init.js` | Generates the Copilot Chat prompt files | Yes |
| `packages/cli/src/index.ts` | `caveman run --copilot` and `caveman tools mcp install copilot` | Yes |

`copilot plugin install` and the `--only copilot` installer are independent
paths. Installing both gives you the skills twice; prefer one.

## Route one session through the proxy

Optional and opt-in. This routes a single Copilot CLI session through the local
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
