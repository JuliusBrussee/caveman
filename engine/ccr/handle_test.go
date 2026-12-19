package ccr

import "testing"

func TestNormalizeHandle(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"bare blob handle", "ccr_0123456789abcdef0123456789abcdef", "ccr_0123456789abcdef0123456789abcdef"},
		{"bare object id", "ccr_obj_0123456789abcdef0123456789abcdef", "ccr_obj_0123456789abcdef0123456789abcdef"},
		{"surrounding whitespace", "  ccr_abc  ", "ccr_abc"},
		{"embedded marker", "<<ccr:ccr_abc>>", "ccr_abc"},
		{"marker with whitespace", " <<ccr:ccr_abc>> ", "ccr_abc"},
		{"half-stripped prefix", "ccr:ccr_abc", "ccr_abc"},
		{"native pointer", "ccr://ccr_obj_abc", "ccr_obj_abc"},
		{"native pointer with trailing slash", "ccr://ccr_obj_abc/", "ccr_obj_abc"},
		{"marker around a native pointer", "<<ccr://ccr_obj_abc>>", "ccr_obj_abc"},
		{"empty", "", ""},
		{"pointer with no id", "ccr://", ""},
		{"unknown text is unchanged", "not-a-handle", "not-a-handle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeHandle(tc.in); got != tc.want {
				t.Fatalf("NormalizeHandle(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
