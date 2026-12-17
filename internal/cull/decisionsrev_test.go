package cull

import (
	"testing"
	"time"
)

// A client holding the current revision gets no map back; any decision change
// — set, clear, a bulk set, a sync pull — hands it a new revision and the map.
func TestDecisionsSinceSkipsUnchanged(t *testing.T) {
	a := clearKeepsApp(t, "151_FUJI/DSCF0001", "151_FUJI/DSCF0002")
	s := a.session

	d, rev := s.DecisionsSince("")
	if d == nil || len(d) != 0 {
		t.Fatalf("first read = %v, want an empty map", d)
	}
	if d, again := s.DecisionsSince(rev); d != nil || again != rev {
		t.Fatalf("unchanged read = %v at %q, want nil at %q", d, again, rev)
	}

	steps := []struct {
		name string
		do   func()
		want map[string]string
	}{
		{"keep", func() { s.SetDecision("151_FUJI/DSCF0001", "keep") },
			map[string]string{"151_FUJI/DSCF0001": "keep"}},
		{"bulk reject", func() { s.SetDecisions([]string{"151_FUJI/DSCF0001", "151_FUJI/DSCF0002"}, "reject") },
			map[string]string{"151_FUJI/DSCF0001": "reject", "151_FUJI/DSCF0002": "reject"}},
		{"clear", func() { s.SetDecision("151_FUJI/DSCF0002", "") },
			map[string]string{"151_FUJI/DSCF0001": "reject"}},
	}
	for _, st := range steps {
		st.do()
		d, next := s.DecisionsSince(rev)
		if next == rev {
			t.Fatalf("%s: revision stayed %q", st.name, rev)
		}
		if len(d) != len(st.want) {
			t.Fatalf("%s: map = %v, want %v", st.name, d, st.want)
		}
		for k, v := range st.want {
			if d[k] != v {
				t.Fatalf("%s: map = %v, want %v", st.name, d, st.want)
			}
		}
		rev = next
	}

	// A token from another Session — an engine restart — never matches, even
	// at the same count of changes.
	other := clearKeepsApp(t, "151_FUJI/DSCF0001")
	time.Sleep(time.Microsecond)
	if _, r := other.session.DecisionsSince(""); r == rev {
		t.Fatalf("two sessions share revision %q", r)
	}
}

// The counts and the import queue are worked out once per revision, and a
// decision or an import marker makes them be worked out again.
func TestDerivedFollowRevision(t *testing.T) {
	a := clearKeepsApp(t, "151_FUJI/DSCF0001", "151_FUJI/DSCF0002", "151_FUJI/DSCF0003")
	a.catalog.Canonical = map[string]string{}
	for _, s := range a.catalog.Shots {
		s.Files = map[string]string{"JPG": s.ID + ".JPG"}
		a.catalog.Canonical[s.ID] = "ck:" + s.ID
	}

	if c := a.counts(); c["undecided"] != 3 {
		t.Fatalf("counts = %v", c)
	}
	a.SetDecision("151_FUJI/DSCF0001", "keep")
	a.SetDecision("151_FUJI/DSCF0002", "keep")
	if c := a.counts(); c["keep"] != 2 || c["undecided"] != 1 {
		t.Fatalf("counts after two keeps = %v", c)
	}
	if n, skipped := a.PendingImport(false); n != 2 || skipped != 0 {
		t.Fatalf("pending = %d (%d skipped), want 2", n, skipped)
	}

	if err := a.session.MarkImported([]string{"ck:151_FUJI/DSCF0001"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, skipped := a.PendingImport(false); n != 1 || skipped != 1 {
		t.Fatalf("pending after import = %d (%d skipped), want 1 (1)", n, skipped)
	}
	if n, _ := a.PendingImport(true); n != 2 {
		t.Fatalf("pending including imported = %d, want 2", n)
	}
	if _, err := a.session.ClearImported(); err != nil {
		t.Fatal(err)
	}
	if n, skipped := a.PendingImport(false); n != 2 || skipped != 0 {
		t.Fatalf("pending after clearing imported = %d (%d skipped), want 2", n, skipped)
	}
}
