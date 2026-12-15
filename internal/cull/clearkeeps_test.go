package cull

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zack/fuji-tools/internal/photo"
)

// clearKeepsApp is an engine with a session and a catalog of the given shots
// and nothing else — enough for the decision endpoints.
func clearKeepsApp(t *testing.T, ids ...string) *App {
	t.Helper()
	s, err := loadSession(tmpSession(t))
	if err != nil {
		t.Fatal(err)
	}
	cat := &Catalog{Index: map[string]int{}}
	for i, id := range ids {
		cat.Shots = append(cat.Shots, &photo.Shot{ID: id})
		cat.Index[id] = i
	}
	return &App{session: s, catalog: cat, ready: true}
}

func post(t *testing.T, a *App, path, body string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("POST %s = %d: %s", path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("POST %s: %v in %q", path, err, rec.Body.String())
	}
	return out
}

// Clearing keeps takes every keep and nothing else, hands back exactly the
// shots it cleared, and an undo through /api/decisions puts them all back.
func TestClearKeepsAndUndo(t *testing.T) {
	a := clearKeepsApp(t, "151_FUJI/DSCF0001", "151_FUJI/DSCF0002", "151_FUJI/DSCF0003", "151_FUJI/DSCF0004")
	a.SetDecision("151_FUJI/DSCF0001", "keep")
	a.SetDecision("151_FUJI/DSCF0002", "reject")
	a.SetDecision("151_FUJI/DSCF0003", "keep")

	out := post(t, a, "/api/clearkeeps", `{}`)
	cleared, _ := out["cleared"].([]any)
	if len(cleared) != 2 || cleared[0] != "151_FUJI/DSCF0001" || cleared[1] != "151_FUJI/DSCF0003" {
		t.Fatalf("cleared = %v, want the two keeps", out["cleared"])
	}
	d := a.session.Decisions()
	if d["151_FUJI/DSCF0001"] != "" || d["151_FUJI/DSCF0003"] != "" {
		t.Errorf("keeps survived the clear: %v", d)
	}
	if d["151_FUJI/DSCF0002"] != "reject" {
		t.Errorf("a reject was touched: %v", d)
	}
	if c := out["counts"].(map[string]any); c["keep"] != float64(0) || c["reject"] != float64(1) {
		t.Errorf("counts after clear = %v", c)
	}

	ids, _ := json.Marshal(cleared)
	out = post(t, a, "/api/decisions", `{"ids":`+string(ids)+`,"decision":"keep"}`)
	if out["applied"] != float64(2) {
		t.Errorf("undo applied %v, want 2", out["applied"])
	}
	d = a.session.Decisions()
	if d["151_FUJI/DSCF0001"] != "keep" || d["151_FUJI/DSCF0003"] != "keep" || d["151_FUJI/DSCF0002"] != "reject" {
		t.Errorf("decisions after undo = %v", d)
	}
}

// Nothing to clear must still answer with a list: three clients decode
// "cleared" as an array, and Go would otherwise send null.
func TestClearKeepsWithNoneIsEmptyList(t *testing.T) {
	a := clearKeepsApp(t, "151_FUJI/DSCF0001")
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, httptest.NewRequest("POST", "/api/clearkeeps", strings.NewReader(`{}`)))
	if !strings.Contains(rec.Body.String(), `"cleared":[]`) {
		t.Errorf("body = %s, want \"cleared\":[]", rec.Body.String())
	}
}

// A shot the catalog no longer has (rescanned since the clear) is skipped, not
// a failure for the shots that are still there.
func TestBulkDecisionSkipsUnknownShots(t *testing.T) {
	a := clearKeepsApp(t, "151_FUJI/DSCF0001")
	out := post(t, a, "/api/decisions", `{"ids":["151_FUJI/DSCF0001","151_FUJI/GONE"],"decision":"keep"}`)
	if out["applied"] != float64(1) {
		t.Errorf("applied = %v, want 1", out["applied"])
	}
	if a.session.Decisions()["151_FUJI/DSCF0001"] != "keep" {
		t.Error("the known shot was not set")
	}
}

// A bulk clear is as durable as single decisions — every tombstone journalled —
// and every one of them goes out to sync.
func TestBulkClearSurvivesUncleanExitAndSyncs(t *testing.T) {
	path := tmpSession(t)
	s, _ := loadSession(path)
	ids := []string{"151_FUJI/DSCF0001", "151_FUJI/DSCF0002", "151_FUJI/DSCF0003"}
	if err := s.SetDecisions(ids, "keep"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDecisions(ids, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Outbox()); n != 3 {
		t.Errorf("outbox holds %d records, want 3 tombstones", n)
	}
	for _, r := range s.Outbox() {
		if !r.Del {
			t.Errorf("outbox record %s is not a tombstone", r.Ckey)
		}
	}
	// no Close: the process "dies" here
	if got := killAndReload(t, path).Decisions(); len(got) != 0 {
		t.Errorf("decisions after an unclean exit = %v, want all cleared", got)
	}
}

// Twins sharing a canonical key are one record: written once, projected to both.
func TestBulkDecisionWritesTwinsOnce(t *testing.T) {
	s, _ := loadSession(tmpSession(t))
	s.SetResolvers(
		map[string]string{"A/151_FUJI/DSCF0001": "151_FUJI/DSCF0001", "B/151_FUJI/DSCF0001": "151_FUJI/DSCF0001"},
		map[string][]string{"151_FUJI/DSCF0001": {"A/151_FUJI/DSCF0001", "B/151_FUJI/DSCF0001"}})
	if err := s.SetDecisions([]string{"A/151_FUJI/DSCF0001", "B/151_FUJI/DSCF0001"}, "keep"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Outbox()); n != 1 {
		t.Errorf("outbox holds %d records for one canonical shot, want 1", n)
	}
	d := s.Decisions()
	if d["A/151_FUJI/DSCF0001"] != "keep" || d["B/151_FUJI/DSCF0001"] != "keep" {
		t.Errorf("twins not both projected: %v", d)
	}
}
