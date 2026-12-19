package ccr

import "strings"

// NormalizeHandle accepts every form of a recovery reference this stack has
// shown an agent, because an agent copies what it sees and a form that does
// not resolve turns one recovery into a storm.
//
//   - `ccr_...` - the bare handle Compress returns.
//   - `<<ccr:ccr_...>>` - the marker embedded in compressed content.
//   - `ccr:ccr_...` - the same, half-stripped.
//   - `ccr://...` - the native runtime's tool-output mask (`full: ccr://<id>`),
//     whose id is a typed OBJECT id rather than a blob handle. Engine.Retrieve
//     resolves both id spaces; this only has to hand it the id.
//
// A handle that is already bare comes back unchanged.
func NormalizeHandle(handle string) string {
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
