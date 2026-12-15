package cull

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A one-shot pull is its own aft process and has to claim the device, which it
// cannot do while the shared partial-read session holds it. An import's
// earlier chunks leave that session open, so the first file past the
// partial-read ceiling — which must go one-shot — failed every round while the
// camera answered everything else (DSCF8826.MOV, 5.9 GB). fetchWhole is the
// one door to backend.Fetch, and it has to let the session go first.
//
// This runs against aft-sim, which enforces the camera's single claim.
func TestFetchWholeReleasesPartsSession(t *testing.T) {
	if testing.Short() {
		t.Skip("builds aft-sim")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	dir := t.TempDir()
	sim := filepath.Join(dir, "aft-sim")
	if out, err := exec.Command(goBin, "build", "-o", sim, "github.com/zack/fuji-tools/cmd/aft-sim").CombinedOutput(); err != nil {
		t.Fatalf("building aft-sim: %v\n%s", err, out)
	}

	root := filepath.Join(dir, "card")
	folder := filepath.Join(root, "SLOT 1", "DCIM", "100_FUJI")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("\x00\x00\x00\x14ftypqt  "), bytes.Repeat([]byte("clip"), 4096)...)
	if err := os.WriteFile(filepath.Join(folder, "DSCF0001.MOV"), want, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FUJI_AFT", sim)
	t.Setenv("FUJI_AFT_PART", sim)
	t.Setenv("FUJI_FAKE_ROOT", root)
	t.Setenv("FUJI_FAKE_SETUP_MS", "0")
	t.Setenv("FUJI_FAKE_MBPS", "0")

	// aft-sim numbers objects from 1000 in sorted walk order, directories
	// included: "SLOT 1", "SLOT 1/DCIM", "SLOT 1/DCIM/100_FUJI", then the clip.
	const objID = "1003"

	p := &Prefetcher{partBin: sim, backend: &cliBackend{}}
	defer p.closePartsServer()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Open the session the way an import's earlier chunks do, and leave it up.
	if _, err := p.partsReadAt(ctx, objID, 0, 16); err != nil {
		t.Fatalf("opening the partial-read session: %v", err)
	}
	if name, ok := p.handleNameViaSession(objID); !ok || name != "DSCF0001.MOV" {
		t.Fatalf("object %s is %q (ok=%v), want DSCF0001.MOV — aft-sim's numbering changed", objID, name, ok)
	}

	items := func(dest string) []fetchItem {
		return []fetchItem{{CameraDir: "/SLOT 1/DCIM/100_FUJI", Name: "DSCF0001.MOV", ObjectID: objID, Dest: dest}}
	}

	// Precondition: with the session up, a bare one-shot is refused. If this
	// ever passes, aft-sim has stopped modelling the claim and the assertion
	// below proves nothing.
	if err := p.backend.Fetch(ctx, items(filepath.Join(dir, "bare.tmp"))); err == nil {
		t.Fatal("a one-shot pull succeeded while the session held the claim — aft-sim no longer enforces exclusivity")
	}

	dest := filepath.Join(dir, "whole.tmp")
	if err := p.fetchWhole(ctx, items(dest)); err != nil {
		t.Fatalf("fetchWhole with a session open: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("pulled %d bytes, want the %d-byte clip", len(got), len(want))
	}

	// And the session comes back for the next chunk.
	if _, err := p.partsReadAt(ctx, objID, 0, 16); err != nil {
		t.Fatalf("partial reads after a one-shot pull: %v", err)
	}
}
