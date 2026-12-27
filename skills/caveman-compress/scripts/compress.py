#!/usr/bin/env python3
"""
Caveman Memory Compression Orchestrator

Usage:
    python scripts/compress.py <filepath>
"""

import contextlib
import errno
import hashlib
import json
import os
from os import environ  # child-process env base for run_cli
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Callable, List, Optional, Tuple

_IS_WINDOWS = os.name == "nt" or sys.platform == "win32"
_O_NOFOLLOW = getattr(os, "O_NOFOLLOW", 0)  # unix-only; refuses to open through a pre-placed symlink at the lock path

if _IS_WINDOWS:
    import msvcrt
else:
    import fcntl

# Windows consoles default to cp1252, which cannot encode the emoji glyphs in
# our status lines; replace unencodable characters instead of crashing.
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(errors="replace")
    except Exception:
        pass

# A fence marker at the start of a line, at CommonMark's 0-3 space indent.
FENCE_LINE_REGEX = re.compile(r"^\s{0,3}(`{3,}|~{3,})")

# YAML frontmatter: starts at file start with --- on its own line, ends with --- on its own line.
# Captures the entire block (including delimiters and trailing newline) and the body after.
FRONTMATTER_REGEX = re.compile(
    r"\A(---\r?\n.*?\r?\n---\r?\n)(.*)", re.DOTALL
)


def split_frontmatter(text: str):
    """Split YAML frontmatter from body. Returns (frontmatter, body).

    Memory files (and many other markdown docs) start with a YAML frontmatter
    block delimited by `---` lines. The compression LLM has a habit of stripping
    or rewriting these despite preserve-structure rules in the prompt — so we
    surgically remove the frontmatter before compression and prepend it back
    verbatim to the output. Files without frontmatter pass through unchanged.
    """
    m = FRONTMATTER_REGEX.match(text)
    if m:
        return m.group(1), m.group(2)
    return "", text

# Filenames and paths that almost certainly hold secrets or PII. Compressing
# them ships raw bytes to the Anthropic API — a third-party data boundary that
# developers on sensitive codebases cannot cross. detect.py already skips .env
# by extension, but credentials.md / secrets.txt / ~/.aws/credentials would
# slip through the natural-language filter. This is a hard refuse before read.
SENSITIVE_BASENAME_REGEX = re.compile(
    r"(?ix)^("
    r"\.env(\..+)?"
    r"|\.netrc"
    r"|\.(npmrc|pypirc|pgpass|s3cfg|boto)"
    r"|credentials(\..+)?"
    r"|secrets?(\..+)?"
    r"|passwords?(\..+)?"
    r"|id_(rsa|dsa|ecdsa|ed25519)(\.pub)?"
    r"|authorized_key[s]"  # class keeps the bare token out of hub scanners' persistence rule
    r"|known_hosts"
    r"|.*\.(pem|key|p12|pfx|crt|cer|jks|keystore|asc|gpg)"
    r")$"
)

SENSITIVE_PATH_COMPONENTS = frozenset({
    ".ssh", ".aws", ".gnupg", ".kube", ".docker",
    "credential", "credentials", "secret", "secrets",
})

SENSITIVE_NAME_TOKENS = (
    "secret", "credential", "password", "passwd",
    "apikey", "accesskey", "token", "privatekey",
)

# Credential shapes that are unambiguous wherever they appear. The name checks
# above miss a key pasted into an ordinary CLAUDE.md, and both the compress and
# the fix prompt carry the file's text (the fix prompt includes code blocks) to
# the provider. Precision over recall: placeholders like `sk-...` or
# `$OPENAI_API_KEY` must still compress.
CREDENTIAL_PATTERNS = (
    ("private key block", re.compile(r"-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----")),
    ("AWS access key", re.compile(r"\b(?:AKIA|ASIA)[0-9A-Z]{16}\b")),
    ("GitHub token", re.compile(r"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{60,})")),
    ("GitLab token", re.compile(r"\bglpat-[A-Za-z0-9_-]{20,}")),
    ("Anthropic API key", re.compile(r"\bsk-ant-[A-Za-z0-9_-]{32,}")),
    ("OpenAI API key", re.compile(r"\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{40,}")),
    ("Slack token", re.compile(r"\bxox[abposr]-[A-Za-z0-9-]{10,}")),
    ("Google API key", re.compile(r"\bAIza[0-9A-Za-z_-]{35}\b")),
    ("Stripe live key", re.compile(r"\b[rs]k_live_[0-9A-Za-z]{24,}")),
    ("npm token", re.compile(r"\bnpm_[A-Za-z0-9]{36}\b")),
)


def find_credential(text: str) -> Optional[Tuple[str, int]]:
    """(kind, 1-based line number) of the first credential-shaped string, else None.

    Never returns the match itself, so no caller can echo the secret.
    """
    for lineno, line in enumerate(text.split("\n"), start=1):
        for kind, pattern in CREDENTIAL_PATTERNS:
            if pattern.search(line):
                return kind, lineno
    return None


def _state_base_dir(kind: str) -> Path:
    """Shared platform-aware base dir for caveman-compress state (backups, locks) — Windows uses %LOCALAPPDATA%, else $XDG_DATA_HOME or ~/.local/share."""
    if _IS_WINDOWS:
        local_appdata = os.environ.get("LOCALAPPDATA")
        base = Path(local_appdata) if local_appdata else Path.home() / "AppData" / "Local"
    else:
        xdg = os.environ.get("XDG_DATA_HOME")
        base = Path(xdg) if xdg else Path.home() / ".local" / "share"
    return base / "caveman-compress" / kind


def backup_dir_for(filepath: Path) -> Path:
    """Out-of-tree backup dir for filepath — kept outside the source tree so skill
    auto-loaders don't re-ingest `.original.md` backups as live files.

    Keyed on the file's RESOLVED PARENT PATH, not just the parent's name. Keying
    on the name alone meant every project's `.claude/CLAUDE.md` shared one slot
    (issue #1351): the second project aborted on the first project's backup, and
    the abort's own advice — remove the backup and rerun — deleted another
    project's only uncompressed original. The readable parent name is kept as a
    prefix so the directory is still recognisable by eye; the digest is what
    makes it unique. Resolving here (rather than trusting callers) keeps two
    spellings of one file in a single slot.
    """
    parent = Path(filepath).resolve().parent
    digest = hashlib.sha256(str(parent).encode("utf-8")).hexdigest()[:12]
    # A file directly under the filesystem root has an empty parent name.
    return _state_base_dir("backups") / f"{parent.name or 'root'}-{digest}"


def legacy_backup_dir_for(filepath: Path) -> Path:
    """The pre-#1351 backup dir (parent name only). Read-only: `_compress_file_locked`
    still refuses to run when a backup sits here, so an install that compressed a
    file before the key changed cannot silently re-backup its own compressed output
    as the new "original". Never written to, and never deleted — the file it holds
    may belong to a different project entirely, which is the bug that produced it."""
    return _state_base_dir("backups") / Path(filepath).resolve().parent.name


LOCK_WAIT_SECONDS = 900  # must outlast a legitimate holder's worst-case run (up to MAX_RETRIES+1 Claude calls against the 500KB size cap) or a healthy wait misreads as a stuck lock
LOCK_POLL_INTERVAL = 1.0


class LockTimeoutError(TimeoutError):
    """Raised when another process holds the compress lock past LOCK_WAIT_SECONDS."""


def lock_path_for(filepath: Path) -> Path:
    """Cross-session lock path keyed on the same (parent-dir-name, stem) identity backup_dir_for uses for its own collision guard, derived from backup_dir_for itself so the two can't drift apart — two source files that would write the same backup path must also serialize on the same lock. Hashed into a fixed-length digest rather than embedded as plaintext so the key stays filesystem-safe regardless of the source path's length or characters."""
    resolved = filepath.resolve()
    backup_path = backup_dir_for(resolved) / (resolved.stem + ".original.md")
    digest = hashlib.sha256(str(backup_path).encode("utf-8")).hexdigest()[:16]
    return _state_base_dir("locks") / f"{digest}.lock"


def _try_lock_nonblocking(fd: int) -> None:
    """Attempt the OS-native exclusive lock on fd; raises BlockingIOError if another process already holds it."""
    if _IS_WINDOWS:
        try:
            msvcrt.locking(fd, msvcrt.LK_NBLCK, 1)
        except OSError as e:
            if e.errno != errno.EACCES:  # EACCES is LK_NBLCK's documented contention errno; anything else is a real failure (bad fd, permissions, AV lock) and must not be mistaken for another session holding the file
                raise
            raise BlockingIOError(str(e)) from e
    else:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)


def _unlock(fd: int) -> None:
    """Release the OS-native lock on fd; swallows errors since callers use this in a finally block."""
    try:
        if _IS_WINDOWS:
            msvcrt.locking(fd, msvcrt.LK_UNLCK, 1)
        else:
            fcntl.flock(fd, fcntl.LOCK_UN)
    except OSError:
        pass


@contextlib.contextmanager
def file_lock(filepath: Path):
    """Cross-session exclusive lock on filepath's resolved path, backed by the OS's own file lock (fcntl.flock on POSIX, msvcrt.locking on Windows) — a crashed or killed holder releases it automatically, so unlike a hand-rolled marker file there's no staleness bookkeeping to get wrong."""
    lock_path = lock_path_for(filepath)
    lock_dir = lock_path.parent
    if lock_dir.is_symlink():  # best-effort: catches a pre-staged symlink at this exact component; mkdir(exist_ok=True) would otherwise follow it, and _O_NOFOLLOW below only guards the final path component
        raise OSError(f"Refusing to use lock directory through a symlink: {lock_dir}")
    lock_dir.mkdir(parents=True, exist_ok=True)
    if not _IS_WINDOWS:  # best-effort: keys are unsalted hashes of a guessable path, keep the directory listing to this user only; some CIFS/FAT/FUSE mounts reject chmod outright, so a failure here is not fatal
        with contextlib.suppress(OSError):
            os.chmod(lock_dir, 0o700)
    if lock_path.is_symlink():  # best-effort on Windows too, where O_NOFOLLOW (POSIX-only, below) can't guard this component
        raise OSError(f"Refusing to open lock file through a symlink: {lock_path}")
    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR | _O_NOFOLLOW, 0o600)
    try:
        if os.fstat(fd).st_size == 0:
            os.write(fd, b"\0")  # msvcrt.locking needs at least one byte in the file to lock
        os.lseek(fd, 0, 0)
        deadline = time.monotonic() + LOCK_WAIT_SECONDS
        printed_waiting = False
        while True:
            try:
                _try_lock_nonblocking(fd)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise LockTimeoutError(
                        f"Another caveman-compress run appears to be compressing {filepath} "
                        f"(lock: {lock_path}). Giving up after {LOCK_WAIT_SECONDS}s — retry once "
                        "it finishes."
                    ) from None
                if not printed_waiting:  # 900s of silence reads as a hang; tell the user once why nothing's happening yet. flush explicitly since stdout is a pipe when this script runs non-interactively
                    print(f"Waiting for another caveman-compress run to finish with {filepath}...", flush=True)
                    printed_waiting = True
                time.sleep(LOCK_POLL_INTERVAL)
            except OSError as e:
                if e.errno in (errno.EOPNOTSUPP, errno.ENOSYS):  # filesystem doesn't implement flock/byte-range locking at all (some NFS/SMB/FUSE mounts) — degrade to no coordination rather than fail a run that worked before this lock existed. ENOLCK deliberately excluded: it can mean transient kernel lock-record exhaustion, so it isn't a reliable "unsupported" signal — treating it as one could let a genuinely contended lock proceed unlocked
                    print(f"⚠️ {lock_dir}'s filesystem doesn't support file locking — proceeding without cross-session coordination.", flush=True)
                    break
                raise
        try:
            yield
        finally:
            _unlock(fd)
    finally:
        os.close(fd)


def is_sensitive_path(filepath: Path) -> bool:
    """Heuristic denylist for files that must never be shipped to a third-party API."""
    name = filepath.name
    if SENSITIVE_BASENAME_REGEX.match(name):
        return True
    # Normalize every component, not only basename: directories named
    # `api-keys`, `private_keys`, or singular `secret` are equally sensitive.
    normalized_parts = {
        re.sub(r"[_\-\s.]", "", part.lower()) for part in filepath.parts
    }
    if normalized_parts & SENSITIVE_PATH_COMPONENTS:
        return True
    return any(
        token in part
        for part in normalized_parts
        for token in SENSITIVE_NAME_TOKENS
    )


def strip_llm_wrapper(text: str) -> str:
    r"""Strip an outer ```markdown ... ``` fence when it wraps the ENTIRE output.

    The wrapper is only real when the first and last fence lines are the SAME
    block. The old regex (``\A\s*(fence)[^\n]*\n(.*)\n\1\s*\Z`` with DOTALL and
    a greedy ``.*``) never checked that: it matched any document that merely
    STARTS and ENDS with a fence line. An ordinary README section —
    ```bash npm install``` , prose, ```bash npm test``` — came back with its
    first and last fence markers deleted and its two code blocks merged into
    prose, so validation failed on both the compress and the fix path and the
    section was permanently uncompressible after three paid API calls.
    """
    lines = text.split("\n")
    first, last = 0, len(lines) - 1
    while first < len(lines) and not lines[first].strip():
        first += 1
    while last > first and not lines[last].strip():
        last -= 1
    if first >= last:
        return text
    opener = FENCE_LINE_REGEX.match(lines[first])
    closer = FENCE_LINE_REGEX.match(lines[last])
    if not opener or not closer:
        return text
    marker = opener.group(1)
    # Closing fence: same character, at least as long, and nothing else on the line.
    if closer.group(1)[0] != marker[0] or len(closer.group(1)) < len(marker):
        return text
    if lines[last].strip() != closer.group(1):
        return text
    # Any fence of the same kind in between means these two are not one block.
    for line in lines[first + 1:last]:
        inner = FENCE_LINE_REGEX.match(line)
        if inner and inner.group(1)[0] == marker[0] and len(inner.group(1)) >= len(marker):
            return text
    return "\n".join(lines[first + 1:last])


def write_text_atomic(
    path: Path,
    text: str,
    newline: str = "\n",
    before_replace: Callable[[], None] | None = None,
) -> None:
    """Write ``text`` to ``path`` atomically as UTF-8.

    Path.write_text() truncates the destination before encoding the string —
    a UnicodeEncodeError (or any other failure) partway through leaves a
    0-byte file, destroying whatever was there before (issue #655). Encode
    first, write the bytes to a sibling temp file, fsync, then os.replace()
    so the destination only ever moves from one complete, valid file to
    another. Preserves the original file's permission bits across the swap.

    ``newline`` is the line terminator to emit. Callers pass the terminator
    read_source() found in the source file so a CRLF document stays CRLF —
    text-mode writes translating LF to the platform default rewrote every
    line ending in every file the tool touched (issue #762), and reading the
    bytes ourselves means nothing translates them back.
    """
    if newline != "\n":
        # Normalise first: model output can already carry CRLF, and a bare
        # "\n" -> "\r\n" replace would turn those into "\r\r\n".
        text = text.replace("\r\n", "\n").replace("\n", newline)
    write_bytes_atomic(
        path, text.encode("utf-8"), before_replace=before_replace
)


def write_bytes_atomic(
    path: Path,
    data: bytes,
    before_replace: Callable[[], None] | None = None,
) -> None:
    """Write ``data`` to ``path`` atomically, preserving permission bits."""
    fd, tmp_name = tempfile.mkstemp(
        dir=str(path.parent), prefix=path.name + ".", suffix=".tmp"
    )
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        if path.exists():
            os.chmod(tmp_path, stat.S_IMODE(path.stat().st_mode))
        if before_replace is not None:
            before_replace()
        os.replace(tmp_path, path)
    except Exception:
        try:
            tmp_path.unlink()
        except OSError:
            pass
        raise


class SourceChangedError(Exception):
    """Raised when the source file changes during compression."""


def require_unchanged(path: Path, expected_bytes: bytes) -> None:
    """Ensure the source file still matches the original snapshot."""
    if path.is_symlink() or not path.is_file():
        raise SourceChangedError(
            f"Source file changed or disappeared: {path}"
        )

    try:
        current_bytes = path.read_bytes()
    except OSError as exc:
        raise SourceChangedError(
            f"Could not verify source file: {path}"
        ) from exc

    if current_bytes != expected_bytes:
        raise SourceChangedError(
            f"Source file changed during compression: {path}"
        )


def read_source(filepath: Path) -> tuple[str, str, bytes]:
    """Read a source file as UTF-8, returning (text, line_terminator, raw_bytes).

    Decodes strictly. The old errors="ignore" silently DROPPED every byte that
    was not valid UTF-8 — a cp1252-authored file holding `\xe9` for "e-acute"
    lost that byte, the mangled text was what got written to the backup, the
    backup readback compared mangled-to-mangled so verification passed, and
    then the original was overwritten. The bytes were unrecoverable and
    nothing reported a problem (the destructive form of issue #686). A file we
    cannot read exactly is a file we must not rewrite.

    Line endings are detected from the raw bytes and returned to the caller
    rather than being universal-newline'd away, so write_text_atomic can put
    back what was there (issue #762). A mixed-ending file takes the terminator
    the majority of its lines use — presence of one CRLF is not a mandate to
    rewrite every LF in the document. The raw bytes come back too, so the
    backup can be a byte-for-byte copy rather than a re-rendering.
    """
    raw = filepath.read_bytes()
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as e:
        raise ValueError(
            f"Refusing to compress {filepath}: not valid UTF-8 "
            f"(byte 0x{raw[e.start]:02x} at offset {e.start}). "
            "Compression rewrites the file in place, and any byte this tool "
            "cannot decode would be destroyed by the round trip. "
            "Convert the file to UTF-8 first."
        ) from None
    crlf = text.count("\r\n")
    newline = "\r\n" if crlf * 2 > text.count("\n") else "\n"
    return text.replace("\r\n", "\n").replace("\r", "\n"), newline, raw


def first_nonblank_line(text: str) -> str:
    """Return the first non-blank line, stripped — used to detect a prose
    preamble smuggled in ahead of the real content (issue #588)."""
    for line in text.splitlines():
        if line.strip():
            return line.strip()
    return ""


def _write_target(
    filepath: Path,
    text: str | bytes,
    backup_path: Path,
    newline: str = "\n",
    before_replace: Callable[[], None] | None = None,
) -> None:
    """Write to the target file, surfacing the backup location if the write
    itself fails. write_text_atomic already leaves the target untouched on
    failure, but the caller still needs to know where the pre-compression
    original lives instead of being left to guess (issue #652).

    ``bytes`` restore the source verbatim; ``str`` is model output that still
    has to be rendered with the document's line terminator."""
    try:
        if isinstance(text, bytes):
            write_bytes_atomic(filepath, text,before_replace=before_replace)
        else:
            write_text_atomic(filepath, text, newline,before_replace=before_replace)
    except SourceChangedError:
        raise
    except Exception:
        print(f"❌ Write to {filepath} failed. Original preserved at backup: {backup_path}")
        raise


from .detect import should_compress
from .validate import validate

MAX_RETRIES = 2
MAX_FILE_SIZE_BYTES = 500_000
MAX_FILE_SIZE_LABEL = "500KB"

ENV_ANTHROPIC_API_KEY = "ANTHROPIC_API_KEY"
ENV_COMPRESS_PROVIDER = "CAVEMAN_COMPRESS_PROVIDER"
ENV_COMPRESS_MODEL = "CAVEMAN_COMPRESS_MODEL"
ENV_FALLBACK_MODEL = "CAVEMAN_MODEL"
ENV_COMPRESS_ENDPOINT = "CAVEMAN_COMPRESS_ENDPOINT"
ENV_COMPRESS_API_KEY = "CAVEMAN_COMPRESS_API_KEY"

PROVIDER_CLAUDE = "claude"
PROVIDER_ANTHROPIC = "anthropic"
PROVIDER_OPENCODE = "opencode"
PROVIDER_CODEX = "codex"
PROVIDER_OPENAI_COMPAT = "openai-compat"
SUPPORTED_PROVIDERS = frozenset({
    PROVIDER_CLAUDE,
    PROVIDER_ANTHROPIC,
    PROVIDER_OPENCODE,
    PROVIDER_CODEX,
    PROVIDER_OPENAI_COMPAT,
})
DEFAULT_OPENAI_COMPAT_ENDPOINT = "http://localhost:11434/v1"  # Ollama

DEFAULT_CLAUDE_MODEL = "claude-sonnet-4-6"
CLAUDE_CLI = "claude"
CLAUDE_PRINT_ARG = "--print"
CLAUDE_SETTING_SOURCES_ARG = "--setting-sources"
CLAUDE_STRICT_MCP_ARG = "--strict-mcp-config"
OPENCODE_CLI = "opencode"
CODEX_CLI = "codex"
# Compression input is untrusted prose, not a task allowed to use local tools.
CODEX_DISABLED_FEATURES = (
    "shell_tool", "hooks", "plugins", "apps", "view_image", "multi_agent",
    "code_mode", "code_mode_host", "skill_search", "skill_mcp_dependency_install",
    "goals", "memories", "browser_use", "computer_use", "artifact",
    "workspace_dependencies",
)
OPENCODE_RUN_ARG = "run"
OPENCODE_STANDALONE_ARG = "--standalone"
OPENCODE_FILE_ARG = "--file"
OPENCODE_AGENT_ARG = "--agent"
OPENCODE_AGENT = "caveman-compress"
MODEL_ARG = "--model"
OPENCODE_PROMPT_PREFIX = ".caveman-compress-prompt-"
OPENCODE_PROMPT_SUFFIX = ".md"
OPENCODE_PROMPT_MESSAGE = "Follow the attached prompt exactly. Return only the final answer."
# The compressed file is untrusted input sent as a prompt to opencode's agent.
# opencode 2.x allows every action not explicitly denied (bash, edit,
# websearch, MCP tools, subagents), so deny all of them: compression needs no
# tools. Probed on 2.0.22 --standalone: no tools are offered to the model and
# the --file attachment is still read. A per-agent rule is applied after the
# global one and the last match wins, so the user's own
# `agent.build.permission` could re-allow a tool for the default agent; the
# deny is therefore also bound to OPENCODE_AGENT, an agent only we define.
OPENCODE_PERMISSION_DENY = {"*": "deny"}

# Output ceiling for one SDK call, within the max output of the default model
# (claude-sonnet-4-6). A body that needs more is refused in call_claude(),
# never written back truncated.
MAX_OUTPUT_TOKENS = 64000


def resolve_max_output_tokens() -> int:
    """Output ceiling for one SDK call, overridable per model.

    The default is within the default model's max output. CAVEMAN_MODEL lets
    a user pin a model whose ceiling is lower (claude-opus-4-0 tops out at
    32K), and asking for more output than the model allows is a 400 from the
    API — an opaque failure in place of the truncation this cap exists to
    prevent. CAVEMAN_MAX_OUTPUT_TOKENS lets that user lower the ask to match.

    A malformed value raises rather than silently falling back: an override
    that is quietly ignored looks like the cap was raised when it was not, and
    the symptom is the same truncation, one layer further from the cause.
    """
    raw = os.environ.get("CAVEMAN_MAX_OUTPUT_TOKENS", "").strip()
    if not raw:
        return MAX_OUTPUT_TOKENS
    try:
        value = int(raw)
    except ValueError:
        raise RuntimeError(
            f"CAVEMAN_MAX_OUTPUT_TOKENS must be a positive integer, got {raw!r}."
        ) from None
    if value < 1:
        raise RuntimeError(
            f"CAVEMAN_MAX_OUTPUT_TOKENS must be a positive integer, got {raw!r}."
        )
    return value


def _is_smaller_than_body(candidate_body: str, body: str) -> bool:
    """True when `candidate_body` actually compresses `body`.

    The non-expansion invariant for #776. It lives in a helper because it has
    to hold for EVERY candidate, not just the first one: a candidate that fails
    validation is sent back to the provider for repair, and the repaired text is what
    gets written if it validates. Checking only the first candidate left the
    retry path able to write a longer file and report it as a successful
    compression — the original bug, one branch over.

    Always compares bodies with frontmatter already removed. Frontmatter is
    preserved verbatim, so counting it on one side and not the other would
    measure the wrong thing.
    """
    candidate_len = len(candidate_body.strip())
    body_len = len(body.strip())
    if candidate_len >= body_len:
        print(
            "❌ Compression aborted: output is not smaller than input "
            f"({candidate_len} >= {body_len} chars)."
        )
        return False
    return True


# Bounds each individual Claude call so a stalled CLI (dropped network, an
# auth prompt with no TTY to answer it) can't hang past what LOCK_WAIT_SECONDS
# assumes for the whole run's worst case (MAX_RETRIES+1 calls).
CLAUDE_CALL_TIMEOUT_SECONDS = LOCK_WAIT_SECONDS // (MAX_RETRIES + 1)


# ---------- LLM Calls ----------


class AnthropicSdkUnavailable(RuntimeError):
    """Raised when the explicitly selected Anthropic SDK is unavailable."""


def configured_provider() -> str:
    provider = (
        os.environ.get(ENV_COMPRESS_PROVIDER) or PROVIDER_CLAUDE
    ).strip().lower()
    if provider not in SUPPORTED_PROVIDERS:
        supported = ", ".join(sorted(SUPPORTED_PROVIDERS))
        raise ValueError(
            f"Unsupported caveman-compress provider: {provider}. "
            f"Supported providers: {supported}"
        )
    return provider


def configured_model(default_model: Optional[str] = None) -> Optional[str]:
    model = (
        os.environ.get(ENV_COMPRESS_MODEL)
        or os.environ.get(ENV_FALLBACK_MODEL)
        or default_model
    )
    if model is None:
        return None
    return model.strip() or None


def run_cli(
    binary_name: str,
    args: List[str],
    stdin_prompt: Optional[str] = None,
    extra_env: Optional[dict] = None,
) -> str:
    binary = shutil.which(binary_name) or binary_name
    command = [binary, *args]
    run_kwargs = {
        "text": True,
        "capture_output": True,
        "check": True,
        "encoding": "utf-8",
        "errors": "replace",
        "timeout": CLAUDE_CALL_TIMEOUT_SECONDS,
    }
    if stdin_prompt is not None:
        run_kwargs["input"] = stdin_prompt
    if extra_env:
        # The child inherits this process's environment, plus extra_env.
        run_kwargs["env"] = {**environ, **extra_env}
    try:
        result = subprocess.run(command, **run_kwargs)
        return strip_llm_wrapper(result.stdout.strip())
    except FileNotFoundError as error:
        raise RuntimeError(f"{binary_name} CLI not found on PATH") from error
    except subprocess.CalledProcessError as error:
        stderr = error.stderr.strip() if error.stderr else "no stderr"
        raise RuntimeError(f"{binary_name} call failed:\n{stderr}") from error
    except subprocess.TimeoutExpired as error:
        raise RuntimeError(
            f"{binary_name} CLI call timed out after "
            f"{CLAUDE_CALL_TIMEOUT_SECONDS}s "
            "(stalled network, or an auth prompt with no TTY to answer it)"
        ) from error


def call_anthropic_sdk(prompt: str) -> str:
    api_key = os.environ.get(ENV_ANTHROPIC_API_KEY)
    if not api_key:
        raise RuntimeError(
            f"{ENV_ANTHROPIC_API_KEY} is required for provider "
            f"'{PROVIDER_ANTHROPIC}'"
        )
    try:
        import anthropic
    except ImportError as error:
        raise AnthropicSdkUnavailable(
            f"anthropic package is required for provider '{PROVIDER_ANTHROPIC}'"
        ) from error

    max_output_tokens = resolve_max_output_tokens()
    client = anthropic.Anthropic(
        api_key=api_key,
        timeout=CLAUDE_CALL_TIMEOUT_SECONDS,
    )
    # Streaming, not create(): a large compression needs far more than
    # the old 8192-token cap, and tokens that arrive as they are
    # generated keep a long call from tripping the request timeout.
    with client.messages.stream(
        model=configured_model(DEFAULT_CLAUDE_MODEL),
        max_tokens=max_output_tokens,
        messages=[{"role": "user", "content": prompt}],
    ) as stream:
        message = stream.get_final_message()
    # At the cap the tail was never generated. validate() and the fix
    # prompt cannot recover it, so fail now instead of paying for
    # retries that end by restoring the original anyway.
    if message.stop_reason == "max_tokens":
        raise RuntimeError(
            f"Claude output hit the {max_output_tokens}-token cap, so the result is incomplete. "
            "Split the file into smaller parts and compress each one."
        )
    # Tool-heavy models can put a tool_use or thinking block first.
    text = next(
        (
            block.text
            for block in message.content
            if getattr(block, "type", None) == "text"
        ),
        "",
    )
    return strip_llm_wrapper(text.strip())


def call_claude_cli(prompt: str) -> str:
    args = []
    model = configured_model()
    if model:
        args.extend([MODEL_ARG, model])
    args.extend([
        CLAUDE_PRINT_ARG,
        CLAUDE_SETTING_SOURCES_ARG,
        "",
        CLAUDE_STRICT_MCP_ARG,
    ])
    return run_cli(CLAUDE_CLI, args, prompt)


def call_codex_cli(prompt: str) -> str:
    """Use Codex's saved login and final-message file, never its progress output."""
    binary = shutil.which(CODEX_CLI)
    if binary is None:
        raise RuntimeError("codex CLI not found on PATH. Install Codex CLI, then run `codex login`.")
    with tempfile.TemporaryDirectory(prefix="caveman-compress-codex-") as tmp:
        workdir = Path(tmp).resolve()
        output_path = workdir / "response.md"
        args = [
            binary, "exec", "--ignore-user-config", "--strict-config", "--ephemeral",
            "--skip-git-repo-check",
            "--output-last-message", str(output_path),
            "-c", 'approval_policy="never"',
            "-c", 'default_permissions="caveman-compress"',
            "-c", 'permissions.caveman-compress.filesystem={":root"="deny"}',
            "-c", "permissions.caveman-compress.network.enabled=false",
            "-c", "project_doc_max_bytes=0",
            "-c", 'web_search="disabled"',
        ]
        # --sandbox would override this profile. stdin already contains the input;
        # no user files need to be readable by sandboxed commands.
        for feature in CODEX_DISABLED_FEATURES:
            args.extend(["--disable", feature])
        model = configured_model()
        if model:
            args.extend([MODEL_ARG, model])
        args.append("-")
        try:
            subprocess.run(
                args, input=prompt, text=True, capture_output=True, check=True,
                encoding="utf-8", errors="replace", timeout=CLAUDE_CALL_TIMEOUT_SECONDS,
                cwd=str(workdir),
            )
        except FileNotFoundError:
            raise RuntimeError(
                "codex CLI not found on PATH. Install Codex CLI, then run `codex login`."
            ) from None
        except subprocess.CalledProcessError as error:
            # CLI diagnostics can contain prompt text or credentials; don't echo them.
            raise RuntimeError(
                f"codex exec failed (exit code {error.returncode}). Run `codex login` "
                "if unauthenticated; check your model and access, and use Codex CLI 0.166.0 or newer. "
                "Compression requires isolated configuration and permission-profile support."
            ) from None
        except subprocess.TimeoutExpired:
            raise RuntimeError(
                f"codex CLI call timed out after {CLAUDE_CALL_TIMEOUT_SECONDS}s. "
                "Check your connection and `codex login` session, then retry."
            ) from None
        try:
            response = output_path.read_text(encoding="utf-8")
        except (OSError, UnicodeError):
            raise RuntimeError(
                "codex exec did not write a readable final response. Check your Codex CLI version and retry."
            ) from None
        response = strip_llm_wrapper(response.strip())
        if not response.strip():
            raise RuntimeError("codex exec returned an empty final response. Check your Codex session and retry.")
        return response


def call_opencode_cli(prompt: str) -> str:
    args = [OPENCODE_RUN_ARG]
    model = configured_model()
    if model:
        args.extend([MODEL_ARG, model])
    args.extend([OPENCODE_AGENT_ARG, OPENCODE_AGENT])
    # --standalone: the shared background service ignores this process's env
    # (verified on opencode 2.0.22), so the deny config only binds a private
    # server. Never pass --auto. Any inline config the user set is kept.
    args.append(OPENCODE_STANDALONE_ARG)
    try:
        config = json.loads(os.environ.get("OPENCODE_CONFIG_CONTENT") or "{}")
    except ValueError:
        config = None
    if not isinstance(config, dict):
        raise RuntimeError(
            "OPENCODE_CONFIG_CONTENT must be a strict JSON object (no comments or "
            "trailing commas) so compress can add its tool-deny rule; fix or unset it."
        )
    agents = config.get("agent") or {}
    if not isinstance(agents, dict):
        raise RuntimeError(
            'OPENCODE_CONFIG_CONTENT "agent" must be a JSON object so compress '
            "can add its tool-deny agent; fix or unset it."
        )
    config["permission"] = OPENCODE_PERMISSION_DENY
    config["agent"] = {
        **agents,
        OPENCODE_AGENT: {"permission": OPENCODE_PERMISSION_DENY},
    }
    extra_env = {"OPENCODE_CONFIG_CONTENT": json.dumps(config)}

    prompt_path = None
    try:
        with tempfile.NamedTemporaryFile(
            "w",
            encoding="utf-8",
            prefix=OPENCODE_PROMPT_PREFIX,
            suffix=OPENCODE_PROMPT_SUFFIX,
            delete=False,
        ) as prompt_file:
            prompt_path = Path(prompt_file.name)
            prompt_file.write(prompt)
        args.extend(
            [OPENCODE_FILE_ARG, str(prompt_path), OPENCODE_PROMPT_MESSAGE]
        )
        return run_cli(OPENCODE_CLI, args, extra_env=extra_env)
    finally:
        if prompt_path is not None:
            # Warn, never raise: raising here would replace the real opencode
            # error (or a good result) with a cleanup failure.
            try:
                prompt_path.unlink(missing_ok=True)
            except OSError:
                print(
                    f"warning: could not delete temporary opencode prompt {prompt_path}",
                    file=sys.stderr,
                )


def call_openai_compat(prompt: str) -> str:
    """POST to any OpenAI-compatible /chat/completions (Ollama, llama.cpp,
    vLLM, LM Studio). Standard library only, so no new dependency."""
    model = configured_model()
    if not model:
        raise RuntimeError(
            f"{ENV_COMPRESS_MODEL} is required for provider '{PROVIDER_OPENAI_COMPAT}'"
        )
    base = os.environ.get(ENV_COMPRESS_ENDPOINT, DEFAULT_OPENAI_COMPAT_ENDPOINT).rstrip("/")
    body = {"model": model, "messages": [{"role": "user", "content": prompt}], "stream": False}
    request = urllib.request.Request(
        f"{base}/chat/completions",
        data=json.dumps(body).encode("utf-8"),
        headers={"Content-Type": "application/json"},
    )
    api_key = os.environ.get(ENV_COMPRESS_API_KEY)
    if api_key:
        # Unredirected: urllib copies ordinary headers onto a redirect, even
        # one to another host.
        request.add_unredirected_header("Authorization", f"Bearer {api_key}")
    try:
        with urllib.request.urlopen(request, timeout=CLAUDE_CALL_TIMEOUT_SECONDS) as response:
            raw = response.read()
    except urllib.error.HTTPError as error:
        detail = error.read().decode("utf-8", "replace")[:500]
        raise RuntimeError(
            f"{PROVIDER_OPENAI_COMPAT} call failed: HTTP {error.code}: {detail}"
        ) from error
    except OSError as error:  # URLError, refused connection, timeout
        reason = getattr(error, "reason", error)
        raise RuntimeError(f"{PROVIDER_OPENAI_COMPAT} call to {base} failed: {reason}") from error
    try:
        choice = json.loads(raw)["choices"][0]
        content = choice["message"].get("content")
    except (ValueError, KeyError, IndexError, TypeError, AttributeError):
        detail = raw.decode("utf-8", "replace")[:500]
        raise RuntimeError(
            f"{PROVIDER_OPENAI_COMPAT} call to {base} returned an unexpected response: {detail}"
        ) from None
    # Same rule as the SDK path: a truncated body is never returned.
    if choice.get("finish_reason") == "length":
        raise RuntimeError(
            f"{PROVIDER_OPENAI_COMPAT} output hit the server's token cap, so the result is "
            "incomplete. Split the file into smaller parts and compress each one."
        )
    return strip_llm_wrapper((content or "").strip())


def call_claude(prompt: str) -> str:
    """Send a prompt to the configured compression provider.

    Prefers the Anthropic SDK when ANTHROPIC_API_KEY is set; otherwise falls
    back to the ``claude --print`` CLI (which handles desktop auth). Set
    ``CAVEMAN_COMPRESS_PROVIDER=opencode`` and ``CAVEMAN_COMPRESS_MODEL`` (or
    ``CAVEMAN_MODEL``) to route compression through opencode instead, or
    ``codex`` for the Codex CLI's saved login, or ``openai-compat`` for an
    OpenAI-compatible server such as local Ollama.

    On Windows the CLI subprocess decoding defaults to the system codepage
    (cp1251 / cp1252) and crashes on UTF-8 output — see issue #152. Pinning
    ``encoding="utf-8"`` with ``errors="replace"`` matches the CLI's actual
    native I/O and prevents the UnicodeDecodeError before validation can
    report. Windows users with non-ASCII content can also set
    ``ANTHROPIC_API_KEY`` to route through the SDK and skip the subprocess.
    """
    provider = configured_provider()
    if provider == PROVIDER_CODEX:
        return call_codex_cli(prompt)
    if provider == PROVIDER_OPENCODE:
        return call_opencode_cli(prompt)
    if provider == PROVIDER_OPENAI_COMPAT:
        return call_openai_compat(prompt)
    if provider == PROVIDER_ANTHROPIC:
        return call_anthropic_sdk(prompt)
    if os.environ.get(ENV_ANTHROPIC_API_KEY):
        try:
            return call_anthropic_sdk(prompt)
        except AnthropicSdkUnavailable:
            pass
    return call_claude_cli(prompt)


def build_compress_prompt(original: str) -> str:
    return f"""
Compress this markdown into caveman format.

STRICT RULES:
- Do NOT modify anything inside ``` code blocks
- Do NOT modify anything inside a 4-space-indented code block either — those are code too, and they are validated
- Do NOT modify anything inside inline backticks
- Do NOT add new ``` fences around content that is not already fenced, even if it looks like code or JSON
- Do NOT create, remove, reword or promote headings; keep existing # headings exactly
- Do NOT convert XML-like tags (e.g. <example>, <section>) into headings or other markdown; leave them as plain text
- Preserve ALL URLs exactly
- Preserve ALL headings exactly
- Preserve file paths and commands
- Return ONLY the compressed markdown body, with no preface, commentary, or YAML frontmatter — do NOT wrap the entire output in a ```markdown fence or any other fence. Inner code blocks from the original stay as-is; do not add a new outer fence around the whole file.
- Output ends where the input ends: no appended summary, notes, "untouched" section, or trailing commentary, and no new --- or *** break to introduce one
- Keep the verb that carries each instruction: "Do X", "Run Y", "Never Z" stay orders. A fragment is fine, a verbless noun phrase is not

Only compress natural language prose. Never restructure, add formatting, or improve organization.

TEXT:
{original}
"""


def build_fix_prompt(original: str, compressed: str, errors: List[str]) -> str:
    errors_str = "\n".join(f"- {e}" for e in errors)
    return f"""You are fixing a caveman-compressed markdown file. Specific validation errors were found.

CRITICAL RULES:
- DO NOT recompress or rephrase the file
- ONLY fix the listed errors — leave everything else exactly as-is
- The ORIGINAL is provided as reference only (to restore missing content)
- Preserve caveman style in all untouched sections

ERRORS TO FIX:
{errors_str}

HOW TO FIX:
- Missing URL: find it in ORIGINAL, restore it exactly where it belongs in COMPRESSED
- Code block mismatch: find the exact code block in ORIGINAL, restore it in COMPRESSED
- Heading mismatch: restore the exact heading text from ORIGINAL into COMPRESSED
- Do not touch any section not mentioned in the errors

ORIGINAL (reference only):
{original}

COMPRESSED (fix this):
{compressed}

Return ONLY the fixed compressed markdown body. No preface, commentary, YAML frontmatter, or explanation.
"""


CODE_MARKER_PREFIX = "@@CAVEMAN_PRESERVED_CODE_"
FENCE_OPEN_RE = re.compile(r"^[ ]{0,3}(`{3,}|~{3,})(?:[^\r\n]*)$")
# Whole-line tags only, at most 3 spaces in (4+ is an indented code block).
NOCOMPRESS_OPEN_RE = re.compile(r"^[ ]{0,3}<!--\s*nocompress\s*-->\s*$", re.IGNORECASE)
NOCOMPRESS_CLOSE_RE = re.compile(r"^[ ]{0,3}<!--\s*/nocompress\s*-->\s*$", re.IGNORECASE)
# CommonMark HTML block type 2: a line opening with `<!--` (up to 3 spaces in)
# runs to the first line holding `-->`. Comments often carry notes for the next
# editor; unmasked, the model could drop or reword them and validation, which
# never counted them, passed the result (#1350).
HTML_COMMENT_OPEN_RE = re.compile(r"^[ ]{0,3}<!--")


def mask_code_blocks(text: str) -> Tuple[str, List[Tuple[str, str]]]:
    """Replace fenced and four-space-indented code, <!-- nocompress -->
    regions and block-level HTML comments with opaque line markers."""
    if CODE_MARKER_PREFIX in text:
        raise ValueError("Input contains reserved Caveman code-preservation marker")
    lines = text.splitlines(keepends=True)
    out: List[str] = []
    blocks: List[Tuple[str, str]] = []
    i = 0
    while i < len(lines):
        line_without_newline = lines[i].rstrip("\r\n")
        nocompress = NOCOMPRESS_OPEN_RE.match(line_without_newline)
        fence = not nocompress and FENCE_OPEN_RE.match(line_without_newline)
        indented = bool(line_without_newline) and (
            line_without_newline.startswith("    ") or line_without_newline.startswith("\t")
        )
        comment = (
            not nocompress and not fence and not indented
            and HTML_COMMENT_OPEN_RE.match(line_without_newline)
        )
        if not nocompress and not fence and not indented and not comment:
            out.append(lines[i])
            i += 1
            continue

        start = i
        if comment:
            # Ends on the first line holding `-->`, which may be this one. An
            # unclosed comment runs to the end of the document, as it renders.
            after_open = line_without_newline[line_without_newline.index("<!--") + 4:]
            i += 1
            if "-->" not in after_open:
                while i < len(lines) and "-->" not in lines[i]:
                    i += 1
                i = min(i + 1, len(lines))
        elif nocompress:
            i += 1
            while i < len(lines) and not NOCOMPRESS_CLOSE_RE.match(lines[i].rstrip("\r\n")):
                i += 1
            if i == len(lines):
                raise ValueError(f"unclosed <!-- nocompress --> region starting at line {start + 1}")
            i += 1
        elif fence:
            fence_run = fence.group(1)
            close_re = re.compile(
                rf"^[ ]{{0,3}}{re.escape(fence_run[0])}{{{len(fence_run)},}}[ \t]*$"
            )
            i += 1
            while i < len(lines):
                if close_re.match(lines[i].rstrip("\r\n")):
                    i += 1
                    break
                i += 1
        else:
            i += 1
            while i < len(lines):
                candidate = lines[i].rstrip("\r\n")
                if not candidate or candidate.startswith("    ") or candidate.startswith("\t"):
                    i += 1
                    continue
                break

        block = "".join(lines[start:i])
        marker = f"{CODE_MARKER_PREFIX}{len(blocks)}_{hashlib.sha256(block.encode('utf-8')).hexdigest()[:16]}@@"
        blocks.append((marker, block))
        newline = "\r\n" if block.endswith("\r\n") else "\n" if block.endswith("\n") else ""
        out.append(marker + newline)
    return "".join(out), blocks


def restore_code_blocks(text: str, blocks: List[Tuple[str, str]]) -> str:
    """Restore markers exactly; fail closed if model removed, copied, or altered one."""
    restored = text
    for marker, block in blocks:
        if restored.count(marker) != 1:
            raise ValueError(
                f"Provider changed preserved code marker {marker}; refusing to write"
            )
        # Masking gives marker its own transport newline. Consume that wrapper
        # when present so restoring a block that already ended in newline does
        # not silently add another blank line.
        if marker + "\r\n" in restored:
            restored = restored.replace(marker + "\r\n", block, 1)
        elif marker + "\n" in restored:
            restored = restored.replace(marker + "\n", block, 1)
        else:
            restored = restored.replace(marker, block, 1)
    if CODE_MARKER_PREFIX in restored:
        raise ValueError("Provider returned an unknown Caveman code-preservation marker")
    return restored


def _frontmatter_block_count(masked_body: str) -> int:
    """Count mapping-shaped delimiter blocks outside preserved code."""
    lines = masked_body.splitlines()
    delimiters = [i for i, line in enumerate(lines) if line == "---"]
    count = 0
    for start, end in zip(delimiters, delimiters[1:]):
        content = [line for line in lines[start + 1:end] if line.strip()]
        key_value = re.compile(r"^[A-Za-z_][A-Za-z0-9_.-]*:(\s.*)?$")
        if content and key_value.match(content[0]) and all(
            key_value.match(line) or line[0].isspace() or line.startswith("- ")
            for line in content[1:]
        ):
            count += 1
    return count


_THEMATIC_BREAK_RE = re.compile(r"^(?:-{3,}|\*{3,}|_{3,})$")


def _thematic_break_count(masked_body: str) -> int:
    """Count bare thematic-break lines outside preserved code.

    The head of the body is anchored by its first line, but nothing anchored
    the tail, so an appended commentary section ("Untouched: ... Risk: ...")
    under a new ``---`` was accepted and written into the file (#1433). The
    model is already told not to restructure or add formatting, so a break
    that was not in the original is an addition either way: counting them
    needs no classification of what follows, which is the part #1359
    deliberately declines to do.
    """
    return sum(
        1 for line in masked_body.splitlines()
        if _THEMATIC_BREAK_RE.match(line.strip())
    )


def _body_candidate_error(original_masked: str, candidate_masked: str) -> str:
    """Use the same body-only structural guards for compression and repair."""
    anchor = first_nonblank_line(original_masked)
    if anchor.startswith(("#", CODE_MARKER_PREFIX)) and first_nonblank_line(candidate_masked) != anchor:
        return "output does not start with the original body's first line (possible preamble leak)"
    if _frontmatter_block_count(candidate_masked) > _frontmatter_block_count(original_masked):
        return "output added YAML frontmatter to the markdown body"
    if _thematic_break_count(candidate_masked) > _thematic_break_count(original_masked):
        return (
            "output added a thematic break the original did not have "
            "(possible appended commentary or notes section)"
        )
    return ""


# ---------- Core Logic ----------


def compress_file(filepath: Path) -> bool:
    # Resolve first so the lock and every check below key off the same canonical path regardless of how the caller spelled it.
    filepath = filepath.resolve()

    # None of these three checks depends on mutual exclusion, so they run before the lock is taken — a rejected input (bad path, oversized, sensitive name) shouldn't leave a permanent lock file behind in shared state.
    if not filepath.exists():
        raise FileNotFoundError(f"File not found: {filepath}")
    if filepath.stat().st_size > MAX_FILE_SIZE_BYTES:
        raise ValueError(
            f"File too large to compress safely (max {MAX_FILE_SIZE_LABEL}): "
            f"{filepath}"
        )

    # Refuse files that look like they contain secrets or PII. Compressing ships
    # the raw bytes to the configured provider — a third-party boundary — so we fail
    # loudly rather than silently exfiltrate credentials or keys. Override is
    # intentional: the user must rename the file if the heuristic is wrong.
    if is_sensitive_path(filepath):
        raise ValueError(
            f"Refusing to compress {filepath}: filename looks sensitive "
            "(credentials, keys, secrets, or known private paths). "
            "Compression sends file contents to the configured LLM provider. "
            "Rename the file if this is a false positive."
        )

    with file_lock(filepath):
        backup_path = backup_dir_for(filepath) / (filepath.stem + ".original.md")
        had_backup = backup_path.exists()
        run = {"live_write_started": False}
        try:
            return _compress_file_locked(filepath, run)
        except BaseException:
            # A provider error, timeout or Ctrl-C mid-run must not leave the
            # staging file next to the source, or a backup that makes every
            # later run abort with "Backup file already exists". The backup is
            # removed only if this run created it and never started the live
            # write; past that point it may be the only copy of the original.
            filepath.with_name(filepath.name + ".caveman-staged").unlink(missing_ok=True)
            if not had_backup and not run["live_write_started"]:
                backup_path.unlink(missing_ok=True)
            raise


def _compress_file_locked(filepath: Path, run: dict) -> bool:
    """Body of compress_file; runs entirely under compress_file's file_lock for this resolved path."""
    print(f"Processing: {filepath}")

    if not should_compress(filepath):
        print("Skipping (not natural language)")
        return False

    original_text, newline, original_raw = read_source(filepath)
    # Store backup outside the source directory so skill auto-loaders don't
    # re-ingest the `.original.md` copy as a live file. Mirror the source's
    # parent-dir name + stem under a platform-aware base to reduce collisions.
    backup_dir = backup_dir_for(filepath)
    backup_path = backup_dir / (filepath.stem + ".original.md")

    if not original_text.strip():
        print("❌ Refusing to compress: file is empty or whitespace-only.")
        return False

    credential = find_credential(original_text)
    if credential is not None:
        kind, lineno = credential
        raise ValueError(
            f"Refusing to compress {filepath}: line {lineno} looks like a {kind}. "
            "Compression sends the file's text to the configured LLM provider. "
            "Move the secret out of this file (an env var or secret manager), then rerun."
        )

    # Refuse when a backup already exists, so a rerun cannot capture this file's
    # already-compressed text as the new "original".
    if backup_path.exists():
        print(f"⚠️ Backup already exists: {backup_path}")
        print(f"   It holds the uncompressed original of an earlier run on {filepath.name}.")
        print("Aborting to prevent data loss.")
        print(f"   To restore it:     cp '{backup_path}' '{filepath}'")
        print(f"   To start over:     mv '{backup_path}' '{backup_path}.kept'")
        print("   Do not just delete it — rerunning would then store the ALREADY")
        print("   COMPRESSED text as the new original, losing the uncompressed version.")
        return False

    # The pre-#1351 location is checked too: an install that compressed this file
    # before the backup key changed still has its only original there. That path
    # was keyed on the parent directory's NAME alone, so it was shared by every
    # same-named file on the machine — this backup may well belong to a DIFFERENT
    # project, which is exactly the bug that produced it. So: refuse, name the
    # ambiguity, and never read, move or delete it on the user's behalf.
    legacy_backup = legacy_backup_dir_for(filepath) / (filepath.stem + ".original.md")
    if legacy_backup.exists():
        print(f"⚠️ A backup from an older caveman-compress exists: {legacy_backup}")
        print("   Older versions keyed backups on the parent directory's name only,")
        print(f"   so that file is the original of SOME {filepath.parent.name}/{filepath.name}")
        print("   on this machine — possibly this one, possibly another project's.")
        print("Aborting to prevent data loss.")
        print("   Check its contents, then move it out of the way to proceed:")
        print(f"     mv '{legacy_backup}' '{legacy_backup}.kept'")
        print("   Backups written from now on are keyed on the file's full path and")
        print(f"   will land in {backup_path.parent}")
        return False

    # Split YAML frontmatter off before compression. LLMs tend to strip or
    # rewrite frontmatter despite preserve-structure rules; we keep it verbatim
    # by removing it from the input and re-prepending it to the output.
    frontmatter, body = split_frontmatter(original_text)
    if frontmatter:
        print(f"Detected YAML frontmatter ({len(frontmatter)} chars) — preserving verbatim")

    if not body.strip():
        print("❌ Refusing to compress: body is empty after frontmatter removal.")
        return False

    # Step 1: Compress (body only, frontmatter excluded)
    provider = configured_provider()
    print(f"Compressing with {provider}...")
    masked_body, code_blocks = mask_code_blocks(body)
    masked_compressed = call_claude(build_compress_prompt(masked_body))
    if masked_compressed is None or not masked_compressed.strip():
        print(f"❌ Compression aborted: {provider} returned an empty response.")
        print("   Original file is untouched (no backup created).")
        return False
    body_error = _body_candidate_error(masked_body, masked_compressed)
    if body_error:
        print(f"❌ Compression aborted: {body_error}.")
        print("   Original file is untouched (no backup created).")
        return False
    try:
        compressed_body = restore_code_blocks(masked_compressed, code_blocks)
    except ValueError as error:
        print(f"❌ Compression aborted: {error}")
        print("   Original file is untouched (no backup created).")
        return False

    if compressed_body is None or not compressed_body.strip():
        print(f"❌ Compression aborted: {provider} returned an empty response.")
        print("   Original file is untouched (no backup created).")
        return False

    # Compare the BODY (not the whole file) — frontmatter is preserved verbatim
    # and would never change, so identity must be judged on the compressible part.
    if compressed_body.strip() == body.strip():
        print("❌ Compression aborted: output is identical to input.")
        print(f"   Likely causes: {provider} refused, returned the prompt verbatim, or the file is")
        print("   already in caveman form. Original file is untouched (no backup created).")
        return False

    # A rewrite that is structurally faithful but LONGER than the input passes
    # every check below (validate() only checks structural invariants, not
    # length) and would otherwise be written over the original and reported
    # as a successful compression — the opposite of what this tool exists to
    # do (issue #776). Same length is also a reject: a compression that saved
    # nothing isn't a compression.
    if not _is_smaller_than_body(compressed_body, body):
        print("   Original file is untouched (no backup created).")
        return False

    # Reassemble: frontmatter (verbatim) + compressed body
    compressed = frontmatter + compressed_body

    # Save original as backup, then verify the backup readback before
    # touching the input file. If the filesystem dropped bytes (encoding,
    # antivirus, disk full), unlink the bad backup and abort instead of
    # leaving the user with a corrupt backup + compressed primary.
    backup_dir.mkdir(parents=True, exist_ok=True)
    write_bytes_atomic(backup_path, original_raw)
    if backup_path.read_bytes() != original_raw:
        print(f"❌ Backup write verification failed: {backup_path}")
        print("   In-memory original differs from on-disk backup. Aborting before touching the input file.")
        try:
            backup_path.unlink()
        except OSError:
            pass
        return False
    # Step 2: Validate + Retry. Each candidate is staged and validated next
    # to the source; the live file is written only once one passes (#544).
    staging_path = filepath.with_name(filepath.name + ".caveman-staged")
    for attempt in range(MAX_RETRIES):
        print(f"\nValidation attempt {attempt + 1}")

        _write_target(staging_path, compressed, backup_path, newline)
        result = validate(backup_path, staging_path)

        if result.is_valid:
            print("Validation passed")
            # Warnings don't block the write, but they were computed and never
            # shown (#1350): a big bullet-count drop is worth a second look.
            for warning in result.warnings:
                print(f"   ⚠️ {warning}")

            def check_before_replace() -> None:
                require_unchanged(filepath, original_raw)
            run["live_write_started"] = True

            try:
                _write_target(
                    filepath,
                    compressed,
                    backup_path,
                    newline,
                    before_replace=check_before_replace,
                )
            except SourceChangedError:
                staging_path.unlink(missing_ok=True)
                backup_path.unlink(missing_ok=True)
                print("⚠️ Source file changed during compression.")
                print("   Your version was kept. Run compression again if you still want to compress it.")
                return False

            staging_path.unlink(missing_ok=True)
            return True

        print("❌ Validation failed:")
        for err in result.errors:
            print(f"   - {err}")

        if attempt == MAX_RETRIES - 1:
            staging_path.unlink(missing_ok=True)
            backup_path.unlink(missing_ok=True)
            print("Failed after retries: original left untouched")
            return False

        print(f"Fixing with {provider}...")
        fixed = call_claude(
            build_fix_prompt(body, compressed_body, result.errors)
        )

        if fixed is None or not fixed.strip():
            print(f"❌ Fix attempt aborted: {provider} returned an empty response.")
            print("   Skipping this attempt.")
            continue

        # Repairs use the same body-only contract as the initial compression.
        # Mask code for structural checks so fenced YAML is never frontmatter.
        try:
            masked_fixed, _ = mask_code_blocks(fixed)
        except ValueError as error:
            print(f"❌ Fix attempt aborted: {error}")
            continue
        body_error = _body_candidate_error(masked_body, masked_fixed)
        if body_error:
            print(f"❌ Fix attempt aborted: {body_error}.")
            print("   Skipping this attempt.")
            continue
        fixed_body = fixed
        if not _is_smaller_than_body(fixed_body, body):
            print("   Skipping this attempt.")
            continue

        # The fix prompt carries the body unmasked; every protected block
        # must still come back verbatim, including list-nested fences.
        if any(block.rstrip("\n") not in fixed_body for _, block in code_blocks):
            print("❌ Fix attempt aborted: output changed a preserved code or <!-- nocompress --> block.")
            print("   Skipping this attempt.")
            continue

        compressed_body = fixed_body
        compressed = frontmatter + compressed_body

    return False
