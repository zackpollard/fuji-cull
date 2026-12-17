package cull

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/zack/fuji-tools/internal/photo"
)

// The field case, 2026-12-16: frames shot with the camera unplugged made it
// renumber its objects, and the running app — which read handles only at
// launch — asked for DSCF3251.MOV by a handle that now named DSCF7585.HEIC.
// The video "played" the HEIF (it opens with ftyp too) and stalled; the empty
// read past the HEIF's end, twice, tripped CAMERA SICK. A relaunch fixed it.
//
// aft-sim numbers objects in sorted path order on every invocation, so adding a
// file that sorts first renumbers everything after it exactly as the camera
// did: the clip's old handle then names the new HEIF.

type renumberCard struct {
	root, folder string
	clip, heif   []byte
	backend      *cliBackend
	cat          *Catalog
	p            *Prefetcher
}

func newRenumberCard(t *testing.T) *renumberCard {
	t.Helper()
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
	c := &renumberCard{root: filepath.Join(dir, "card")}
	c.folder = filepath.Join(c.root, "SLOT 1", "DCIM", "100_FUJI")
	if err := os.MkdirAll(c.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	c.clip = append([]byte("\x00\x00\x00\x14ftypqt  "), bytes.Repeat([]byte("clip"), 64<<10)...)
	c.heif = append([]byte("\x00\x00\x00\x18ftypheic"), bytes.Repeat([]byte("heif"), 8<<10)...)
	if err := os.WriteFile(filepath.Join(c.folder, "DSCF0005.MOV"), c.clip, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FUJI_AFT", sim)
	t.Setenv("FUJI_AFT_PART", sim)
	t.Setenv("FUJI_FAKE_ROOT", c.root)
	t.Setenv("FUJI_FAKE_SETUP_MS", "0")
	t.Setenv("FUJI_FAKE_MBPS", "0")

	c.backend = &cliBackend{roots: []string{"/SLOT 1/DCIM"}, cacheDir: filepath.Join(dir, "catalog")}
	os.MkdirAll(c.backend.cacheDir, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	items, err := c.backend.Discover(ctx, func(string, int) {})
	if err != nil {
		t.Fatalf("discovering the card: %v", err)
	}
	c.cat = buildCatalog(items)
	c.p, err = newPrefetcher(c.cat, c.backend, filepath.Join(dir, "cache"), 4, 1, 4, 4, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.p.CloseStream()
		c.p.closePartsServer()
	})
	return c
}

func (c *renumberCard) clipShot(t *testing.T) *photo.Shot {
	t.Helper()
	s := c.cat.Shots[c.cat.Index["SLOT 1/DCIM/100_FUJI/DSCF0005"]]
	if s == nil || s.ObjectID("MOV") == "" {
		t.Fatalf("clip not catalogued with a handle: %+v", s)
	}
	return s
}

// shootWhileUnplugged adds a frame that takes the clip's handle, and checks
// the precondition the rest of the test stands on.
func (c *renumberCard) shootWhileUnplugged(t *testing.T, clip *photo.Shot) (oldHandle string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.folder, "DSCF0004.HEIC"), c.heif, 0o644); err != nil {
		t.Fatal(err)
	}
	oldHandle = clip.ObjectID("MOV")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.p.partsReadAt(ctx, oldHandle, 0, 16); err != nil {
		t.Fatal(err)
	}
	if name, _ := c.p.handleNameViaSession(oldHandle); name != "DSCF0004.HEIC" {
		t.Fatalf("handle %s names %q after the new frame, want DSCF0004.HEIC — aft-sim's numbering changed", oldHandle, name)
	}
	c.p.closePartsServer()
	return oldHandle
}

func TestStreamFollowsRenumberedHandle(t *testing.T) {
	c := newRenumberCard(t)
	clip := c.clipShot(t)
	old := c.shootWhileUnplugged(t, clip)

	r, err := c.p.StreamReader(clip, "MOV")
	if err != nil {
		t.Fatalf("opening the clip after the camera renumbered: %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("streaming the clip: %v", err)
	}
	if !bytes.Equal(got, c.clip) {
		t.Fatalf("streamed %d bytes starting %q, want the %d-byte clip — the stream served another file",
			len(got), got[:min(len(got), 12)], len(c.clip))
	}
	if now := clip.ObjectID("MOV"); now == old {
		t.Fatalf("clip still catalogued under its old handle %s", old)
	}
	if bulk, part := c.p.LinkSick(); bulk || part {
		t.Fatalf("camera reported sick (bulk=%v part=%v) for a renumbering", bulk, part)
	}
}

func TestPrefetchOfRenumberedHandleIsNotCameraSick(t *testing.T) {
	c := newRenumberCard(t)
	clip := c.clipShot(t)
	old := c.shootWhileUnplugged(t, clip)

	// First pull goes to the old handle: the HEIF lands short of the clip's
	// size. That must be recognised as renumbering, not a dead camera.
	c.p.fetchBatch([]*photo.Shot{clip})
	if bulk, part := c.p.LinkSick(); bulk || part {
		t.Fatalf("camera reported sick (bulk=%v part=%v) for a renumbering", bulk, part)
	}
	c.p.mu.Lock()
	empties := c.p.emptyBatches
	c.p.mu.Unlock()
	if empties != 0 {
		t.Fatalf("renumbered pull counted as an empty batch (%d) — two of these trip CAMERA SICK", empties)
	}

	// The re-read runs in the background; it re-points the clip.
	deadline := time.Now().Add(30 * time.Second)
	for clip.ObjectID("MOV") == old {
		if time.Now().After(deadline) {
			t.Fatal("the card's handles were never re-read")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for {
		c.p.mu.Lock()
		queued := c.p.handleRefreshQueued
		c.p.mu.Unlock()
		if !queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("handle re-read never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}

	c.p.fetchBatch([]*photo.Shot{clip})
	if st := c.p.Snapshot()[clip.ID]; st != "ready" {
		c.p.mu.Lock()
		fs := c.p.state[clip.ID]
		c.p.mu.Unlock()
		t.Fatalf("clip %q after the re-read, want ready: %+v", st, fs)
	}
	got, err := os.ReadFile(c.p.displayPath(clip))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, c.clip) {
		t.Fatalf("pulled %d bytes, want the %d-byte clip", len(got), len(c.clip))
	}
}

func TestApplyHandles(t *testing.T) {
	shot := func(dir, base string, files map[string]int64, ids map[string]string) *photo.Shot {
		s := &photo.Shot{ID: dir + "/" + base, CameraDir: dir, Base: base,
			Files: map[string]string{}, Sizes: map[string]int64{}, ObjectIDs: map[string]string{}}
		for ext, sz := range files {
			s.Files[ext] = base + "." + ext
			s.Sizes[ext] = sz
		}
		for ext, id := range ids {
			s.ObjectIDs[ext] = id
		}
		return s
	}
	const a, b = "SLOT 1/DCIM/100_FUJI", "SLOT 2/DCIM/100_FUJI"
	moved := shot(a, "DSCF0001", map[string]int64{"JPG": 10, "RAF": 20}, map[string]string{"JPG": "1", "RAF": "2"})
	same := shot(a, "DSCF0002", map[string]int64{"JPG": 11}, map[string]string{"JPG": "3"})
	deleted := shot(a, "DSCF0003", map[string]int64{"JPG": 12}, map[string]string{"JPG": "4"})
	replaced := shot(a, "DSCF0004", map[string]int64{"JPG": 13}, map[string]string{"JPG": "5"})
	heif := shot(a, "DSCF0006", map[string]int64{"HIF": 15}, map[string]string{"HIF": "7"})
	unlisted := shot(b, "DSCF0001", map[string]int64{"JPG": 16}, map[string]string{"JPG": "8"})

	fresh := []listing{
		{Dir: a, Name: "DSCF0001.JPG", Size: 10, ObjectID: "11"},
		{Dir: a, Name: "DSCF0001.RAF", Size: 20, ObjectID: "12"},
		{Dir: a, Name: "DSCF0002.JPG", Size: 11, ObjectID: "3"},
		{Dir: a, Name: "DSCF0004.JPG", Size: 99, ObjectID: "14"},
		{Dir: a, Name: "DSCF0005.JPG", Size: 14, ObjectID: "15"},  // shot since launch
		{Dir: a, Name: "DSCF0006.HEIC", Size: 15, ObjectID: "17"}, // bulk listing's spelling
		// no SLOT 2 at all: a listing that failed there is not an empty card
	}
	d, touched := applyHandles([]*photo.Shot{moved, same, deleted, replaced, heif, unlisted}, fresh)

	if want := (handleDiff{rebound: 3, gone: 1, changed: 1, added: 1}); d != want {
		t.Fatalf("diff %+v, want %+v", d, want)
	}
	for _, c := range []struct {
		s       *photo.Shot
		ext, id string
		touched bool
	}{
		{moved, "JPG", "11", true}, {moved, "RAF", "12", true},
		{same, "JPG", "3", false},
		{deleted, "JPG", "", true},
		{replaced, "JPG", "", true},
		{heif, "HIF", "17", true},
		{unlisted, "JPG", "8", false},
	} {
		if got := c.s.ObjectID(c.ext); got != c.id {
			t.Errorf("%s.%s handle %q, want %q", c.s.ID, c.ext, got, c.id)
		}
		if touched[c.s.ID] != c.touched {
			t.Errorf("%s touched=%v, want %v", c.s.ID, touched[c.s.ID], c.touched)
		}
	}
}

func TestSameFileHEIFSpellings(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"DSCF0001.JPG", "DSCF0001.JPG", true},
		{"DSCF0001.HIF", "DSCF0001.HEIC", true},
		{"DSCF0001.HEIC", "DSCF0002.HEIC", false},
		{"DSCF0001.JPG", "DSCF0001.RAF", false},
		{"DSCF7585.HEIC", "DSCF3251.MOV", false},
	} {
		if got := photo.SameFile(c.a, c.b); got != c.want {
			t.Errorf("SameFile(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// An import checks a landed file's size and media type, never its name, so it
// re-reads the handles before pulling: here the clip's old handle names a HEIF,
// which passes the ISO-BMFF type check a MOV gets.
func TestImportPullsByCurrentHandles(t *testing.T) {
	c := newRenumberCard(t)
	clip := c.clipShot(t)
	c.shootWhileUnplugged(t, clip)

	app := &App{catalog: c.cat, prefetch: c.p}
	dest := t.TempDir()
	files, err := (&Importer{}).copyPhase(app, dest, []keeperFile{{shot: clip, ext: "MOV"}}, int64(len(c.clip)), func(photo.FileEntry) {})
	if err != nil {
		t.Fatalf("import after the camera renumbered: %v", err)
	}
	got, err := os.ReadFile(files[0].LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, c.clip) {
		t.Fatalf("imported %d bytes starting %q, want the %d-byte clip", len(got), got[:min(len(got), 12)], len(c.clip))
	}
}
