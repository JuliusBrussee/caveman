package engine_test

import (
	"bytes"
	"testing"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func TestNormalizeRecoveryHandle(t *testing.T) {
	const id = "ccr_obj_7fe48ccf7d52c14441aeb55de077d0ec"
	for _, tc := range []struct{ in, want string }{
		{id, id},
		{"  " + id + "  ", id},
		{"ccr://" + id, id},
		{"ccr://" + id + "/", id},
		{"ccr:" + id, id},
		{"<<ccr:" + id + ">>", id},
		{"<<  ccr://" + id + "  >>", id},
	} {
		if got := engine.NormalizeRecoveryHandle(tc.in); got != tc.want {
			t.Errorf("NormalizeRecoveryHandle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRetrieveAcceptsPrefixedHandles(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	payload := []byte("byte-exact original for #1626")
	id, err := store.Put(ccr.Recovery{Original: payload, ContentType: "text"})
	if err != nil {
		t.Fatal(err)
	}
	eng := engine.New(store, nil)
	for _, form := range []string{id, "ccr://" + id, "ccr:" + id, "<<ccr:" + id + ">>"} {
		got, err := eng.Retrieve(form)
		if err != nil {
			t.Fatalf("Retrieve(%q): %v", form, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("Retrieve(%q) = %q, want original payload", form, got)
		}
	}
}
