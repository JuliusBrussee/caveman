---
name: caveman-context
description: >
  Keep large command output out of the model context, or shrink it before it
  enters, and recover the exact original on demand. Use when a command, file
  read, or search result would be much larger than the question needs, and the
  Caveman tools are available.
---

# Caveman context

Every token that enters the context is charged again on every later turn, so the
cheapest byte is the one that never arrives. Caveman gives two ways to keep bulk
out, and one way to get it back.

## Route heavy commands through the shrinker

Run a command that might produce a lot of output like this:

```bash
caveman tools shrink -- <command>
```

It runs the command, keeps the original in the local recovery store, prints a
compact form that keeps the signal, and preserves the exit code. Only the compact
form enters the context. Everything after that turn is cheaper.

Use it for test runs, build logs, greps with many hits, directory listings, and
any command whose output you will read but not quote.

Do not wrap a command whose output you must see verbatim: a short
`git diff --stat`, a single `grep -n`, a `--version`. The wrapper costs a process
and earns nothing.

## Compress text you already hold

Call `caveman_compress` when the text is already in hand and you still want it
smaller — a payload you are about to reason over, or one you can pass in a
single call. It returns compressed text, an inferred token ratio, and a
`recovery_handle`. It fails closed: input it cannot shrink comes back unchanged
with ratio 0.

Compressing after a payload already entered the context does not refund the
tokens you paid for it. Prefer the shrinker above when you control the command.

## Retrieve exact values

Compressed output carries `<<ccr:HANDLE>>` markers. Call `caveman_retrieve` with
that handle as soon as the answer depends on something you cannot see:

- an exact identifier, checksum, timestamp, or error string
- a line whose wording matters
- anything the compact form summarized away

Omit `query` for the byte-exact original; pass a `query` when you need only the
records covering a detail. Unknown handles fail explicitly rather than returning
a guess.

## Ground rules

- A recovered value is exact; a compact form is not. Never guess a value you
  could retrieve.
- The handle is local. It resolves only while this machine's recovery store
  exists, so do not carry one to another machine.
- When a host truncated the output before you saw it, retrieve what it stored
  instead of re-running the command to get more.
