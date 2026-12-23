package engine

import (
	"bytes"
	"unicode"
)

// Coding agents wrap file references handed to the model: pi turns a @file
// argument into `<file name="...">…</file>`, and other agents use the same
// single-element wrapper convention. That wrapper is presentation, not content —
// the same way a read tool's line-number gutter is (see listing.go). Left in
// place it defeats Detect on the way in: the payload no longer starts with its
// real first bytes, so source never parses and JSON never validates; both fall
// through to `text` and compress nothing.
//
// Unwrapping belongs here rather than inside a compressor, for the same reason
// the listing gutter lives here: the wrapper is orthogonal to content type, and
// each compressor has to be routed on what the content actually is.
type fileWrapper struct {
	prefix  []byte
	suffix  []byte
	present bool
}

// unwrapFileWrapper separates a single whole-content `<file …>…</file>` wrapper
// from the content it decorates. It is deliberately conservative: it requires
// the wrapper to be the outermost element, to open with the literal `<file` tag
// (attributes allowed), to close with exactly one `</file>` at the end, and to
// contain non-whitespace content. Anything else returns the input unchanged and
// a no-op wrapper, so callers need no branches.
func unwrapFileWrapper(input []byte) ([]byte, fileWrapper) {
	leftTrimmed := bytes.TrimLeftFunc(input, unicode.IsSpace)
	start := len(input) - len(leftTrimmed)
	// Derive end from leftTrimmed, not from input: when the whole input is
	// whitespace, TrimRightFunc(input) is empty so end would be 0 while start
	// is len(input), and input[start:end] panics. Trimming the already
	// left-trimmed slice gives the same end otherwise, and start <= end here
	// by construction.
	end := start + len(bytes.TrimRightFunc(leftTrimmed, unicode.IsSpace))
	trimmed := input[start:end]
	if len(trimmed) < 9 {
		return input, fileWrapper{}
	}
	if !bytes.HasPrefix(trimmed, []byte("<file")) {
		return input, fileWrapper{}
	}
	switch trimmed[5] {
	case ' ', '\t', '>':
	default:
		return input, fileWrapper{}
	}
	if !bytes.HasSuffix(trimmed, []byte("</file>")) {
		return input, fileWrapper{}
	}
	// Exactly one opening and one closing tag: a stray "<file" inside a string
	// literal or a nested element means this is not a plain wrapper, and the
	// original bytes win.
	if bytes.Count(trimmed, []byte("<file")) != 1 || bytes.Count(trimmed, []byte("</file>")) != 1 {
		return input, fileWrapper{}
	}
	openEnd := fileOpeningTagEnd(trimmed)
	closeStart := len(trimmed) - len("</file>")
	// An unterminated open tag makes fileOpeningTagEnd walk into the closing
	// tag's own `>`; that is not a wrapper, and slicing on it would panic.
	if openEnd < 0 || openEnd+1 > closeStart {
		return input, fileWrapper{}
	}
	innerEnd := pullOpenCodeTrailingFooter(trimmed, openEnd+1, closeStart)
	inner := trimmed[openEnd+1 : innerEnd]
	if len(bytes.TrimSpace(inner)) == 0 {
		return input, fileWrapper{}
	}
	return inner, fileWrapper{
		prefix:  input[:start+openEnd+1],
		suffix:  input[start+innerEnd:],
		present: true,
	}
}

// fileOpeningTagEnd finds the closing angle bracket without mistaking one in
// a quoted attribute value for the end of the tag. An unterminated quote makes
// the wrapper invalid and leaves the original untouched.
func fileOpeningTagEnd(input []byte) int {
	var quote byte
	for i := len("<file"); i < len(input); i++ {
		switch input[i] {
		case '\'', '"':
			if quote == 0 {
				quote = input[i]
			} else if quote == input[i] {
				quote = 0
			}
		case '>':
			if quote == 0 {
				return i
			}
		}
	}
	return -1
}

// rewrap puts the wrapper back on compressed output so the model still sees the
// file reference the agent supplied, now wrapping the compressed bytes.
func (w fileWrapper) rewrap(out []byte) []byte {
	if !w.present {
		return out
	}
	var b bytes.Buffer
	b.Grow(len(w.prefix) + len(out) + len(w.suffix))
	b.Write(w.prefix)
	b.Write(out)
	b.Write(w.suffix)
	return b.Bytes()
}

type inputWrapper interface {
	rewrap([]byte) []byte
}

type inputWrappers []inputWrapper

// unwrapFetchedWebContent separates Claude Code's WebFetch envelope
// (`Fetched https://...\n<fetched-web-content>\n...\n</fetched-web-content>`)
// from the fetched payload so Detect classifies the underlying source, JSON,
// HTML, or text accurately and rewrap restores the exact envelope. Also
// handles truncated WebFetch outputs that open with a `Fetched http(s)://...`
// header line + `<fetched-web-content>` and were cut before the closing tag.
func unwrapFetchedWebContent(input []byte) ([]byte, fileWrapper) {
	const (
		openTag  = "<fetched-web-content>"
		closeTag = "</fetched-web-content>"
	)
	if !bytes.Contains(input, []byte(openTag)) {
		return input, fileWrapper{}
	}
	if bytes.Count(input, []byte(openTag)) != 1 {
		return input, fileWrapper{}
	}
	openIdx := bytes.Index(input, []byte(openTag))
	// Prefix before <fetched-web-content> must be either empty/whitespace or
	// a single `Fetched http(s)://...` header line.
	head := bytes.TrimSpace(input[:openIdx])
	hasFetchedHeader := false
	if len(head) > 0 {
		if bytes.ContainsRune(head, '\n') {
			return input, fileWrapper{}
		}
		if !bytes.HasPrefix(head, []byte("Fetched https://")) && !bytes.HasPrefix(head, []byte("Fetched http://")) {
			return input, fileWrapper{}
		}
		hasFetchedHeader = true
	}
	innerStart := openIdx + len(openTag)
	if innerStart < len(input) && input[innerStart] == '\n' {
		innerStart++
	}
	closeCount := bytes.Count(input, []byte(closeTag))
	var closeIdx int
	switch closeCount {
	case 1:
		closeIdx = bytes.Index(input, []byte(closeTag))
		if closeIdx <= openIdx+len(openTag) {
			return input, fileWrapper{}
		}
		// Suffix after </fetched-web-content> must be whitespace only.
		if len(bytes.TrimSpace(input[closeIdx+len(closeTag):])) != 0 {
			return input, fileWrapper{}
		}
	case 0:
		// Allow missing closing tag ONLY when anchored by the explicit
		// `Fetched http(s)://...` WebFetch header (truncated payload).
		if !hasFetchedHeader {
			return input, fileWrapper{}
		}
		closeIdx = len(input)
	default:
		return input, fileWrapper{}
	}
	if innerStart >= closeIdx {
		return input, fileWrapper{}
	}
	inner := input[innerStart:closeIdx]
	if len(bytes.TrimSpace(inner)) == 0 {
		return input, fileWrapper{}
	}
	return inner, fileWrapper{
		prefix:  input[:innerStart],
		suffix:  input[closeIdx:],
		present: true,
	}
}

// unwrapUTF8BOM separates a leading UTF-8 byte order mark. Windows editors and
// PowerShell's UTF8 encoding write one, and like a wrapper it sits in front of
// the real first byte: JSON never validates and the payload falls to `text`.
// rewrap puts it back so the output keeps the bytes the file started with.
func unwrapUTF8BOM(input []byte) ([]byte, fileWrapper) {
	bom := []byte("\xef\xbb\xbf")
	if !bytes.HasPrefix(input, bom) {
		return input, fileWrapper{}
	}
	return input[len(bom):], fileWrapper{prefix: input[:len(bom)], present: true}
}

// unwrapInput removes supported presentation wrappers in outer-to-inner order.
// Six layers cover known agent compositions (e.g. Claude <system-reminder>
// around a line-numbered listing or <file>, Codex exec_command around a listing
// or test report, OpenCode <path><content> around a listing) while bounding
// repeated scans of attacker-controlled input. rewrap applies them in reverse
// order.
func unwrapInput(input []byte) ([]byte, inputWrappers) {
	body := input
	wrappers := make(inputWrappers, 0, 3)
	for range 6 {
		if inner, wrapper := unwrapUTF8BOM(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapClaudeSystemReminder(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapCodexExec(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapCodexTextExec(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapHermesToolJSON(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapFetchedWebContent(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapOpenCodeRead(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapListing(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		if inner, wrapper := unwrapFileWrapper(body); wrapper.present {
			body = inner
			wrappers = append(wrappers, wrapper)
			continue
		}
		break
	}
	return body, wrappers
}

func (w inputWrappers) rewrap(out []byte) []byte {
	for i := len(w) - 1; i >= 0; i-- {
		out = w[i].rewrap(out)
	}
	return out
}
