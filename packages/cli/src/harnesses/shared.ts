// Zero-dependency parsing and shell formatting primitives shared by harness
// adapters so config handling and cross-platform command rendering stay uniform.

export interface ParsedJsoncResult {
  ok: boolean;
  value?: Record<string, unknown>;
  error?: string;
}

// Strip JSONC line/block comments and trailing commas without mangling string
// literals, then parse and verify the root is a plain JSON object.
export function stripJsoncComments(text: string): string {
  let out = "";
  let inString = false;
  let escaped = false;
  let i = 0;
  while (i < text.length) {
    const ch = text[i]!;
    const next = text[i + 1];
    if (inString) {
      out += ch;
      if (escaped) {
        escaped = false;
      } else if (ch === "\\") {
        escaped = true;
      } else if (ch === '"') {
        inString = false;
      }
      i++;
      continue;
    }
    if (ch === '"') {
      inString = true;
      out += ch;
      i++;
      continue;
    }
    if (ch === "/" && next === "/") {
      i += 2;
      while (i < text.length && text[i] !== "\n") i++;
      continue;
    }
    if (ch === "/" && next === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) i++;
      i += 2;
      continue;
    }
    out += ch;
    i++;
  }
  return stripTrailingCommas(out);
}

// Drop a comma whose next non-whitespace character is `}` or `]`, but only
// outside string literals, so values such as "echo ,}" stay unchanged.
function stripTrailingCommas(text: string): string {
  let out = "";
  let inString = false;
  let escaped = false;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i]!;
    if (inString) {
      out += ch;
      if (escaped) {
        escaped = false;
      } else if (ch === "\\") {
        escaped = true;
      } else if (ch === '"') {
        inString = false;
      }
      continue;
    }
    if (ch === '"') {
      inString = true;
    } else if (ch === ",") {
      let j = i + 1;
      while (j < text.length && /\s/.test(text[j]!)) j++;
      if (text[j] === "}" || text[j] === "]") continue;
    }
    out += ch;
  }
  return out;
}

export function parseJsoncObject(text: string): ParsedJsoncResult {
  const trimmed = text.trim();
  if (!trimmed) return { ok: true, value: {} };
  try {
    const parsed: unknown = JSON.parse(stripJsoncComments(trimmed));
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      return { ok: false, error: "root JSON value must be an object" };
    }
    return { ok: true, value: parsed as Record<string, unknown> };
  } catch (error) {
    return { ok: false, error: error instanceof Error ? error.message : String(error) };
  }
}

// Read a column-0 top-level YAML scalar (never matching indented nested keys).
// Skips leading YAML directives (%) and document markers (---).
export function readTopLevelYamlScalar(text: string, key: string): string | undefined {
  const escaped = key.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const pattern = new RegExp(`^${escaped}[ \\t]*:[ \\t]*(.*)$`);
  let inDoc = false;
  for (const rawLine of text.split(/\r?\n/)) {
    if (!inDoc) {
      if (/^\s*(?:#.*)?$/.test(rawLine) || /^%/.test(rawLine)) continue;
      if (/^---(?:\s|$)/.test(rawLine)) {
        inDoc = true;
        continue;
      }
      inDoc = true;
    }
    if (/^\.\.\.(?:\s|$)/.test(rawLine)) break;
    const match = rawLine.match(pattern);
    if (!match) continue;
    const rest = match[1]!.trim();
    if (!rest || rest.startsWith("#")) return undefined;
    if (rest.startsWith('"') || rest.startsWith("'")) {
      const quote = rest[0]!;
      const end = rest.indexOf(quote, 1);
      if (end > 0) return rest.slice(1, end);
    }
    const stripped = rest.replace(/[ \t]+#.*$/, "").trim();
    return stripped || undefined;
  }
  return undefined;
}

// Detect a column-0 top-level YAML key in either block or flow style
// (e.g. `mcp_servers:` or `mcp_servers: {}` or `mcp_servers: { caveman: ... }`).
export function hasTopLevelYamlKey(text: string, key: string): boolean {
  const escaped = key.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const pattern = new RegExp(`^${escaped}[ \\t]*:(?:[ \\t]|$)`);
  for (const rawLine of text.split(/\r?\n/)) {
    if (pattern.test(rawLine)) return true;
  }
  return false;
}

// Basic structural sanity check for YAML config overlays without external deps:
// rejects tabs used for indentation and unbalanced flow braces/brackets outside quotes.
export function validateYamlStructure(text: string): { ok: boolean; errors: string[] } {
  const errors: string[] = [];
  const lines = text.split(/\r?\n/);
  let braceDepth = 0;
  let bracketDepth = 0;
  for (let idx = 0; idx < lines.length; idx++) {
    const line = lines[idx]!;
    if (/^\s*#/.test(line)) continue;
    if (/^ *\t/.test(line)) {
      errors.push(`line ${idx + 1}: tab indentation is invalid in YAML`);
    }
    let quote: string | null = null;
    for (let i = 0; i < line.length; i++) {
      const ch = line[i]!;
      if (quote) {
        if (ch === "\\" && quote === '"') {
          i++;
        } else if (ch === quote) {
          quote = null;
        }
        continue;
      }
      if (ch === "#") break;
      if (ch === '"' || ch === "'") {
        quote = ch;
        continue;
      }
      if (ch === "{") braceDepth++;
      else if (ch === "}") braceDepth--;
      else if (ch === "[") bracketDepth++;
      else if (ch === "]") bracketDepth--;
      if (braceDepth < 0 || bracketDepth < 0) {
        errors.push(`line ${idx + 1}: unexpected closing '${ch}'`);
        braceDepth = Math.max(0, braceDepth);
        bracketDepth = Math.max(0, bracketDepth);
      }
    }
  }
  if (braceDepth !== 0) errors.push("unbalanced '{' in YAML flow mapping");
  if (bracketDepth !== 0) errors.push("unbalanced '[' in YAML flow sequence");
  return { ok: errors.length === 0, errors };
}

// Render an argv array as a shell-safe command line for POSIX sh or PowerShell.
// Rejects NUL bytes and embedded newlines so generated snippets cannot inject commands.
export function formatShellInvocation(
  argv: readonly string[],
  platform: NodeJS.Platform = process.platform,
): string {
  if (argv.length === 0) throw new Error("formatShellInvocation requires at least one argument");
  for (const arg of argv) {
    if (/[\u0000\r\n]/.test(arg)) {
      throw new Error("shell invocation arguments must not contain NUL or newline characters");
    }
  }
  if (platform === "win32") {
    const quotePs = (value: string) => `'${value.replace(/'/g, "''")}'`;
    return `& ${argv.map(quotePs).join(" ")}`;
  }
  const quotePosix = (value: string) => {
    if (/^[A-Za-z0-9_./:=+-]+$/.test(value)) return value;
    return `'${value.replace(/'/g, `'\\''`)}'`;
  };
  return argv.map(quotePosix).join(" ");
}
