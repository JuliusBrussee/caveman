package engine_test

import (
	"bytes"
	"testing"

	"github.com/JuliusBrussee/caveman/engine"
	"github.com/JuliusBrussee/caveman/engine/ccr"
)

// An agent copies the reference exactly as the stack rendered it. Every form we
// show - bare handle, <<ccr:...>> marker, half-stripped ccr: prefix, ccr://
// pointer - must recover the same original, or the agent retries a dead handle.
func TestRetrieveAcceptsDisplayForms(t *testing.T) {
	e := newEngine(t)
	res, err := e.Compress([]byte(arrayJSON), engine.Options{Mode: engine.ModeCompress})
	if err != nil {
		t.Fatal(err)
	}
	if res.RecoveryHandle == "" {
		t.Fatal("expected a recovery handle")
	}
	for _, form := range []string{
		res.RecoveryHandle,
		"ccr:" + res.RecoveryHandle,
		"<<ccr:" + res.RecoveryHandle + ">>",
		"ccr://" + res.RecoveryHandle,
	} {
		got, err := e.Retrieve(form)
		if err != nil {
			t.Fatalf("Retrieve(%q): %v", form, err)
		}
		if !bytes.Equal(got, []byte(arrayJSON)) {
			t.Fatalf("Retrieve(%q) did not return the byte-exact original", form)
		}
	}
}

// The native runtime shows typed objects as ccr://<id>; that pointer has to
// reach the object table, not the blob table.
func TestRetrieveAcceptsNativeObjectPointer(t *testing.T) {
	store, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.PutObject(ccr.Object{
		Type:      ccr.ObjectCommandResult,
		SessionID: "display-form-session",
		Source:    "tool:display-form",
		Data:      []byte("object bytes"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := engine.New(store, nil).Retrieve("ccr://" + id)
	if err != nil {
		t.Fatalf("Retrieve(%q): %v", "ccr://"+id, err)
	}
	if string(got) != "object bytes" {
		t.Fatalf("retrieved %q, want the stored object bytes", got)
	}
}
