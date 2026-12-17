package cull

import (
	"testing"
	"time"

	"github.com/zack/fuji-tools/internal/photo"
)

// The sweep scores only frames BurstBest can compare — a full decode each, so
// a lone frame's score is pure cost. Times are capture seconds, as in p.taken.
func TestSharpSweepSkipsFramesOutsideBursts(t *testing.T) {
	type frame struct {
		id    string
		taken int64 // 0 = not known yet
		kind  string
	}
	frames := []frame{
		{"lone", 100, "photo"},       // 50 s from anything
		{"burst-a", 150, "photo"},    // a burst of two...
		{"burst-b", 151, "photo"},    // ...
		{"clip", 151, "video"},       // a video ends the run
		{"after-clip", 152, "photo"}, // close in time, but a video sits between
		{"unknown", 0, "photo"},      // time not read yet: wait for it
		{"next-to-unknown", 300, "photo"},
		{"backwards", 299, "photo"}, // earlier than its predecessor: not a run
	}
	cat := &Catalog{}
	p := &Prefetcher{cat: cat, taken: map[string]int64{}, sharp: map[string]float64{}, state: map[string]*fetchState{}}
	for _, f := range frames {
		cat.Shots = append(cat.Shots, &photo.Shot{ID: f.id, Kind: f.kind})
		if f.taken != 0 {
			p.taken[f.id] = f.taken
		}
		p.state[f.id] = &fetchState{Status: "ready"}
	}
	want := map[string]bool{"burst-a": true, "burst-b": true}
	for i, f := range frames {
		if f.kind != "photo" {
			continue
		}
		if got := p.inBurstLocked(i); got != want[f.id] {
			t.Errorf("%s: inBurst=%v, want %v", f.id, got, want[f.id])
		}
	}

	// The picker walks out from the cursor and lands only on burst frames.
	var picked []string
	for {
		s := p.pickSharpTargetLocked()
		if s == nil {
			break
		}
		picked = append(picked, s.ID)
		p.sharp[s.ID] = 1
	}
	if len(picked) != 2 || !want[picked[0]] || !want[picked[1]] {
		t.Fatalf("sweep picked %v, want just the two burst frames", picked)
	}
	if best := p.BurstBest(); len(best) != 1 {
		t.Fatalf("BurstBest %v after scoring the burst, want its one winner", best)
	}
}

// Nothing reads the scores — an Android or web client — so the sweep decodes
// nothing; the first read, in-process or over HTTP, turns it on, and it goes
// quiet again once the reads stop.
func TestSharpSweepRunsOnlyWhileScoresAreRead(t *testing.T) {
	p := &Prefetcher{cat: &Catalog{}, taken: map[string]int64{}, sharp: map[string]float64{}}
	now := time.Now()
	if p.sharpWanted(now) {
		t.Fatal("sweep wanted before anything read the scores")
	}
	p.BurstBest()
	if !p.sharpWanted(time.Now()) {
		t.Fatal("BurstBest did not turn the sweep on")
	}
	if p.sharpWanted(time.Now().Add(sharpIdleAfter + time.Second)) {
		t.Fatal("sweep still wanted after the reads stopped")
	}
	p.sharpAsked.Store(0)
	p.Sharpness()
	if !p.sharpWanted(time.Now()) {
		t.Fatal("Sharpness did not turn the sweep on")
	}
}
