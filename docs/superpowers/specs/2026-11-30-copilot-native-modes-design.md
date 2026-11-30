# GitHub Copilot native mode entry points

## Intent

Make Caveman's two primary response modes, `caveman` and `ultracave`, easy to
select through GitHub Copilot's native customization surfaces. Users currently
install Caveman skills and receive the configured mode at Copilot CLI session
start, but the expected mode-switching entry points are not installed.

## Goals

- In VS Code, expose `/caveman` and `/ultracave` as native prompt files.
- In Copilot CLI, expose both modes as user-level custom agents selectable
  through the native `/agent` picker.
- Derive their instructions from `skills/caveman/SKILL.md` and
  `skills/ultracave/SKILL.md` to avoid a second rules source.
- Preserve foreign files; make install idempotent and uninstall ownership-safe.
- Document that the two Copilot products have different native invocation UX.

## Non-goals

- Do not claim `/caveman` or `/ultracave` are direct slash commands in Copilot
  CLI. Its supported native route is `/agent` followed by selecting an agent.
- Do not emulate mode changes with a `userPromptSubmitted` command hook:
  Copilot CLI drops command-hook prompt modifications for that event.
- Do not add every Caveman one-shot skill/command in this first increment.
- Do not alter the existing Copilot CLI `sessionStart` hook, default-mode
  resolution, or general `.github/copilot-instructions.md` behavior.

## Constraints

- Copilot supports project prompt files in VS Code but not in Copilot CLI.
- Copilot CLI supports user-level custom agents under
  `$COPILOT_HOME/agents/` (default `~/.copilot/agents/`), selectable through
  `/agent`.
- VS Code prompt files use `.prompt.md` in `.github/prompts/`; the file name
  becomes the slash-command name.
- The existing unified installer owns Copilot CLI hook payloads through
  `OWNED.installOwned`; the project initializer writes per-repository rules.
- Never overwrite files not owned by Caveman without an explicit force path.
- Keep code, command names, and mode rules verbatim; hooks must remain
  non-blocking.
- Do not add a repository-root `.copilot/` or `.copilot-plugin/` spec: the
  documented native paths are `.github/prompts/` and user-level
  `$COPILOT_HOME/agents/`; the repo has no existing Copilot plugin convention.

## Approaches

1. **VS Code prompt files only.** Smallest change and gives exact `/caveman`
   and `/ultracave` prompt entry points, but leaves CLI without a native mode
   selector.
2. **Copilot CLI custom agents only.** Provides persistent, selectable mode
   profiles in CLI, but does not add VS Code slash prompt entries.
3. **Separate native mechanisms per product — selected.** Install project
   prompt files for VS Code and owned user-level custom agents for Copilot
   CLI. This matches the explicit request for both products without inventing
   a shared command interface that Copilot does not provide.

## Design

Extend the project initializer to create
`.github/prompts/caveman.prompt.md` and
`.github/prompts/ultracave.prompt.md` from the corresponding skill source.
Honor existing initializer semantics: skip an existing file by default and
replace it only with the explicit force option.

Extend the Copilot CLI installer to create
`$COPILOT_HOME/agents/caveman.agent.md` and
`$COPILOT_HOME/agents/ultracave.agent.md`. Each agent has native metadata and
the matching skill body, with `name` and `description` metadata. Install these
only when the Copilot CLI is present or `COPILOT_HOME` is explicitly set, so a
VS Code-only install does not create CLI profiles. `--no-hooks` suppresses
hooks only; it does not suppress custom agents. Record agent files through the
existing ownership journal; reruns must be stable, and uninstall must preserve
modified or foreign files.

Leave the existing all-skills installation and `sessionStart` hook in place.
Update installation documentation with separate VS Code and CLI instructions,
including the CLI `/agent` selection step and its limitation versus direct
slash commands.

VS Code prompt files use native optional `description` frontmatter. The CLI
agent files use native `name` and `description` frontmatter. Both bodies are
derived from the skill Markdown after removing its skill-only frontmatter.
Copilot CLI agent files can be generated at install time from the packaged
skills. `caveman-init.js` also works as a standalone downloaded script, so its
prompt bodies must be embedded at compile time from the canonical skills;
extend `skills/compile.mjs` and its helper in `skills/activation-rule.mjs` to
generate those constants, then regenerate with
`node packages/cli/scripts/compile-registries.mjs`. Do not add a second
hand-maintained rules copy.

## Validation

- Add focused initializer coverage for generated prompt files, idempotency,
  force behavior, and preservation of pre-existing files.
- Add Copilot installer coverage for the two agents, reruns, conflicts,
  `--no-hooks`, and uninstall ownership.
- Run the touched test suites and `python3 tests/verify_repo.py`.

## Later work

Audit the remaining one-shot Caveman skills against Copilot's native skill,
prompt-file, custom-agent, and hook capabilities. Keep them out of this
increment so the first change stays focused on the two named mode commands.
