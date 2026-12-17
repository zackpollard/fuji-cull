package cull

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/zack/fuji-tools/internal/photo"
)

// The camera renumbers its objects as files come and go. Shoot a few frames
// with the cable out, plug back in, and every later handle can point at a
// different file: on the card in hand 40 handles moved, and the one the catalog
// held for DSCF3251.MOV now named DSCF7585.HEIC. Until this re-read existed
// only a restart picked the new numbering up, so a running app read one file's
// bytes under another's name — the video opened as a HEIF still and stalled,
// and the empty read past that file's end was blamed on a "sick" camera.
//
// Handles are therefore re-read in place, from the same card-wide listing a
// start uses (three requests; ~0.5 s on the X-H2S), whenever one is proven to
// name the wrong file, and before an import trusts any of them.

// handleRefreshGap bounds how often the link is paused for a re-read. One is
// cheap, but a camera that kept disagreeing with its own listing must not be
// able to turn that into a loop.
const handleRefreshGap = 30 * time.Second

var (
	errNoRelist          = errors.New("this backend cannot re-read handles while running")
	errRefreshedRecently = errors.New("handles were re-read moments ago")
	// errStaleHandle: the camera says a handle names a different file than
	// the catalog does.
	errStaleHandle = errors.New("the camera has renumbered its files")
)

// handleRelister is a backend that can re-list the card under a live catalog.
// Only the aft backend (desktop, Android) can: iOS reads through a session
// that owns its own index, and a directory has no handles.
type handleRelister interface {
	relist(ctx context.Context) ([]listing, error)
}

// relist is discovery again: deltaFolder re-validates every cached folder
// against the card-wide listing and rewrites the cache, so the next start
// inherits the corrected bindings too.
func (b *cliBackend) relist(ctx context.Context) ([]listing, error) {
	return b.Discover(ctx, func(string, int) {})
}

// handleDiff is what a re-read changed.
type handleDiff struct {
	rebound int // same file, new handle
	gone    int // file no longer on the card (deleted in camera)
	changed int // same name, different size: another file has taken the name
	added   int // on the card but not in the catalog (shot since launch)
}

func (d handleDiff) moved() bool { return d.rebound+d.gone+d.changed > 0 }

// staleHandles reacts to a handle proven to name the wrong file: re-read them
// all in place where the backend can, otherwise drop the catalog cache so the
// next start does. Safe from the fetch loop — the re-read runs on its own
// goroutine, since it has to drain that loop.
func (p *Prefetcher) staleHandles(reason string) {
	if _, ok := p.backend.(handleRelister); !ok {
		if p.onStaleHandles != nil {
			p.onStaleHandles()
		}
		return
	}
	p.mu.Lock()
	if p.handleRefreshQueued {
		p.mu.Unlock()
		return
	}
	p.handleRefreshQueued = true
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			p.handleRefreshQueued = false
			p.mu.Unlock()
		}()
		p.RefreshHandles(reason)
	}()
}

// RefreshHandles re-reads the card's handles into the running catalog. It
// takes the link for the listing (closing any video stream), so it must not be
// called from the fetch loop; staleHandles is the asynchronous form.
func (p *Prefetcher) RefreshHandles(reason string) (handleDiff, error) {
	p.streamMu.Lock()
	defer p.streamMu.Unlock()
	p.closeStreamLocked()
	return p.refreshHandlesLocked(reason)
}

// refreshHandlesLocked is RefreshHandles for a caller already holding
// streamMu with no stream open — the stream itself, finding its handle names
// another file.
func (p *Prefetcher) refreshHandlesLocked(reason string) (handleDiff, error) {
	rl, ok := p.backend.(handleRelister)
	if !ok {
		return handleDiff{}, errNoRelist
	}
	if !p.lastHandleRefresh.IsZero() && time.Since(p.lastHandleRefresh) < handleRefreshGap {
		return handleDiff{}, errRefreshedRecently
	}
	p.lastHandleRefresh = time.Now()

	// The listing is one-shot aft work: it needs the claim the shared
	// partial-read session holds, which PauseAndDrain lets go of.
	p.PauseAndDrain()
	defer p.Resume()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	t0 := time.Now()
	fresh, err := rl.relist(ctx)
	if err != nil {
		log.Printf("camera: re-reading the card's handles (%s) failed: %v", reason, err)
		return handleDiff{}, err
	}
	d, touched := applyHandles(p.cat.Shots, fresh)
	if d.moved() {
		p.forgiveRebound(touched)
	}
	log.Printf("camera: re-read the card's handles (%s) in %s — %s",
		reason, time.Since(t0).Round(time.Millisecond), d)
	return d, nil
}

func (d handleDiff) String() string {
	if !d.moved() && d.added == 0 {
		return "no change"
	}
	s := fmt.Sprintf("%d renumbered, %d deleted in camera, %d replaced", d.rebound, d.gone, d.changed)
	if d.added > 0 {
		s += fmt.Sprintf("; %d new on the card since launch (restart to show them)", d.added)
	}
	return s
}

// applyHandles points every catalogued file at its handle in a fresh listing.
// Files are matched by folder and name — the identity that does not move — and
// a name now holding a different-sized file, or gone from a folder the listing
// did cover, loses its handle: pulling it would fetch something else. A folder
// the listing did not cover at all is left alone rather than read as emptied.
// Returns the IDs of shots whose handles changed.
func applyHandles(shots []*photo.Shot, fresh []listing) (handleDiff, map[string]bool) {
	type key struct{ dir, base, ext string }
	norm := func(ext string) string {
		if photo.IsHEIF(ext) {
			return "HEIF" // listed as HIF by one source and HEIC by another
		}
		return ext
	}
	byKey := make(map[key]listing, len(fresh))
	listed := map[string]bool{}
	for _, l := range fresh {
		base, ext, ok := photo.SplitMedia(l.Name)
		if !ok {
			continue
		}
		byKey[key{l.Dir, base, norm(ext)}] = l
		listed[l.Dir] = true
	}
	var d handleDiff
	touched := map[string]bool{}
	matched := make(map[key]bool, len(fresh))
	photo.RebindHandles(func() {
		for _, s := range shots {
			if s.ObjectIDs == nil {
				continue // not a handle-addressed backend
			}
			for ext := range s.Files {
				k := key{s.CameraDir, s.Base, norm(ext)}
				l, ok := byKey[k]
				if ok {
					matched[k] = true
				}
				old := s.ObjectIDs[ext]
				switch {
				case !ok:
					if !listed[s.CameraDir] || old == "" {
						continue
					}
					delete(s.ObjectIDs, ext)
					d.gone++
				case s.Sizes[ext] > 0 && l.Size > 0 && l.Size != s.Sizes[ext]:
					if old == "" {
						continue
					}
					delete(s.ObjectIDs, ext)
					d.changed++
				case l.ObjectID != "" && l.ObjectID != old:
					s.ObjectIDs[ext] = l.ObjectID
					d.rebound++
				default:
					continue
				}
				touched[s.ID] = true
			}
		}
	})
	for k := range byKey {
		if !matched[k] {
			d.added++
		}
	}
	return d, touched
}

// forgiveRebound clears what stale handles left behind. Failures on the moved
// shots were the wrong file being read, not the camera failing, so they retry
// at once; and the breakers come down, because an empty read past the end of
// the wrong file is exactly what trips them. A camera that really is sick
// trips them again on its next bad transfer.
func (p *Prefetcher) forgiveRebound(touched map[string]bool) {
	p.mu.Lock()
	unfailed := 0
	for id := range touched {
		if st, ok := p.state[id]; ok && st.Status == "failed" {
			delete(p.state, id)
		}
		delete(p.healTried, id)
		delete(p.thumbStalls, id)
		if p.thumbs[id] == thumbFailed {
			p.thumbs[id] = thumbMissing
			unfailed++
		}
	}
	if unfailed > 0 {
		p.saveThumbFailedLocked()
	}
	if p.bulkSick || p.partSick {
		log.Printf("camera: clearing the camera-sick warning — the failures behind it were reads of renumbered handles")
	}
	p.bulkSick, p.partSick, p.emptyBatches = false, false, 0
	p.mu.Unlock()
	p.cond.Broadcast()
}
