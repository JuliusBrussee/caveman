# Caveman Engine

Local, recoverable context compression for AI agents.

Agents keep sending conversation history and tool results back to model. Large
logs, JSON, tables, code listings, diffs, and terminal output can be reread many
times during one task. Caveman Engine detects those shapes and uses a matching
compressor before next model call.

Compression changes what model sees, so Engine stores original bytes locally
before emitting lossy result. Agent can retrieve exact original later. If input
cannot be parsed, recovery storage is unavailable, or result is not smaller in
tokens, Engine returns original unchanged and claims nothing.

Engine runs locally without Caveman account. Token reductions are local
`o200k_base` estimates labeled `inferred`; they are not provider bills or verified
savings.

## Use it with existing agent

End users install thin CLI, then launch supported agent through local runtime:

```bash
npm i -g @caveman-ai/cli
caveman claude
```

Claude Code, Codex, Gemini, Aider, Hermes, OpenClaw, and opencode have registered
profiles. Exact behavior depends on agent protocol and available recovery path.
When safe compression path is unavailable, run narrows transforms or launches
direct with explicit warning.

## How it works

```text
agent context
    ↓
detect content type
    ↓
matching compressor
    ↓
store original locally before lossy replacement
    ↓
smaller context + recovery handle
```

`Compress`, `Retrieve`, `Detect`, and `Stats` form stable core API used by proxy,
CLI, SDKs, MCP server, and WASM build. Default registry has 16 compressors:
JSON, logs, test reports, code, diffs, search results, text, HTML, tables, config,
tool schemas, tool-schema annotations, TOON, accessibility trees, repetition, and
terminal output.

`record` mode never transforms, and unknown modes fail closed to `record`.
Unknown graders return `passed: false`.

## Engine CLI

```text
caveman-engine compress < input
caveman-engine detect < input
caveman-engine simulate [--type <content-type>] [--query <text>] < input
caveman-engine retrieve <handle>
caveman-engine stats
caveman-engine registry
caveman-engine toon encode|decode
caveman-engine pixel render|simulate
caveman-engine evals run [--fixtures DIR]
```

Commands reading stdin enforce a 64 MiB input limit and fail with
`cave_input_too_large` above it. Caller-supplied eval fixtures are confined to
`DIR`; traversal and escaping symlinks fail closed.

`simulate` previews what `compress` would do as `Engine.SimResult` JSON
(`content_type`, `compressor`, `safety_class`, token counts, `ratio`, `lossy`,
`requires_ccr`, `recoverable`, `basis: "inferred"`). It uses an engine with no
CCR store and writes nothing, so a lossy transform that would need recovery is
reported with `recoverable: false` instead of a recovery handle.

Persistent CCR storage retains at most 512 MiB of payloads by default. Set
`CAVEMAN_CCR_MAX_BYTES` to a positive byte count before startup to choose a
different cap. At cap, a refused write first frees room by consolidating
duplicate repository maps and expiring typed objects of long-ended sessions
(see `docs/technical/context-recovery.md`); if nothing can be freed, new lossy
transforms fail closed to original-byte pass-through. Blob handles are never
evicted.

Engine source ships under Apache-2.0, like the rest of the repository. See
`LICENSE` and `../LICENSING.md`.

Build and test from the repository root:
`go build ./engine/...` and `go test ./engine/...`.

Registry id: `engine`.
