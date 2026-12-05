# `.copilot/` — plugin sources

This directory holds the **sources** for the Copilot CLI plugin. It is build
input, not configuration: nothing under `~/.copilot` or `$COPILOT_HOME` is read
from here, and Copilot never loads a file from this directory at runtime.

| Path | Role |
|---|---|
| `plugin.json` | The Agent Plugins 1.0 manifest source. Hand-edited; carries every field except `version`. |
| `marketplace.json` | The Copilot marketplace catalog source. Also hand-edited, also without `version`. |
| `skills/<id>/` | Skills this plugin ships to Copilot only, such as `blocks`. Authored here, not in `skills/`, because no other host receives them. |
| `compile.mjs` | The compiler. Reads the canonical skills, `.copilot/skills/`, and the installer's agent list, then writes `../.copilot-plugin/` and `../.github/plugin/marketplace.json`. |

## Why the source and the package are separate

The same split the other surfaces use, for the same reason:

| Surface | Source | Committed package |
|---|---|---|
| Claude | `skills/`, `src/hooks/` | `.claude-plugin/` |
| Codex | `skills/` | `.codex-plugin/` |
| Cursor | `skills/`, `hooks/` | `.cursor-plugin/` |
| Copilot | `.copilot/`, `skills/`, `installer/lib/copilot-agents.js` | `.copilot-plugin/` |

Copilot needs its own directory rather than a re-used `.claude-plugin/`,
because the plugin package format differs: Agent Plugins 1.0 fixes the
component locations (`skills/`, `com.github.copilot/agents/`) and does not
accept path fields such as `"skills": "./skills/"` in the manifest. Re-using the
Claude manifest would publish a package whose skill path Copilot reports and
ignores.

## What the compiler guarantees

`node .copilot/compile.mjs` writes the package; `--check` reports any missing,
stale, or extra file and exits non-zero. The compiler:

- refuses a manifest with a key the Agent Plugins schema does not allow, so a
  legacy-shaped field cannot slip in;
- injects `version` from the root `package.json`, so the package cannot claim a
  release the repository is not on;
- copies the `output`-suite skills byte-for-byte from `skills/<id>/`;
- takes the agent list from `installer/lib/copilot-agents.js`, so the plugin and
  the installer cannot advertise different modes;
- rejects a skill with no frontmatter or an empty body.

Run it after changing a shipped skill, the installer's agent list, or
`plugin.json`. `packages/cli/scripts/compile-registries.mjs` runs it as part of
the normal CLI build, and `tests/verify_repo.py` fails on a stale package.

The installable output and its install command are documented in
[`../COPILOT.md`](../COPILOT.md).
