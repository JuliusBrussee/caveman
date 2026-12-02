---
name: blocks
description: >
  Use this repository's Blocks instead of retyping a script. Use when the
  repository has a .blocks/ directory and you are about to write a Python
  heredoc or one-liner to inspect JSON, logs, tests, or a file.
---

# Repository blocks

Blocks are verified scripts this repository keeps. Someone already wrote,
tested and stamped the script you are about to improvise. Check the shelf first.

## Before you write a script

1. Read `.blocks/INDEX.md`, or the `caveman-blocks` section of `AGENTS.md` when
   the index is inlined there. It lists one line per block with its parameters.
2. If a block fits, run it:

   ```bash
   caveman-blocks run <name> --<param> <value>
   ```

   The binary is not always on `PATH`. Try `caveman-blocks`; if the shell says
   not found, use `$CAVEMAN_BLOCKS_BIN`, then `~/.caveman/bin/caveman-blocks`,
   then `~/.local/share/caveman-blocks/bin/caveman-blocks`.

3. If one almost fits, add a parameter to it instead of forking it.
4. If nothing fits and the script is worth running twice, propose a new block.
   Do it with a block, not with a heredoc in a chat message.

## What a block gives you

- Its own example is re-run on every pull request, so a broken block drops out
  of the index instead of quietly misleading you.
- `run` confines paths to the repository, gates declared effects, and caps output
  at 2 KB, so you read the answer rather than the data.
- The output is one small JSON object with the fields the index documents.

## Ground rules

- If the repository has no `.blocks/`, stop here. Do not invent a block or run
  `caveman-blocks init` on someone's behalf; that writes a tracked `AGENTS.md`.
- Never rewrite or refuse the user's command. Suggest the block, then run what
  the user asked for.
- A block that fails its own example is not a block. Say so and fall back to the
  command you would have written.
