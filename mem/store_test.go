package mem

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(Options{InMemory: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRememberIsIdempotentAndDurable(t *testing.T) {
	s := newStore(t)
	m1, err := s.Remember("the deploy key lives in vault under ops/deploy")
	if err != nil {
		t.Fatalf("remember: %v", err)
	}
	m2, err := s.Remember("the deploy key lives in vault under ops/deploy")
	if err != nil {
		t.Fatalf("remember again: %v", err)
	}
	if m1.ID != m2.ID {
		t.Errorf("identical text must yield the same id: %s vs %s", m1.ID, m2.ID)
	}
	if m1.CreatedAt != m2.CreatedAt {
		t.Errorf("repeat remember must keep the original created_at")
	}
}

func TestRememberRejectsExpiredHistoricalTextInsteadOfReportingFalseSuccess(t *testing.T) {
	s := newStore(t)
	old, err := s.Remember("deployment region is eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Supersede(old.ID, "deployment region is eu-central-1"); err != nil {
		t.Fatal(err)
	}

	remembered, err := s.Remember(old.Text)
	if err == nil || !strings.Contains(err.Error(), "expired historical version") {
		t.Fatalf("re-remember expired memory = %+v, %v; want explicit lifecycle error", remembered, err)
	}
	hits, err := s.Recall("eu-west-1 deployment region", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.ID == old.ID {
			t.Fatalf("rejected re-remember resurrected expired memory: %+v", hits)
		}
	}
}

func TestRememberRejectsEmpty(t *testing.T) {
	s := newStore(t)
	if _, err := s.Remember("   "); err == nil {
		t.Fatal("expected an error remembering empty text")
	}
}

func TestCount(t *testing.T) {
	s := newStore(t)
	if got, err := s.Count(); err != nil || got != 0 {
		t.Fatalf("empty Count() = %d, %v; want 0, nil", got, err)
	}
	if _, err := s.Remember("first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remember("second"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remember("first"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Count(); err != nil || got != 2 {
		t.Fatalf("Count() = %d, %v; want 2, nil", got, err)
	}
}

func TestListNewestFirstExcludesSupersededAndHonorsLimit(t *testing.T) {
	s := newStore(t)
	empty, err := s.List(0)
	if err != nil {
		t.Fatalf("empty List: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty List = %#v, want non-nil empty slice", empty)
	}

	first, err := s.Remember("the deploy key lives in vault under ops/deploy")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Remember("the staging cluster runs in eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	third, err := s.Remember("favourite pizza topping is mushroom and basil")
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := s.Supersede(second.ID, "the staging cluster runs in eu-central-1")
	if err != nil {
		t.Fatal(err)
	}

	all, err := s.List(0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("List returned %d memories, want 3 current ones: %+v", len(all), all)
	}
	wantOrder := []string{replacement.ID, third.ID, first.ID}
	for i, want := range wantOrder {
		if all[i].ID != want {
			t.Errorf("List[%d].ID = %s, want %s (newest first)", i, all[i].ID, want)
		}
		if all[i].ValidUntil != nil {
			t.Errorf("List[%d] returned a superseded memory: %+v", i, all[i])
		}
		if all[i].ID == second.ID {
			t.Errorf("List returned the expired memory %s", second.ID)
		}
	}
	if all[0].Text != replacement.Text {
		t.Errorf("List[0].Text = %q, want replacement text %q", all[0].Text, replacement.Text)
	}

	limited, err := s.List(2)
	if err != nil {
		t.Fatalf("limited list: %v", err)
	}
	if len(limited) != 2 || limited[0].ID != replacement.ID || limited[1].ID != third.ID {
		t.Fatalf("List(2) = %+v, want newest two [%s %s]", limited, replacement.ID, third.ID)
	}

	// A zero or negative limit is the bounded default, never an unbounded dump.
	for i := 0; i < DefaultListLimit+2; i++ {
		if _, err := s.Remember(fmt.Sprintf("bulk note %03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	bounded, err := s.List(0)
	if err != nil {
		t.Fatalf("default list: %v", err)
	}
	if len(bounded) != DefaultListLimit {
		t.Errorf("List(0) returned %d memories, want DefaultListLimit %d", len(bounded), DefaultListLimit)
	}
	if negative, err := s.List(-5); err != nil || len(negative) != DefaultListLimit {
		t.Errorf("List(-5) = %d memories, %v; want DefaultListLimit %d", len(negative), err, DefaultListLimit)
	}
	// 3 facts were current before the bulk inserts, plus DefaultListLimit+2.
	everything, err := s.List(DefaultListLimit + 10)
	if err != nil || len(everything) != DefaultListLimit+5 {
		t.Errorf("List(DefaultListLimit+10) = %d memories, %v; want %d", len(everything), err, DefaultListLimit+5)
	}
}

func TestRecallReturnsRelevantAboveThreshold(t *testing.T) {
	s := newStore(t)
	s.Remember("kubernetes ingress is configured with nginx and cert-manager")
	s.Remember("the quarterly budget review happens every march")
	s.Remember("favourite pizza topping is mushroom and basil")

	hits, err := s.Recall("how is kubernetes ingress configured", RecallOptions{})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one hit for a strongly matching query")
	}
	if !strings.Contains(hits[0].Text, "kubernetes") {
		t.Errorf("top hit should be the kubernetes memory, got %q", hits[0].Text)
	}
	if hits[0].Basis != "inferred" {
		t.Errorf("basis = %q, want inferred", hits[0].Basis)
	}
	if hits[0].Score <= 0 {
		t.Errorf("a hit must carry a positive score, got %v", hits[0].Score)
	}
}

func TestRecallFailsTowardNothing(t *testing.T) {
	s := newStore(t)
	s.Remember("kubernetes ingress is configured with nginx")
	s.Remember("the quarterly budget review happens every march")

	// A query with zero term overlap must recall nothing — never a guess.
	hits, err := s.Recall("photosynthesis chlorophyll wavelength", RecallOptions{})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("off-topic query must recall nothing, got %d hits", len(hits))
	}
}

func TestRecallThresholdGates(t *testing.T) {
	s := newStore(t)
	s.Remember("kubernetes ingress is configured with nginx")

	// An impossibly high threshold filters even a real match (fail toward nothing).
	hits, err := s.Recall("kubernetes ingress", RecallOptions{Threshold: 1000})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("high threshold must gate all hits, got %d", len(hits))
	}
}

func TestRecallByteSafeRoundTrip(t *testing.T) {
	s := newStore(t)
	// A repetitive JSON memory compresses (S4) and yields a recovery handle.
	big := `{"runbook":[` + strings.Repeat(`{"step":"restart","svc":"api"},`, 40) + `{"step":"restart","svc":"api"}]}`
	m, err := s.Remember(big)
	if err != nil {
		t.Fatalf("remember: %v", err)
	}
	hits, err := s.Recall("runbook restart api step", RecallOptions{})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	var hit *Hit
	for i := range hits {
		if hits[i].ID == m.ID {
			hit = &hits[i]
		}
	}
	if hit == nil {
		t.Fatal("expected the runbook memory in the recall")
	}
	if hit.RecoveryHandle == "" {
		t.Fatalf("a compressible memory should expose a recovery handle (ratio note: tokens_added=%d)", hit.TokensAdded)
	}
	original, err := s.Recover(hit.RecoveryHandle)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if string(original) != big {
		t.Error("recovered memory is not byte-identical to the original")
	}
}

func TestForget(t *testing.T) {
	s := newStore(t)
	m, _ := s.Remember("ephemeral note about the staging cluster")
	ok, err := s.Forget(m.ID)
	if err != nil || !ok {
		t.Fatalf("forget should remove the memory: ok=%v err=%v", ok, err)
	}
	again, _ := s.Forget(m.ID)
	if again {
		t.Error("forgetting an absent id must report false")
	}
	hits, _ := s.Recall("staging cluster note", RecallOptions{})
	if len(hits) != 0 {
		t.Error("a forgotten memory must not be recalled")
	}
}

func TestForgetRepairsHistoryWithoutResurrectingExpiredMemory(t *testing.T) {
	s := newStore(t)
	first, _ := s.Remember("service region version one")
	middle, err := s.Supersede(first.ID, "service region version two")
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Supersede(middle.ID, "service region version three")
	if err != nil {
		t.Fatal(err)
	}

	if ok, err := s.Forget(middle.ID); err != nil || !ok {
		t.Fatalf("forget middle: ok=%v err=%v", ok, err)
	}
	history, err := s.History(current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != first.ID || history[1].ID != current.ID {
		t.Fatalf("repaired history = %+v", history)
	}
	if history[0].SupersededBy != current.ID || history[1].Supersedes != first.ID {
		t.Fatalf("neighbors were not relinked: %+v", history)
	}

	if ok, err := s.Forget(current.ID); err != nil || !ok {
		t.Fatalf("forget current: ok=%v err=%v", ok, err)
	}
	if count, err := s.Count(); err != nil || count != 0 {
		t.Fatalf("forget current must not resurrect predecessor: count=%d err=%v", count, err)
	}
	history, err = s.History(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].ID != first.ID || history[0].ValidUntil == nil {
		t.Fatalf("expired predecessor changed after forgetting current: %+v", history)
	}
}

func TestSupersedeExpiresOldMemoryAndRecallUsesCurrentVersion(t *testing.T) {
	s := newStore(t)
	old, err := s.Remember("deployment region is eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Supersede(old.ID, "deployment region is eu-central-1")
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if current.Supersedes != old.ID {
		t.Fatalf("replacement lineage = %+v, want supersedes %s", current, old.ID)
	}
	if count, err := s.Count(); err != nil || count != 1 {
		t.Fatalf("current Count() = %d, %v; want 1, nil", count, err)
	}

	oldHits, err := s.Recall("eu-west-1 deployment region", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range oldHits {
		if hit.ID == old.ID {
			t.Fatalf("superseded memory must not be recalled, got %+v", oldHits)
		}
	}
	newHits, err := s.Recall("eu-central-1 deployment region", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(newHits) != 1 || newHits[0].ID != current.ID {
		t.Fatalf("current memory recall = %+v, want %s", newHits, current.ID)
	}

	history, err := s.History(old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != old.ID || history[1].ID != current.ID {
		t.Fatalf("history from old = %+v", history)
	}
	if history[0].ValidUntil == nil || history[0].SupersededBy != current.ID {
		t.Fatalf("old version was not expired: %+v", history[0])
	}
	history, err = s.History(current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != old.ID || history[1].ID != current.ID {
		t.Fatalf("history from current = %+v", history)
	}
}

func TestSupersedeFailsClosedWithoutCorruptingLineage(t *testing.T) {
	s := newStore(t)
	old, _ := s.Remember("database host is db-old.internal")
	current, err := s.Supersede(old.ID, "database host is db-new.internal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Supersede(old.ID, "database host is db-third.internal"); err == nil {
		t.Fatal("expired memory must not be superseded again")
	}
	if _, err := s.Supersede(current.ID, current.Text); err == nil {
		t.Fatal("identical replacement must be rejected")
	}
	history, err := s.History(current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 {
		t.Fatalf("failed supersedes changed lineage: %+v", history)
	}
}

func TestSupersedeRejectsOversizedReplacementWithoutExpiringCurrent(t *testing.T) {
	s := newStore(t)
	current, err := s.Remember("database host is db-current.internal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Supersede(current.ID, strings.Repeat("x", MaxMemoryBytes+1)); !errors.Is(err, ErrMemoryTooLarge) {
		t.Fatalf("oversized supersede error = %v, want ErrMemoryTooLarge", err)
	}
	stored, err := s.memoryByID(current.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ValidUntil != nil || stored.SupersededBy != "" {
		t.Fatalf("rejected replacement expired current memory: %+v", stored)
	}
	if count, err := s.Count(); err != nil || count != 1 {
		t.Fatalf("current count after rejected replacement = %d, %v; want 1, nil", count, err)
	}
}

func TestOpenMigratesLegacyMemorySchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mem.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		CREATE TABLE memories (
		  id TEXT PRIMARY KEY,
		  text TEXT NOT NULL,
		  created_at TEXT NOT NULL
		);
		INSERT INTO memories (id, text, created_at)
		VALUES ('mem_legacy', 'legacy deployment fact', '2026-01-02T03:04:05Z');
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	defer s.Close()
	history, err := s.History("mem_legacy")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].ValidFrom != "2026-01-02T03:04:05Z" || history[0].ValidUntil != nil {
		t.Fatalf("legacy memory migration = %+v", history)
	}
	hits, err := s.Recall("legacy deployment fact", RecallOptions{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("migrated memory recall = %+v, %v", hits, err)
	}
}

func TestRememberStaysIdempotentForARevertedFact(t *testing.T) {
	s := newStore(t)
	a, _ := s.Remember("database host is db-a.internal")
	b, err := s.Supersede(a.ID, "database host is db-b.internal")
	if err != nil {
		t.Fatal(err)
	}
	reverted, err := s.Supersede(b.ID, a.Text)
	if err != nil {
		t.Fatal(err)
	}
	// memID(a.Text) names a's expired row, but the identical text is current
	// again under reverted.ID, so remembering it must return that row rather
	// than claim the fact exists only as history.
	got, err := s.Remember(a.Text)
	if err != nil {
		t.Fatalf("remember a reverted, currently-stored fact: %v", err)
	}
	if got.ID != reverted.ID || got.ValidUntil != nil {
		t.Fatalf("remember returned %+v, want the current row %s", got, reverted.ID)
	}
	// The expired row stays expired: nothing was revived, and recall still
	// returns exactly one version.
	hits, err := s.Recall("database host", RecallOptions{})
	if err != nil || len(hits) != 1 || hits[0].ID != reverted.ID {
		t.Fatalf("recall after remember = %+v, %v", hits, err)
	}
	history, err := s.History(reverted.ID)
	if err != nil || len(history) != 3 {
		t.Fatalf("history after remember = %+v, %v", history, err)
	}
	// A genuinely historical fact with no current copy is still refused.
	if _, err := s.Remember(b.Text); err == nil {
		t.Fatal("remembering a fact that exists only as history must still fail")
	}
}

func TestSupersedeCanRevertToAnEarlierValue(t *testing.T) {
	s := newStore(t)
	a, _ := s.Remember("database host is db-a.internal")
	b, err := s.Supersede(a.ID, "database host is db-b.internal")
	if err != nil {
		t.Fatal(err)
	}
	reverted, err := s.Supersede(b.ID, a.Text)
	if err != nil {
		t.Fatalf("revert to earlier value: %v", err)
	}
	if reverted.ID == a.ID || reverted.Text != a.Text || reverted.Supersedes != b.ID {
		t.Fatalf("revert = %+v, want a fresh id replacing %s", reverted, b.ID)
	}
	history, err := s.History(reverted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || history[0].ID != a.ID || history[1].ID != b.ID || history[2].ID != reverted.ID {
		t.Fatalf("history after revert = %+v", history)
	}
	hits, err := s.Recall("database host", RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != reverted.ID {
		t.Fatalf("recall after revert = %+v, want only the reverted version", hits)
	}
	// A second revert (A -> B again) must also work and stay linear.
	again, err := s.Supersede(reverted.ID, b.Text)
	if err != nil {
		t.Fatalf("second revert: %v", err)
	}
	if history, err = s.History(again.ID); err != nil || len(history) != 4 {
		t.Fatalf("history after second revert = %+v, err %v", history, err)
	}
}
