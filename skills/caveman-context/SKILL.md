---
name: caveman-context
description: >
  Shrink a large tool result or file read before reasoning over it, and recover
  the exact original on demand. Use when a command output, file read, or search
  result is much larger than the question needs, and the Caveman MCP tools are
  available.
---

# Caveman context

Caveman's MCP server exposes tools that cut what enters the model's context
without losing the ability to get the exact bytes back.

## Compress before you reason, not after

Call `caveman_compress` on a payload while it is still just text you are holding:

- a command printed hundreds of lines
- a file read returned more than a screen
- a search returned many matches
- a tool returned JSON an order of magnitude bigger than the question needs

The tool returns the compressed text, an inferred token ratio, and a
`recovery_handle`. It fails closed: input it cannot shrink comes back unchanged
with ratio 0, so calling it is safe and never loses information.

Keep the specific lines. Compressing the bulk is the point; compressing the code
you are about to edit, the error you are about to quote, or the path you are
about to use is not.

## Retrieve when the answer needs an exact value

The compressed form carries `<<ccr:HANDLE>>` markers. Call `caveman_retrieve`
with that handle as soon as the answer depends on something you cannot see:

- an exact identifier, checksum, timestamp, or error string
- a line whose wording matters
- anything the compressed form summarized away

Omit `query` for the byte-exact stored original. Pass a `query` when you need
only the records covering a detail. Unknown handles fail explicitly rather than
returning a guess.

## Ground rules

- A recovered value is exact; a summary is not. Never guess a value you could
  retrieve.
- The handle is local. It resolves only while this machine's recovery store
  exists, so do not carry one to another machine.
- Compress the same payload once. Repeating the call returns the same bytes and
  does not shrink them further.
- When a host truncated the output before you saw it, compress what you received
  instead of re-running the command to get more.
