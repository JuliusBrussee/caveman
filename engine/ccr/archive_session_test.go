package ccr_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
)

func TestArchiveSessionObjectsArchivesPastListLimit(t *testing.T) {
	s, err := ccr.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const total = 10005
	created := time.Now().UTC()
	ids := make([]string, 0, total)
	for i := 0; i < total; i++ {
		id, err := s.PutObject(ccr.Object{
			Type:      ccr.ObjectFileObservation,
			Source:    "archive-limit",
			CreatedAt: created.Add(time.Duration(i) * time.Nanosecond),
			SessionID: "big-session",
			Data:      []byte(fmt.Sprintf("x%d", i)),
		})
		if err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	otherID, err := s.PutObject(ccr.Object{
		Type:      ccr.ObjectFileObservation,
		Source:    "archive-limit",
		CreatedAt: created,
		SessionID: "other-session",
		Data:      []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}

	n, err := s.ArchiveSessionObjects("big-session")
	if err != nil {
		t.Fatal(err)
	}
	if n != total {
		t.Fatalf("archived %d objects; want %d", n, total)
	}
	if again, err := s.ArchiveSessionObjects("big-session"); err != nil || again != 0 {
		t.Fatalf("second archive = (%d, %v); want (0, nil)", again, err)
	}
	for _, id := range []string{ids[0], ids[total/2], ids[total-1]} {
		obj, err := s.GetObject(id)
		if err != nil {
			t.Fatal(err)
		}
		if obj.Lifecycle != ccr.LifecycleArchived {
			t.Fatalf("object %s lifecycle = %q; want archived", id, obj.Lifecycle)
		}
	}
	other, err := s.GetObject(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if other.Lifecycle == ccr.LifecycleArchived {
		t.Fatal("unrelated session object was archived")
	}
}
