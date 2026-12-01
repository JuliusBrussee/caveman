# Copilot Native Host Support

## Intent

Make GitHub Copilot CLI a supported Caveman host from the terminal while keeping Copilot traffic outside Caveman's provider proxy.

## Goals and constraints

- Show Copilot in terminal help and support `caveman copilot` as a direct launcher; keep `caveman run --copilot` working.
- Support `caveman tools mcp install|uninstall copilot` through Copilot's user config at `$COPILOT_HOME/mcp-config.json` or `~/.copilot/mcp-config.json`. Preserve unrelated config and make repeated install/uninstall safe; fail without overwriting malformed config or an unowned server entry.
- Support `caveman doctor copilot [--fix]` for Copilot's native Caveman hook, agents, and MCP setup. `--fix` repairs all three.
- Do not add Copilot to routed provider profiles, inject proxy settings, mark its MCP as compression recovery, or claim Copilot traffic appears in Caveman routing, usage, or stats.

## Approaches

1. **Separate native host support (chosen).** Add Copilot-specific terminal dispatch, MCP config handling, and doctor checks. This covers the requested commands without changing provider routing.
2. **Add a routed provider profile.** Rejected: the project has no verified Copilot provider route, and this would imply unsupported compression and accounting.
3. **Keep only `run --copilot`.** Rejected: it leaves help, MCP installation, and doctor unsupported.

## Design

The `copilot` shortcut invokes the installed Copilot CLI directly, forwarding arguments, environment, streams, and exit status without proxy injection. MCP install writes a local stdio server entry (`type`, `command`, `args`) into Copilot's user config and removes only Caveman-owned data. Doctor reports native host wiring and `--fix` repairs it by reusing the existing owned installer logic, without describing it as proxy routing. The CLI package includes the hook and skills assets that repair needs. Existing Copilot prompts remain on their current install paths.

## Validation

Add focused coverage for help and direct launch, MCP config preservation/idempotency/uninstall, and doctor status/repair. Run the focused CLI tests and repository verification.

## Reference

[Adding MCP servers for GitHub Copilot CLI](https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-mcp-servers)
