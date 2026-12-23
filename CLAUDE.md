@AGENTS.md

## Claude Code specifics

- The repository root is the Claude Code plugin root (`.claude-plugin/`), so
  Caveman's own skills and hooks may be active in a session opened here. Write
  docs, commit messages, and PR text in plain prose; use the caveman voice only
  where the README rules in `AGENTS.md` call for it.
- The pnpm workspace spans more than `packages/*`: `browse`, `mcp`, `mem/js`,
  `shrink`, and `skills/caveman-learn` are members too, so `pnpm -r build`
  builds all of them.
