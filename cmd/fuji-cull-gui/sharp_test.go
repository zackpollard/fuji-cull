package main

import (
	"image"
	_ "image/jpeg"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/zack/fuji-tools/internal/cull"
	"github.com/zack/fuji-tools/internal/turbo"
)

// The desktop app scores sharpness from a libjpeg-turbo luma decode, where the
// engine's default is Go's image/jpeg; scores already stored came from the
// latter, and a burst's winner is picked by comparing them. So the two must
// agree — the score reads luma only, and both decoders produce the same luma
// up to IDCT rounding. Real camera frames only: skipped without a local buffer.
func TestTurboSharpnessMatchesImageJPEG(t *testing.T) {
	m, _ := filepath.Glob(os.ExpandEnv("$HOME/.cache/fuji-cull/default/*.jpg"))
	if len(m) == 0 {
		t.Skip("no cached camera frames")
	}
	if len(m) > 6 {
		m = m[:6]
	}
	for _, path := range m {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		ref, _, err := image.Decode(f)
		f.Close()
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		g, err := turbo.DecodeGrayFile(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if g.Bounds() != ref.Bounds() {
			t.Fatalf("%s: turbo %v vs image/jpeg %v", path, g.Bounds(), ref.Bounds())
		}
		want, got := cull.SharpnessScore(ref), cull.SharpnessScore(g)
		if diff := math.Abs(got-want) / want; diff > 0.01 {
			t.Errorf("%s: score %.2f via turbo, %.2f via image/jpeg (%.2f%% apart)", filepath.Base(path), got, want, diff*100)
		} else {
			t.Logf("%s: %.3f vs %.3f (%.4f%%)", filepath.Base(path), got, want, diff*100)
		}
	}
}
