package engine

import "strings"

// NormalizeRecoveryHandle accepts every form of a recovery reference this
// stack has ever shown an agent. An agent copies what it sees, and a form that
// does not resolve turns one recovery into a storm.
//
//   - `ccr_…` — the bare handle Compress returns.
//   - `<<ccr:ccr_…>>` — the marker embedded in compressed content.
//   - `ccr:ccr_…` — the same, half-stripped.
//   - `ccr://…` — the native runtime's tool-output mask (`full: ccr://<id>`).
//
// The MCP caveman_retrieve tool already normalized these; the CLI and
// caveman-engine retrieve path did not (issue #1626).
func NormalizeRecoveryHandle(handle string) string {
	handle = strings.TrimSpace(handle)
	if strings.HasPrefix(handle, "<<") && strings.HasSuffix(handle, ">>") {
		handle = strings.TrimSuffix(strings.TrimPrefix(handle, "<<"), ">>")
		handle = strings.TrimSpace(handle)
	}
	if rest, ok := strings.CutPrefix(handle, "ccr://"); ok {
		return strings.Trim(strings.TrimSpace(rest), "/")
	}
	if rest, ok := strings.CutPrefix(handle, "ccr:"); ok {
		return strings.TrimSpace(rest)
	}
	return handle
}
