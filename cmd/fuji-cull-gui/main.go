// fuji-cull-gui: native frontend for fuji-cull. Runs the same engine as the
// web UI in-process (the HTTP server stays up for remote/iPad use) and adds
// what the browser can't: libjpeg-turbo decode across all cores and GPU
// textures the app owns outright.
//
// Keys mirror the web UI: arrows navigate, K keep, X reject, C clear,
// Shift+C twice clear all keeps, U undo, G next undecided, Z 1:1 zoom, wheel
// zoom, drag pan, Q/Esc quit.
package main

import (
	"context"
	"flag"
	"fmt"
	"image"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/veandco/go-sdl2/sdl"
	"github.com/veandco/go-sdl2/ttf"

	"github.com/zack/fuji-tools/internal/cull"
	"github.com/zack/fuji-tools/internal/mpvgl"
	"github.com/zack/fuji-tools/internal/photo"
	"github.com/zack/fuji-tools/internal/turbo"
)

/* ── palette (mirrors the web UI) ─────────────────────────── */
var (
	// design-system tokens (docs/design): single dark theme
	colBG       = sdl.Color{R: 0x0B, G: 0x0C, B: 0x0B, A: 255}
	colPanel    = sdl.Color{R: 0x1C, G: 0x1F, B: 0x1A, A: 255} // surface
	colFG       = sdl.Color{R: 0xEC, G: 0xE9, B: 0xE0, A: 255}
	colDim      = sdl.Color{R: 0x9D, G: 0xA0, B: 0x93, A: 255}
	colKeep     = sdl.Color{R: 0x38, G: 0xD6, B: 0x7A, A: 255}
	colReject   = sdl.Color{R: 0xFF, G: 0x5A, B: 0x3D, A: 255}
	colAmber    = sdl.Color{R: 0xFF, G: 0xB3, B: 0x2E, A: 255}
	colBuffered = sdl.Color{R: 0x4E, G: 0xA6, B: 0xFF, A: 255}
	colImmich   = sdl.Color{R: 0x57, G: 0xC9, B: 0xC1, A: 255}
	colDecoded  = sdl.Color{R: 0x2d, G: 0xe0, B: 0xc8, A: 255}
	colTickBG   = sdl.Color{R: 0x16, G: 0x18, B: 0x15, A: 255} // tile
)

/* ── decode pool: libjpeg-turbo across cores ──────────────── */

type decoded struct {
	img  *turbo.Image
	err  error
	when time.Time
	// full is set when img holds every pixel the file has. A fitted decode
	// is enough to display, but not to judge critical focus or to zoom into,
	// so those callers ask for a re-decode and wait for this.
	full bool
	// fullJob: decoded at native size because it was asked for (WantFull),
	// not merely because the fit needed every pixel. These are the big ones.
	fullJob bool
}

// imageSource is what the decode pool needs of the engine: what is already in
// the buffer, and a blocking fetch for what is not.
type imageSource interface {
	ImagePathIfReady(id string) (string, bool)
	WaitImage(ctx context.Context, id string) (string, error)
}

type decodePool struct {
	mu       sync.Mutex
	app      imageSource
	want     []string // priority order, first = most urgent
	inflight map[string]context.CancelFunc
	done     map[string]*decoded

	// boxW/boxH is the stage the frames get drawn into. Decoding past it is
	// pure waste — and not a little: a 26 MP frame fitted to a 4K stage is
	// 3 MP, so the surplus costs 8x the RGBA memory, 8x the texture upload,
	// and 8x every per-pixel pass over it, to show pixels the screen cannot
	// resolve. libjpeg-turbo drops them inside the IDCT for free.
	boxW, boxH int
	// waiters are the workers blocked in WaitImage on a camera fetch. A
	// blocked worker cannot decode, and a frame already in the buffer decodes
	// in under 200 ms while one still on the camera takes seconds — so
	// letting every worker wait is how a full buffer still feels empty.
	waiters map[string]bool
	// fullWant is the one shot that needs a native-resolution decode anyway
	// (it is zoomed in, or peaking is measuring it). Deliberately one: the
	// window around the cursor is a dozen frames and re-decoding them all at
	// full size would give back everything the fit above buys.
	fullWant string
	// onDone is called after each decode lands, so an idle UI draws it.
	onDone func()

	// Idle workers sleep on cond until gen moves — bumped by anything that can
	// make new work — rather than each re-checking every 15 ms; one worker at
	// a time (polling) keeps checking for frames still on their way off the
	// camera, which nothing announces.
	cond    *sync.Cond
	gen     uint64
	polling bool
	rounds  int // times a worker looked for work (guarded by mu; tests read it)
}

func newDecodePool(app imageSource, workers int) *decodePool {
	p := &decodePool{app: app, inflight: map[string]context.CancelFunc{},
		done: map[string]*decoded{}, waiters: map[string]bool{}}
	p.cond = sync.NewCond(&p.mu)
	for i := 0; i < workers; i++ {
		go p.worker()
	}
	return p
}

// bumpLocked tells sleeping workers the pool has changed.
func (p *decodePool) bumpLocked() {
	p.gen++
	if p.cond != nil { // nil in a pool built without workers (tests)
		p.cond.Broadcast()
	}
}

// SetWant replaces the priority list (called each frame with the cursor
// window). Entries already decoded or inflight are skipped by workers.
//
// Anything no longer wanted is cancelled, and that is what makes a jump feel
// immediate. A worker blocks inside WaitImage until ITS shot lands, so after a
// jump every worker is still sitting on the window the cursor just left. The
// shot you clicked cannot even be asked for until one frees — seconds, with
// the camera idle the whole time, because the demand that preempts the
// in-flight batch is raised inside Wait and Wait was never reached. Cancelling
// costs nothing in transfers: the fetch batch has its own context and keeps
// running, so bytes already on the way are still banked.
func (p *decodePool) SetWant(ids []string) {
	p.mu.Lock()
	if slices.Equal(ids, p.want) {
		p.mu.Unlock() // the usual case: called every frame, cursor unmoved
		return
	}
	p.want = ids
	p.bumpLocked()
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	for id, cancel := range p.inflight {
		if !wanted[id] {
			cancel()
			continue
		}
		// Blocking on the camera is only justified for the shot being looked
		// at. Once the cursor moves on, that worker is worth more decoding
		// what has already landed than holding a place in the queue.
		if p.waiters[id] && (len(ids) == 0 || id != ids[0]) {
			cancel()
		}
	}
	p.mu.Unlock()
}

// SetBox tells the pool how big the frames will be drawn. Growing it drops
// the fitted frames on hand so they come back sharp enough for the new stage;
// shrinking keeps them, since they are merely more than is needed.
func (p *decodePool) SetBox(w, h int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w == p.boxW && h == p.boxH {
		return
	}
	grew := w > p.boxW || h > p.boxH
	p.boxW, p.boxH = w, h
	p.bumpLocked()
	if !grew {
		return
	}
	for id, d := range p.done {
		if d.err == nil && !d.full {
			delete(p.done, id)
		}
	}
}

// WantFull names the one shot that needs every pixel decoded. The fitted
// frame stays available meanwhile, so the viewer shows it soft rather than
// blank while the re-decode runs.
func (p *decodePool) WantFull(id string) {
	p.mu.Lock()
	if p.fullWant != id {
		p.fullWant = id
		p.bumpLocked()
	}
	p.mu.Unlock()
}

// KeepFull drops native-size decodes for every shot but cur and prev; the
// window re-decodes them at stage size. A frame settled on is decoded whole
// (~104 MB for 26 MP) and was kept until the window moved past it, so browsing
// held a dozen or more — gigabytes — of which only the one on screen needs
// every pixel. The one just left keeps its own, so flicking back to compare is
// as instant as it was.
func (p *decodePool) KeepFull(cur, prev string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fullWant != cur && p.fullWant != prev {
		p.fullWant = "" // or a worker would decode it whole all over again
	}
	for id, d := range p.done {
		if d.fullJob && id != cur && id != prev {
			delete(p.done, id)
		}
	}
	p.bumpLocked() // the window wants stage-sized frames for those back
}

func (p *decodePool) Get(id string) *decoded {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.done[id]
	if d != nil && d.err != nil && time.Since(d.when) > 3*time.Second {
		delete(p.done, id) // auto-retry: forget the failure
		p.bumpLocked()
		return nil
	}
	return d
}

// Forget drops decoded frames not in keep (bounded RAM).
func (p *decodePool) Prune(keep map[string]bool) {
	p.mu.Lock()
	for id := range p.done {
		if !keep[id] {
			delete(p.done, id)
		}
	}
	p.mu.Unlock()
}

// job is one decode the pool has claimed: which shot, at what size, and
// whether the caller needs every pixel the file holds.
type job struct {
	id         string
	ctx        context.Context
	boxW, boxH int
	full       bool
	waits      bool // this one expects to block on the camera
}

// fullResSettle is how long the cursor must rest on a shot before its
// full-resolution decode is asked for. Long enough that scrubbing never pays
// for frames it is about to leave, short enough that stopping to look at
// something has already upgraded it by the time the eye settles.
const fullResSettle = 150 * time.Millisecond

// maxFetchWaiters bounds how many workers may block on a camera fetch at once.
// One, and only for the shot under the cursor: the engine fills the window
// ahead on its own, so a demand exists to preempt that for a jump the user
// just made, not to queue up the whole window. Eighteen workers each demanding
// a different shot also cancelled each other's fetch batch — every Wait
// interrupts the in-flight batch that is not already fetching its own shot —
// so the camera spent its time starting transfers instead of finishing them.
const maxFetchWaiters = 1

// needsWorkLocked reports whether a shot still has decoding to do: none yet,
// or a fitted one to upgrade because something now needs every pixel. A banked
// error is left alone for Get to expire and retry.
func (p *decodePool) needsWorkLocked(id string) bool {
	if _, busy := p.inflight[id]; busy {
		return false
	}
	d := p.done[id]
	return d == nil || (d.err == nil && !d.full && id == p.fullWant)
}

// await blocks until a decode can be claimed, and claims it.
func (p *decodePool) await() job {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		p.rounds++
		j, ok, onCamera := p.nextLocked()
		if ok {
			p.bumpLocked() // another worker may find more to claim
			return j
		}
		if onCamera && !p.polling {
			// Something wanted is still coming off the camera, and nothing
			// says when it lands: re-check shortly. One poller is enough.
			p.polling = true
			p.mu.Unlock()
			time.Sleep(15 * time.Millisecond)
			p.mu.Lock()
			p.polling = false
			continue
		}
		for gen := p.gen; p.gen == gen; {
			p.cond.Wait()
		}
	}
}

// next claims the most urgent decode without waiting for one.
func (p *decodePool) next() (job, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, ok, _ := p.nextLocked()
	return j, ok
}

// nextLocked claims the most urgent decode there is. Finding none, onCamera
// says whether that is only because a wanted frame is not on disk yet.
func (p *decodePool) nextLocked() (j job, ok, onCamera bool) {
	claim := func(id string, waits bool) (job, bool, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		p.inflight[id] = cancel
		if waits {
			p.waiters[id] = true
		}
		return job{id: id, ctx: ctx, boxW: p.boxW, boxH: p.boxH,
			full: id == p.fullWant, waits: waits}, true, false
	}
	if len(p.want) == 0 {
		return job{}, false, false
	}
	// The shot under the cursor goes first even when it has to come off the
	// camera — it is the one being looked at, and making it queue behind a
	// window of already-buffered frames is the wait the user actually feels.
	if id := p.want[0]; p.needsWorkLocked(id) {
		if _, ok := p.app.ImagePathIfReady(id); ok {
			return claim(id, false)
		}
		if len(p.waiters) < maxFetchWaiters {
			return claim(id, true)
		}
		onCamera = true
	}
	// Everything else is decoded from disk only. The engine pulls the window
	// ahead in batches on its own; a worker blocked here would be a worker
	// not decoding what those batches have already landed.
	for _, id := range p.want[1:] {
		if !p.needsWorkLocked(id) {
			continue
		}
		if _, ok := p.app.ImagePathIfReady(id); ok {
			return claim(id, false)
		}
		onCamera = true
	}
	return job{}, false, onCamera
}

func (p *decodePool) worker() {
	for {
		j := p.await()
		id, ctx := j.id, j.ctx
		path, err := p.app.WaitImage(ctx, id) // camera fetch if not buffered
		if j.waits {
			p.mu.Lock()
			delete(p.waiters, id)
			p.bumpLocked() // the waiter slot is free again
			p.mu.Unlock()
		}
		var d decoded
		d.when = time.Now()
		d.full, d.fullJob = j.full, j.full
		if err != nil {
			d.err = err
		} else if j.full {
			d.img, d.err = turbo.DecodeFile(path)
		} else {
			d.img, d.err = turbo.DecodeScaledFile(path, j.boxW, j.boxH)
		}
		// A frame small enough that the fit asked for all of it is already
		// full — saying so stops a later zoom re-decoding it for nothing.
		if d.img != nil && d.img.W >= d.img.NatW {
			d.full = true
		}
		p.mu.Lock()
		// Read before releasing the context below, which cancels it too:
		// checked after, every failure read as a cancellation and went
		// unbanked, so a file that cannot decode was claimed and failed again
		// back to back instead of resting for Get's three seconds.
		cancelled := ctx.Err() != nil
		if cancel := p.inflight[id]; cancel != nil {
			cancel() // release the context's timer
		}
		delete(p.inflight, id)
		// A cancelled wait is the cursor having moved on, not a failure of
		// this shot: leaving the error banked would make Get serve it as a
		// failed decode for the next three seconds if the cursor came back.
		if !cancelled || d.err == nil {
			p.done[id] = &d
		}
		p.bumpLocked()
		p.mu.Unlock()
		if p.onDone != nil {
			p.onDone()
		}
	}
}

/* ── texture caches ───────────────────────────────────────── */

type texEntry struct {
	tex  *sdl.Texture
	w, h int32
	// natW/natH are the photograph's own dimensions, which may be larger
	// than the texture when the frame was decoded to fit the stage. Layout
	// and zoom read these, so what is on screen does not jump when a sharper
	// decode of the same frame replaces this one. Zero means "same as w,h"
	// (thumbnails, glyphs — anything not a fitted photo).
	natW, natH int32
	// pic is the part of the texture that is the photograph, when that is
	// not all of it: Fuji writes a 3:2 frame into a 4:3 EXIF thumbnail and
	// pads the rest black. Zero means the whole texture.
	pic    sdl.Rect
	used   time.Time
	orient int  // EXIF orientation baked into the pixels (thumbs only)
	full   bool // uploaded from a native-size decode (see shedFullTextures)
}

// picRect is the source rectangle to draw the photograph from.
func (e *texEntry) picRect() sdl.Rect {
	if e.pic.W > 0 && e.pic.H > 0 {
		return e.pic
	}
	return sdl.Rect{W: e.w, H: e.h}
}

// nat returns the size to lay the texture out at.
func (e *texEntry) nat() (int32, int32) {
	if e.natW > 0 && e.natH > 0 {
		return e.natW, e.natH
	}
	return e.w, e.h
}

type texCache struct {
	m       map[string]*texEntry
	cap     int
	protect string // never evict this id (the on-screen texture)
}

func newTexCache(cap int) *texCache { return &texCache{m: map[string]*texEntry{}, cap: cap} }

func (c *texCache) get(id string) *texEntry {
	e := c.m[id]
	if e != nil {
		e.used = time.Now()
	}
	return e
}

func (c *texCache) flush() {
	for k, e := range c.m {
		e.tex.Destroy()
		delete(c.m, k)
	}
}

func (c *texCache) drop(id string) {
	if e := c.m[id]; e != nil {
		e.tex.Destroy()
		delete(c.m, id)
	}
}

func (c *texCache) put(id string, e *texEntry) {
	if old := c.m[id]; old != nil && old != e {
		old.tex.Destroy() // a sharper decode of the same frame
	}
	e.used = time.Now()
	c.m[id] = e
	for len(c.m) > c.cap {
		oldest, ot := "", time.Now()
		for k, v := range c.m {
			if k == c.protect {
				continue
			}
			if v.used.Before(ot) {
				oldest, ot = k, v.used
			}
		}
		if oldest == "" {
			return
		}
		c.m[oldest].tex.Destroy()
		delete(c.m, oldest)
	}
}

func uploadRGBA(r *sdl.Renderer, img *turbo.Image) (*texEntry, error) {
	tex, err := r.CreateTexture(uint32(sdl.PIXELFORMAT_ABGR8888), sdl.TEXTUREACCESS_STATIC, int32(img.W), int32(img.H))
	if err != nil {
		return nil, err
	}
	if err := tex.Update(nil, unsafe.Pointer(&img.Pix[0]), img.W*4); err != nil {
		tex.Destroy()
		return nil, err
	}
	tex.SetBlendMode(sdl.BLENDMODE_NONE)
	return &texEntry{tex: tex, w: int32(img.W), h: int32(img.H),
		natW: int32(img.NatW), natH: int32(img.NatH)}, nil
}

/* ── UI state ─────────────────────────────────────────────── */

type ui struct {
	app      *cull.App
	apiBase  string // in-process HTTP server, for mpv stream URLs
	apiKey   string // engine key, when one is set: mpv must authenticate too
	pool     *decodePool
	peaker   *peaker
	ren      *sdl.Renderer
	win      *sdl.Window
	font     *ttf.Font
	fontSm   *ttf.Font
	fontPath string

	shots     []*photo.Shot
	decisions map[string]string
	cursor    int
	undo      []undoEntry

	// "clear all keeps" (Shift+C twice, see clearkeeps.go)
	clearArmedAt  time.Time // when the first press armed it; zero = disarmed
	clearArmedMsg string    // what the armed confirmation says would go
	noteMsg       string    // transient one-line note
	noteUntil     time.Time // when the note stops showing

	full      *texCache       // full-res textures
	peaks     *texCache       // focus-peaking overlays (built from the same frames)
	thumbs    *texCache       // strip thumbnails
	texts     *texCache       // rendered strings
	peaking   bool            // focus-peaking overlay on/off (toggled with F)
	focusBest map[string]bool // shots that won their burst on focus score

	// settings panel editing state (see settings.go)
	setURL, setKey, setAlbum string
	setStack                 bool
	setField                 int
	setSaved                 bool
	setClearArmed            bool // first shift+X arms, second clears
	setOpenTs                uint32
	setPrevMode              int      // where Esc returns to
	cogRect                  sdl.Rect // header settings button, hit-tested on click
	mouseX, mouseY           int32    // last cursor position, for hover feedback

	// import panel choices: copying to disk and uploading are independent
	impImmich   bool // upload this run
	impKeep     bool // keep the local copies
	impReimport bool // include shots already imported
	immichReady bool // credentials configured, so uploading is possible

	// viewer transform (CSS-pixel semantics like the web UI)
	scale, tx, ty float64
	fit           float64
	natW, natH    int32
	lastCursor    int
	cursorSince   time.Time
	curTexID      string
	// lastTexID, not a *texEntry: the LRU protects only the shot under the
	// cursor, so the moment the cursor moves the previous frame's texture
	// becomes evictable — and eviction destroys it. Holding the id means a
	// vanished texture reads as "nothing to fall back on" instead of a
	// freed pointer handed to the renderer.
	lastTexID string
	zoomMem   *zoomMem

	panning    bool
	panStart   [2]int32
	panStartTx [2]float64

	fetchStates map[string]string // server-side disk-buffer states (blue stripe)
	orients     string            // per-shot EXIF orientation chars ('1'-'8', '0' unknown)
	immich      string            // per-shot Immich presence ('1' uploaded)
	camBulkSick bool              // camera transfer breakers (stale-buffer bug)
	camPartSick bool
	frameN      int
	lastRefresh time.Time // when the engine snapshots above were last taken

	// Header counters, derived from the snapshots above when they refresh
	// rather than recounted over the whole card on every frame.
	thumbHave, thumbTotal, thumbHealing int
	mdKnown, mdTotal                    int
	keepN, rejectN                      int
	decisionsDirty                      bool // u.decisions changed: recount
	// decisionsRev is the engine revision u.decisions was last adopted at.
	// A local edit forgets it (see editedDecisions), so the next refresh
	// takes the engine's map whole rather than trusting the local copy.
	decisionsRev string

	// Render pacing (see run): the loop draws at the display's rate only while
	// something is moving, and otherwise waits for input.
	lastInput  time.Time // last SDL event that was not a wake-up
	frameWork  bool      // this frame uploaded or decoded something; more may follow
	prevShot   string    // the shot the cursor was on before this one
	lastChange time.Time // last time background work changed what is drawn
	lastSig    snapSig   // what the last engine snapshot looked like

	lastWinW int32
	lastWinH int32

	mode int // modeViewer | modeGrid | modeImport | modeSettings

	mpv        videoPlayer
	glVideo    bool           // GL render path available (zero-copy hwdec)
	sdlCtx     unsafe.Pointer // SDL renderer's GL context
	mpvCtx     sdl.GLContext  // dedicated shared context for mpv rendering
	videoTexID uint32         // GL name of videoTex (GL path)
	videoID    string
	videoSrc   string // what mpv is playing: local path or stream URL
	videoDiag  bool   // decode-path diagnostic logged for this clip
	videoTex   *sdl.Texture
	videoTexW  int32
	videoTexH  int32
	videoBar   sdl.Rect

	gridScrollY    int32
	lastWheelAt    time.Time // monotonic clock of the last wheel event, for rate limiting
	lastHint       int
	lastGridCursor int
	userCols       int  // grid columns; 0 = auto (width-derived)
	scrubDrag      bool // dragging the timeline scrubber
	tl             timeline
	rescanMsgUntil time.Time // when the rescan note stops showing

	impDest   string
	impAlbum  string
	impField  int
	impError  string
	impOpenTs uint32 // timestamp of the keypress that opened the panel

	decodeAhead  int
	decodeBehind int

	thumbBad map[string]time.Time // corrupt thumb files, negative-cached
}

const (
	modeViewer = iota
	modeGrid
	modeImport
	modeSettings
)

// All layout happens in physical drawable pixels. dpr is the drawable/window
// ratio (2 on macOS retina - drawing in window points would fill only the
// top-left quarter); userScale is the Ctrl+/- UI zoom, persisted across runs.
// Mouse events arrive in points and are scaled by dpr only.
var (
	dpr       = 1.0
	userScale = 1.0
)

func sc(v int32) int32 { return int32(float64(v)*dpr*userScale + 0.5) }

func uiScalePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "fuji-cull", "ui-scale")
}

func loadUserScale() {
	if raw, err := os.ReadFile(uiScalePath()); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64); err == nil && v >= 0.5 && v <= 3 {
			userScale = v
		}
	}
}

func saveUserScale() {
	_ = os.MkdirAll(filepath.Dir(uiScalePath()), 0o755)
	_ = os.WriteFile(uiScalePath(), []byte(fmt.Sprintf("%.2f", userScale)), 0o644)
}

func gridColsPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "fuji-cull", "grid-cols")
}

func (u *ui) loadUserCols() {
	if raw, err := os.ReadFile(gridColsPath()); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && v >= 1 && v <= 12 {
			u.userCols = v
		}
	}
}

func (u *ui) setUserCols(n int) {
	if n < 1 {
		n = 1
	}
	if n > 12 {
		n = 12
	}
	u.userCols = n
	u.tl.rows = nil // force relayout
	_ = os.MkdirAll(filepath.Dir(gridColsPath()), 0o755)
	_ = os.WriteFile(gridColsPath(), []byte(strconv.Itoa(n)), 0o644)
}

// videoPlayer is what the UI needs from an embedded player; satisfied by
// both the GL (zero-copy) and software mpv wrappers.
type videoPlayer interface {
	Load(target string)
	Stop()
	SetPause(paused bool)
	Paused() bool
	Seek(secs float64)
	Position() (pos, dur float64)
	PropertyString(name string) string
	Close()
}

type zoomMem struct{ scale, cx, cy, aspect float64 }

// setupGUILogging tees the log to a file. A .app launched from Finder has no
// terminal, so without this every camera and import diagnostic the engine
// prints is discarded — which is exactly what you need after a failed import.
func setupGUILogging(logPath string) {
	if logPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		dir := filepath.Join(home, ".local", "share", "fuji-cull", "logs")
		if os.MkdirAll(dir, 0o755) != nil {
			return
		}
		logPath = filepath.Join(dir, fmt.Sprintf("fuji-cull-gui-%s.log",
			time.Now().Format("20060102-150405")))
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	log.Printf("gui: logging to %s", logPath)
}

func main() {
	var o cull.Options
	flag.StringVar(&o.Listen, "listen", "127.0.0.1:8787", "HTTP listen address for the built-in web UI")
	flag.StringVar(&o.BackendName, "backend", "cli", "camera access: cli or dir")
	flag.StringVar(&o.Root, "root", "", "dir backend root")
	flag.StringVar(&o.CameraRoot, "camera-root", "/SLOT 1/DCIM,/SLOT 2/DCIM", "camera DCIM paths")
	flag.StringVar(&o.SessionName, "session", "default", "session name")
	flag.StringVar(&o.CacheDir, "cache-dir", "", "image buffer directory")
	flag.IntVar(&o.Ahead, "ahead", 150, "shots to buffer ahead")
	flag.IntVar(&o.Behind, "behind", 50, "shots to buffer behind")
	flag.IntVar(&o.EvictMargin, "evict-margin", 600, "disk eviction distance")
	flag.IntVar(&o.Batch, "batch", 6, "files per camera invocation")
	flag.StringVar(&o.Dest, "dest", "", "import destination")
	flag.StringVar(&o.ImmichURL, "immich-url", os.Getenv("IMMICH_URL"), "Immich URL")
	flag.StringVar(&o.ImmichKey, "immich-key", os.Getenv("IMMICH_API_KEY"), "Immich API key")
	flag.StringVar(&o.ImmichAlbum, "immich-album", "", "Immich album")
	flag.BoolVar(&o.ImmichStack, "immich-stack", false, "stack RAF+JPG pairs in Immich")
	flag.BoolVar(&o.SkipImmich, "skip-immich", false, "skip Immich")
	flag.IntVar(&o.Retries, "retries", 3, "immich retries")
	flag.IntVar(&o.UploadConc, "upload-concurrency", 4, "parallel uploads")
	flag.IntVar(&o.HashConc, "hash-concurrency", 4, "parallel hashing")
	flag.StringVar(&o.SyncURL, "sync-url", os.Getenv("FUJI_SYNC_URL"), "cross-device sync server URL (or env FUJI_SYNC_URL)")
	flag.StringVar(&o.SyncKey, "sync-key", os.Getenv("FUJI_SYNC_KEY"), "cross-device sync API key (or env FUJI_SYNC_KEY)")
	flag.StringVar(&o.EngineKey, "engine-key", os.Getenv("FUJI_ENGINE_KEY"), "require this key on /api/* to expose the engine on the LAN (or env FUJI_ENGINE_KEY)")
	// Frames are decoded to fit the stage rather than at full resolution, so
	// one costs ~13 MB on a 4K display instead of ~104 MB. That is what makes
	// a window this deep affordable, and a deep window is what makes panning
	// back over shots you just passed instant.
	decodeAhead := flag.Int("decode-ahead", 64, "decoded frames to hold ahead of the cursor (~13 MB RAM each at 4K)")
	decodeBehind := flag.Int("decode-behind", 16, "decoded frames to hold behind the cursor")
	logPath := flag.String("log", "", "log file (default: ~/.local/share/fuji-cull/logs/fuji-cull-gui-<ts>.log)")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	setupGUILogging(*logPath)
	setupBundleEnv()
	startProfiler()
	tuneGC()
	// The sharpness sweep decodes every frame that lands in the buffer; with
	// libjpeg-turbo linked here, it reads just their luma ~5x faster than the
	// engine's portable decoder.
	cull.SharpDecoder = func(path string) (image.Image, error) {
		g, err := turbo.DecodeGrayFile(path)
		if err != nil {
			return nil, err
		}
		return g, nil
	}

	// Prefer native Wayland over XWayland: SDL's X11 driver hands out a GLX
	// context, and mpv's zero-copy VAAPI interop needs EGL — under GLX video
	// silently degrades to vaapi-copy (a full core of copy-back at 4K60).
	if os.Getenv("SDL_VIDEODRIVER") == "" && os.Getenv("WAYLAND_DISPLAY") != "" {
		os.Setenv("SDL_VIDEODRIVER", "wayland")
	}

	app, handler, err := cull.Start(o)
	if err != nil {
		log.Fatalf("%v", err)
	}
	go func() {
		if err := http.ListenAndServe(o.Listen, handler); err != nil {
			log.Printf("http: %v", err)
		}
	}()
	log.Printf("web UI also available at http://%s", o.Listen)

	// The in-process HTTP server also feeds mpv camera-video streams; talk
	// to it over loopback even when listening on a wildcard address.
	apiBase := "http://" + o.Listen
	if host, port, err := net.SplitHostPort(o.Listen); err == nil && (host == "" || host == "0.0.0.0" || host == "::") {
		apiBase = "http://127.0.0.1:" + port
	}

	if err := run(app, apiBase, o.EngineKey, *decodeAhead, *decodeBehind); err != nil {
		log.Fatalf("%v", err)
	}
}

func findMonoFont() string {
	out, err := exec.Command("fc-match", "--format=%{file}", "monospace").Output()
	if err == nil && len(out) > 0 {
		return strings.TrimSpace(string(out))
	}
	// no fontconfig (e.g. macOS): well-known monospace locations
	for _, p := range []string{
		"/System/Library/Fonts/Menlo.ttc",
		"/System/Library/Fonts/Monaco.ttf",
		"/usr/share/fonts/TTF/DejaVuSansMono.ttf",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "/usr/share/fonts/TTF/DejaVuSansMono.ttf"
}

func run(app *cull.App, apiBase, apiKey string, decodeAhead, decodeBehind int) error {
	runtime.LockOSThread()
	if err := sdl.Init(sdl.INIT_VIDEO | sdl.INIT_EVENTS); err != nil {
		return err
	}
	defer sdl.Quit()
	if err := ttf.Init(); err != nil {
		return err
	}
	// GL renderer required for zero-copy video (mpv renders into a shared
	// SDL texture); WINDOW_OPENGL lets us create the second shared context.
	sdl.SetHint(sdl.HINT_RENDER_DRIVER, "opengl")
	// Linear filtering, not SDL's nearest-neighbour default. Every photo is
	// scaled to the stage, so nearest was dropping whole rows and columns to
	// get there — it reads as sharp when the texture is several times the
	// display size (aliasing looks like detail) and as visibly degraded when
	// it is only a little larger. Must be set before any texture is created.
	sdl.SetHint(sdl.HINT_RENDER_SCALE_QUALITY, "1")
	win, err := sdl.CreateWindow("fuji-cull", sdl.WINDOWPOS_CENTERED, sdl.WINDOWPOS_CENTERED,
		1600, 1000, sdl.WINDOW_RESIZABLE|sdl.WINDOW_ALLOW_HIGHDPI|sdl.WINDOW_OPENGL)
	if err != nil {
		return err
	}
	defer win.Destroy()
	ren, err := sdl.CreateRenderer(win, -1, sdl.RENDERER_ACCELERATED|sdl.RENDERER_PRESENTVSYNC)
	if err != nil {
		return err
	}
	defer ren.Destroy()

	// physical drawable pixels per window point (2 on macOS retina)
	if ow, _, err := ren.GetOutputSize(); err == nil {
		if ww, _ := win.GetSize(); ww > 0 && ow > ww {
			dpr = float64(ow) / float64(ww)
			log.Printf("gui: hidpi drawable scale %.2f", dpr)
		}
	}
	loadUserScale()

	fontPath := findMonoFont()

	workers := runtime.NumCPU() - 2
	if workers < 2 {
		workers = 2
	}
	u := &ui{
		app: app, apiBase: apiBase, apiKey: apiKey, ren: ren, win: win, fontPath: fontPath,
		pool:        newDecodePool(app, workers),
		decodeAhead: decodeAhead, decodeBehind: decodeBehind,
		full:  newTexCache(16),
		peaks: newTexCache(8),
		// Must exceed the worst-case visible thumb count (fullscreen grid on
		// a 4K monitor ≈ 500 cells) — an undersized LRU evicts textures that
		// are still on screen and the grid strobes as they cycle back in.
		// ~77 KB GPU each, so generous is cheap.
		thumbs:    newTexCache(1500),
		texts:     newTexCache(256),
		decisions: map[string]string{},
	}
	u.peaker = newPeaker(u.pool)
	if err := u.reloadFonts(); err != nil {
		return fmt.Errorf("font %s: %w", fontPath, err)
	}
	u.loadUserCols()
	log.Printf("gui: %d turbo decode workers", workers)

	// Second GL context, shared with the renderer's, for mpv's zero-copy
	// video path. Falls back to the software render pipeline when the
	// renderer isn't GL (then 4K60 costs ~2.5 cores of copy-back+convert).
	if info, err := ren.GetInfo(); err == nil && strings.HasPrefix(info.Name, "opengl") {
		u.sdlCtx = mpvgl.CurrentContext()
		sdl.GLSetAttribute(sdl.GL_SHARE_WITH_CURRENT_CONTEXT, 1)
		if ctx, err := win.GLCreateContext(); err == nil && u.sdlCtx != nil {
			u.mpvCtx, u.glVideo = ctx, true
			mpvgl.MakeCurrent(unsafe.Pointer(win), u.sdlCtx)
			log.Printf("gui: GL video path active (zero-copy hwdec)")
		} else {
			log.Printf("gui: shared GL context unavailable (%v); software video path", err)
		}
	} else {
		log.Printf("gui: renderer %q is not GL; software video path", info.Name)
	}

	wakeEvent = sdl.RegisterEvents(1)
	u.pool.onDone = func() {
		wakeUI()
		u.peaker.poke() // it may be waiting on this very decode
	}
	u.peaker.onDone = wakeUI

	// Frames are drawn at the display's rate only while something is moving:
	// input in the last moment, a playing video, or frames still arriving to
	// upload. Otherwise the loop waits for input, redrawing at idleFrame so
	// background progress (thumbnails landing, the buffer filling, an import)
	// still shows. Drawing every refresh regardless cost half a core on a Mac
	// with nothing happening: up to 120 full redraws a second of a still frame.
	// Any input wakes the wait instantly — the event is pushed back for the
	// next frame's handlers — and so does finished background work (wakeUI).
	for {
		start := time.Now()
		if !u.frame() {
			break
		}
		if u.busy() {
			// PRESENTVSYNC does not reliably block under native Wayland — sway
			// withholds frame callbacks from unfocused/occluded windows and
			// present returns immediately, spinning this loop at a full core.
			// A frame back suspiciously fast (real vsync paces frames to the
			// refresh period) parks here briefly instead.
			if time.Since(start) < 5*time.Millisecond {
				if ev := sdl.WaitEventTimeout(33); ev != nil {
					sdl.PushEvent(ev)
				}
			}
			continue
		}
		wait := calmFrameMs
		if u.lively() {
			wait = idleFrameMs
		}
		if ev := sdl.WaitEventTimeout(wait); ev != nil {
			if ue, ok := ev.(*sdl.UserEvent); ok && ue.Type == wakeEvent {
				// A wake-up has done its job by ending the wait. Pushed back
				// like input it never leaves the queue: each frame took it,
				// the next wait was handed it again, and the loop ran flat out
				// on a wake-up nobody had sent since.
				wakePending.Store(false)
				u.lastChange = time.Now()
				continue
			}
			sdl.PushEvent(ev)
		}
	}
	return nil
}

const (
	// idleFrameMs is the redraw interval with nothing moving but background
	// work under way: quick enough that progress reads as live.
	idleFrameMs = 100
	// calmFrameMs is the interval once nothing drawn has changed for
	// calmAfter: the header's blink and timed notes still keep their time.
	calmFrameMs = 500
	calmAfter   = 2 * time.Second
	// activeLinger keeps full-rate drawing going this long after the last
	// input — past the full-resolution settle and any trailing wheel events.
	activeLinger = time.Second
	// refreshEvery is how often the engine's whole-card snapshots (buffer,
	// thumbnail, orientation and Immich states; decisions synced from other
	// devices) are re-read.
	refreshEvery = 500 * time.Millisecond
)

// wakeEvent is the SDL event type background work pushes to end an idle wait;
// wakePending collapses a burst of finished decodes into one.
var (
	wakeEvent   uint32
	wakePending atomic.Bool
)

// wakeUI asks the render loop for a frame now. Safe from any goroutine.
func wakeUI() {
	if wakeEvent == 0 || wakeEvent == ^uint32(0) || !wakePending.CompareAndSwap(false, true) {
		return
	}
	sdl.PushEvent(&sdl.UserEvent{Type: wakeEvent})
}

// busy reports whether the next frame should follow straight on, paced by
// vsync, rather than wait for input.
func (u *ui) busy() bool {
	return u.frameWork || time.Since(u.lastInput) < activeLinger || u.videoPlaying()
}

// lively: background work is changing what is drawn, or about to — redraw
// often enough that it reads as live.
func (u *ui) lively() bool {
	return u.shots == nil || // discovery progress
		time.Since(u.lastChange) < calmAfter ||
		u.camBulkSick || u.camPartSick || // the alert blinks
		u.app.ImportState().Running
}

// snapSig summarises an engine snapshot: if it has not moved, nothing the
// snapshots feed (stripes, badges, header counters) has either.
type snapSig struct {
	thumbHave, thumbHealing, mdKnown int
	ready, fetching, failed, immich  int
	keep, reject, focusBest          int
	bulkSick, partSick               bool
}

func (u *ui) snapshotSig() snapSig {
	sig := snapSig{thumbHave: u.thumbHave, thumbHealing: u.thumbHealing, mdKnown: u.mdKnown,
		keep: u.keepN, reject: u.rejectN, focusBest: len(u.focusBest),
		bulkSick: u.camBulkSick, partSick: u.camPartSick}
	for _, st := range u.fetchStates {
		switch st {
		case "ready":
			sig.ready++
		case "fetching":
			sig.fetching++
		case "failed":
			sig.failed++
		}
	}
	for i := 0; i < len(u.immich); i++ {
		if u.immich[i] == '1' {
			sig.immich++
		}
	}
	return sig
}

// videoPlaying: a clip is on screen and running, so every refresh may carry a
// new frame.
func (u *ui) videoPlaying() bool {
	return u.mpv != nil && u.videoID != "" && u.mode != modeGrid && !u.mpv.Paused()
}

// tuneGC trades a little collector time for a lot of memory. Nearly all of
// this process's heap is decoded frames — tens of megabytes each, and pointer-
// free, so a collection never has to scan them and costs next to nothing. But
// Go's default target lets the heap reach twice what is live before collecting,
// and with ~2 GB of frames live that held 6 GB after browsing thirty shots.
// GOGC in the environment still wins.
func tuneGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(25)
	}
}

/* ── per-frame ────────────────────────────────────────────── */

func (u *ui) frame() bool {
	u.frameWork = false
	for ev := sdl.PollEvent(); ev != nil; ev = sdl.PollEvent() {
		if ue, ok := ev.(*sdl.UserEvent); ok && ue.Type == wakeEvent {
			wakePending.Store(false)
			u.lastChange = time.Now()
			continue
		}
		u.lastInput = time.Now()
		if !u.handleEvent(ev) {
			return false
		}
	}

	if u.shots == nil && u.app.Ready() {
		u.shots = u.app.Shots()
		u.decisions = u.app.Decisions()
		u.decisionsDirty = true
		u.cursor = u.app.Cursor()
		if u.cursor < 0 || u.cursor >= len(u.shots) {
			u.cursor = 0
		}
		u.impDest, u.impAlbum = u.app.Defaults()
	}

	// window resize: refit the viewer transform (zoomMem preserved)
	if w, h := u.outSize(); w != u.lastWinW || h != u.lastWinH {
		u.lastWinW, u.lastWinH = w, h
		u.curTexID = ""
	}

	u.ren.SetDrawColor(colBG.R, colBG.G, colBG.B, 255)
	u.ren.Clear()

	if u.shots != nil && u.cursor < len(u.shots) {
		u.full.protect = u.shots[u.cursor].ID
	}
	if u.shots == nil {
		stage, files, errMsg := u.app.Discovery()
		msg := "READING CAMERA INDEX"
		sub := fmt.Sprintf("%s · %d files", stage, files)
		if errMsg != "" {
			// Discovery retries forever; failure means no camera right now.
			msg, sub = "WAITING FOR CAMERA", errMsg+" — retrying"
		}
		w, h := u.outSize()
		u.text(u.font, msg, colDim, w/2, h/2-sc(14), true)
		u.text(u.fontSm, sub, colDim, w/2, h/2+sc(12), true)
	} else {
		u.frameN++
		if u.fetchStates == nil || time.Since(u.lastRefresh) >= refreshEvery {
			u.lastRefresh = time.Now()
			u.fetchStates = u.app.FetchStates()
			u.orients = u.app.Orientations()
			u.immich = u.app.ImmichStates()
			u.camBulkSick, u.camPartSick = u.app.CameraSick()
			// adopt cross-device synced decisions — only when they changed:
			// the copy and the recount are each a walk of the whole map
			if d, rev := u.app.DecisionsSince(u.decisionsRev); d != nil {
				u.decisions, u.decisionsRev = d, rev
				u.countDecisions()
			}
			// Refreshed on the same tick: the set grows as the sharpness
			// worker scores more frames, so a burst gains its winner while
			// you are looking at it.
			u.focusBest = u.app.FocusBest()
			u.countSnapshots()
			if sig := u.snapshotSig(); sig != u.lastSig {
				u.lastSig, u.lastChange = sig, u.lastRefresh
			}
		}
		if u.decisionsDirty {
			u.countDecisions()
		}
		u.updateWants()
		// The stage is what every fitted decode is sized against. The shot on
		// screen gets a full-resolution one as soon as the cursor settles on
		// it, so what is actually being looked at is never a rendition — a
		// fitted frame is for getting past, not for judging. Panning stays
		// cheap because the upgrade only starts once you stop.
		st := u.stageRect()
		u.pool.SetBox(int(st.W), int(st.H))
		if u.cursor != u.lastCursor {
			if u.lastCursor >= 0 && u.lastCursor < len(u.shots) {
				u.prevShot = u.shots[u.lastCursor].ID
			}
			u.lastCursor, u.cursorSince = u.cursor, time.Now()
			u.shedFull()
		}
		if u.mode != modeGrid && u.cursor < len(u.shots) {
			if cur := u.shots[u.cursor]; cur.Kind == "photo" &&
				(u.peaking || u.scale > u.fit+1e-4 || time.Since(u.cursorSince) > fullResSettle) {
				u.pool.WantFull(cur.ID)
			}
		}
		// A 104 MB photo texture upload mid-playback stalls the render
		// thread and stutters the video: photos wait until playback stops.
		videoPlaying := u.mode == modeViewer && u.cursor < len(u.shots) &&
			u.shots[u.cursor].Kind == "video" && u.videoID != ""
		if !videoPlaying {
			u.uploadReady()
		}
		switch u.mode {
		case modeGrid:
			u.drawGrid()
			u.drawHeader()
		case modeImport:
			u.drawViewer()
			u.drawHeader()
			u.drawStrip()
			u.drawImportPanel()
		case modeSettings:
			// keep whatever you opened it from underneath, so closing the
			// panel puts you back exactly where you were
			if u.setPrevMode == modeGrid {
				u.drawGrid()
				u.drawHeader()
			} else {
				u.drawViewer()
				u.drawHeader()
				u.drawStrip()
			}
			u.drawSettings()
		default:
			u.drawViewer()
			u.drawHeader()
			u.drawStrip()
		}
		if time.Now().Before(u.rescanMsgUntil) {
			w, h := u.outSize()
			u.text(u.font, "catalog cache dropped — restart to re-index the card", colAmber, w/2, h/2, true)
		}
		if u.mode == modeViewer || u.mode == modeGrid {
			u.drawNotes()
		}
	}

	u.ren.Present()
	return true
}

// updateWants hands the decode pool the priority window around the cursor.
func (u *ui) updateWants() {
	var ids []string
	add := func(i int) {
		if i >= 0 && i < len(u.shots) && u.shots[i].Kind == "photo" {
			ids = append(ids, u.shots[i].ID)
		}
	}
	add(u.cursor)
	// Forward-biased: scrubbing is directional, so most of the runway goes
	// ahead of the cursor.
	max := u.decodeAhead
	if u.decodeBehind > max {
		max = u.decodeBehind
	}
	for d := 1; d <= max; d++ {
		if d <= u.decodeAhead {
			add(u.cursor + d)
		}
		if d <= u.decodeBehind {
			add(u.cursor - d)
		}
	}
	u.pool.SetWant(ids)
	keep := map[string]bool{}
	for _, id := range ids {
		keep[id] = true
	}
	u.pool.Prune(keep)
}

// uploadReady moves at most one decoded frame into a GPU texture per frame.
func (u *ui) uploadReady() {
	check := func(i int) bool {
		if i < 0 || i >= len(u.shots) || u.shots[i].Kind != "photo" {
			return false
		}
		id := u.shots[i].ID
		d := u.pool.Get(id)
		if d == nil || d.err != nil || d.img == nil {
			return false
		}
		old := u.full.get(id)
		if old != nil && int32(d.img.W) <= old.w {
			return false // nothing sharper has arrived
		}
		te, err := uploadRGBA(u.ren, d.img)
		if err != nil {
			return false
		}
		te.full = d.fullJob
		u.full.put(id, te) // frees the texture it displaces
		return true
	}
	uploads := 0
	tryUp := func(i int) bool {
		if check(i) {
			uploads++
			u.frameWork = true // more may be waiting behind these
		}
		return uploads >= 2
	}
	if tryUp(u.cursor) {
		return
	}
	for d := 1; d <= 6; d++ {
		if tryUp(u.cursor+d) || tryUp(u.cursor-d) {
			return
		}
	}
}

/* ── viewer draw + transform ──────────────────────────────── */

// outSize is the renderer drawable size in physical pixels (differs from
// the window size on macOS retina).
func (u *ui) outSize() (int32, int32) {
	w, h, err := u.ren.GetOutputSize()
	if err != nil {
		return u.win.GetSize()
	}
	return w, h
}

func (u *ui) stageRect() sdl.Rect {
	w, h := u.outSize()
	return sdl.Rect{X: sc(10), Y: sc(44), W: w - sc(20), H: h - sc(44) - sc(66)}
}

func (u *ui) drawViewer() {
	s := u.shots[u.cursor]
	st := u.stageRect()

	if s.Kind == "video" {
		u.drawVideo(st)
		return
	}

	te := u.full.get(s.ID)
	if te == nil {
		// The shot's own thumbnail first; only if there is none does the
		// previous frame stay up, which at least avoids a full-screen flash
		// per navigation (that reads as strobing).
		if last := u.full.get(u.lastTexID); !u.drawThumbFill(s.ID, u.cursor, st) && last != nil {
			lw, lh := last.nat()
			dst := sdl.FRect{
				X: float32(float64(st.X) + u.tx), Y: float32(float64(st.Y) + u.ty),
				W: float32(float64(lw) * u.scale), H: float32(float64(lh) * u.scale),
			}
			u.ren.SetClipRect(&st)
			u.ren.CopyF(last.tex, nil, &dst)
			u.ren.SetClipRect(nil)
		}
		d := u.pool.Get(s.ID)
		msg := "BUFFERING " + s.Base
		if d != nil && d.err != nil {
			msg = "FETCH FAILED — retrying " + s.Base
		}
		u.text(u.font, msg, colDim, st.X+st.W/2, st.Y+st.H-30, true)
		return
	}

	if u.curTexID != s.ID {
		u.mountTexture(s.ID, te, st)
		u.lastTexID = s.ID
	}
	tw, th := te.nat()
	dst := sdl.FRect{
		X: float32(float64(st.X) + u.tx), Y: float32(float64(st.Y) + u.ty),
		W: float32(float64(tw) * u.scale), H: float32(float64(th) * u.scale),
	}
	u.ren.SetClipRect(&st)
	u.ren.CopyF(te.tex, nil, &dst)
	// Focus peaking shares the photo's exact dst rect, so the edges stay
	// registered to the pixels underneath at any zoom or pan.
	if u.peaking {
		if pt := u.peakTex(s.ID, st); pt != nil {
			u.ren.CopyF(pt.tex, nil, &dst)
		}
	}
	u.ren.SetClipRect(nil)

	// decision frame + badge
	if d := u.decisions[s.ID]; d != "" {
		c := colKeep
		if d == "reject" {
			c = colReject
		}
		u.ren.SetDrawColor(c.R, c.G, c.B, 255)
		u.ren.DrawRect(&st)
		u.text(u.font, strings.ToUpper(d), c, st.X+18, st.Y+14, false)
	}
	if u.scale > u.fit+1e-4 {
		u.text(u.font, fmt.Sprintf("%d%%", int(u.scale*100+0.5)), colAmber, st.X+st.W-70, st.Y+14, false)
	}
	// Sharpest frame of its burst. Only ever shown for a genuine burst, so it
	// is a claim about comparable frames rather than a raw score.
	if u.focusBest[s.ID] {
		u.text(u.fontSm, "SHARPEST OF BURST", colKeep, st.X+18, st.Y+st.H-sc(30), false)
	}
	if u.peaking {
		u.text(u.fontSm, "PEAKING", colAmber, st.X+st.W-sc(110), st.Y+st.H-sc(30), false)
	}
	// What is on screen is the camera's own rendering; say when a raw rides
	// along with it, since that is what a keep will import.
	if alt := u.app.AltRendition(s.ID); alt != "" {
		u.text(u.fontSm, alt+"+"+s.DisplayExt(), colImmich, st.X+sc(18), st.Y+sc(38), false)
	}
}

func (u *ui) mountTexture(id string, te *texEntry, st sdl.Rect) {
	u.curTexID = id
	u.natW, u.natH = te.nat()
	u.fit = minf(float64(st.W)/float64(u.natW), float64(st.H)/float64(u.natH))
	if u.fit > 1 {
		u.fit = 1
	}
	aspect := float64(u.natW) / float64(u.natH)
	if u.zoomMem != nil && absf(u.zoomMem.aspect-aspect) < 0.01 {
		u.scale = maxf(u.fit, minf(8, u.zoomMem.scale))
		u.tx = float64(st.W)/2 - u.zoomMem.cx*float64(u.natW)*u.scale
		u.ty = float64(st.H)/2 - u.zoomMem.cy*float64(u.natH)*u.scale
	} else {
		u.zoomMem = nil
		u.scale = u.fit
	}
	u.clampPan(st)
}

func (u *ui) clampPan(st sdl.Rect) {
	w := float64(u.natW) * u.scale
	h := float64(u.natH) * u.scale
	if w <= float64(st.W) {
		u.tx = (float64(st.W) - w) / 2
	} else {
		u.tx = minf(0, maxf(float64(st.W)-w, u.tx))
	}
	if h <= float64(st.H) {
		u.ty = (float64(st.H) - h) / 2
	} else {
		u.ty = minf(0, maxf(float64(st.H)-h, u.ty))
	}
	// persist zoom for same-aspect neighbours
	if u.scale > u.fit+1e-4 {
		u.zoomMem = &zoomMem{
			scale:  u.scale,
			cx:     (float64(st.W)/2 - u.tx) / u.scale / float64(u.natW),
			cy:     (float64(st.H)/2 - u.ty) / u.scale / float64(u.natH),
			aspect: float64(u.natW) / float64(u.natH),
		}
	} else {
		u.zoomMem = nil
	}
}

func (u *ui) zoomAt(px, py float64, newScale float64) {
	st := u.stageRect()
	newScale = maxf(u.fit, minf(8, newScale))
	ix := (px - u.tx) / u.scale
	iy := (py - u.ty) / u.scale
	u.tx = px - ix*newScale
	u.ty = py - iy*newScale
	u.scale = newScale
	u.clampPan(st)
}

/* ── header + strip ───────────────────────────────────────── */

func (u *ui) drawHeader() {
	w, _ := u.outSize()
	u.fillRect(sdl.Rect{X: 0, Y: 0, W: w, H: sc(38)}, colPanel)
	u.drawCog(w-sc(22), sc(19), sc(7))
	s := u.shots[u.cursor]
	u.text(u.font, fmt.Sprintf("%04d/%04d", u.cursor+1, len(u.shots)), colFG, sc(14), sc(10), false)
	name := fmt.Sprintf("%s / %s", s.Folder, s.Base)
	u.text(u.font, name, colFG, w/2, sc(10), true)
	keep, rej := u.keepN, u.rejectN
	u.text(u.font, fmt.Sprintf("K %d   X %d   · %d", keep, rej, len(u.shots)-keep-rej), colDim, w-sc(260), sc(10), false)
	if u.thumbHave < u.thumbTotal {
		label := fmt.Sprintf("TH %d/%d", u.thumbHave, u.thumbTotal)
		if u.thumbHealing > 0 {
			label += fmt.Sprintf(" · %d healing", u.thumbHealing)
		}
		u.text(u.fontSm, label, colDim, w-sc(470), sc(12), false)
	}
	if u.mdKnown < u.mdTotal {
		u.text(u.fontSm, fmt.Sprintf("MD %d/%d", u.mdKnown, u.mdTotal), colDim, w-sc(640), sc(12), false)
	}
	if u.camBulkSick || u.camPartSick {
		// Camera breaker: blink so a wedged link is unmissable mid-cull.
		label := "CAMERA SICK · POWER-CYCLE"
		if !u.camBulkSick {
			label = "CAMERA PARTIAL-READS SICK · POWER-CYCLE"
		}
		if blinkOn() {
			u.text(u.fontSm, label, colReject, w-sc(870), sc(12), false)
		}
	}
}

func (u *ui) drawStrip() {
	w, h := u.outSize()
	stripY := h - sc(62)
	u.fillRect(sdl.Rect{X: 0, Y: stripY, W: w, H: sc(62)}, colPanel)

	pitch := sc(26) + sc(2)
	visible := int(w/pitch) + 2
	first := u.cursor - visible/2
	for i := 0; i < visible; i++ {
		idx := first + i
		if idx < 0 || idx >= len(u.shots) {
			continue
		}
		s := u.shots[idx]
		x := int32(i)*pitch + (w-int32(visible)*pitch)/2
		r := sdl.Rect{X: x, Y: stripY + sc(8), W: sc(26), H: sc(40)}
		u.fillRect(r, colTickBG)
		if tp, ok := u.app.ThumbPathIfReady(s.ID); ok {
			if te := u.thumbTex(s.ID, tp, u.orientAt(idx)); te != nil {
				// cover-fit the (upright) thumb into the tick
				src := coverSrc(te.w, te.h, sc(26), sc(40))
				u.ren.Copy(te.tex, &src, &r)
			}
		}
		// pipeline stripe: amber video, cyan decoded in GPU pipeline,
		// blue buffered on disk from the camera
		var stripe *sdl.Color
		if s.Kind == "video" {
			stripe = &colAmber
		} else if d := u.pool.Get(s.ID); d != nil && d.img != nil {
			stripe = &colDecoded
		} else if u.fetchStates[s.ID] == "ready" {
			stripe = &colBuffered
		}
		if stripe != nil {
			u.fillRect(sdl.Rect{X: x, Y: stripY + sc(8), W: sc(26), H: sc(3)}, *stripe)
		}
		// already-on-Immich badge (top-right corner)
		if idx < len(u.immich) && u.immich[idx] == '1' {
			u.fillRect(sdl.Rect{X: x + sc(26) - sc(8), Y: stripY + sc(13), W: sc(6), H: sc(6)}, colKeep)
		}
		// decision bar
		if d := u.decisions[s.ID]; d != "" {
			c := colKeep
			if d == "reject" {
				c = colReject
			}
			u.fillRect(sdl.Rect{X: x, Y: stripY + sc(8) + sc(40) - sc(4), W: sc(26), H: sc(4)}, c)
		}
		if idx == u.cursor {
			u.ren.SetDrawColor(colFG.R, colFG.G, colFG.B, 255)
			out := sdl.Rect{X: r.X - sc(2), Y: r.Y - sc(2), W: r.W + sc(4), H: r.H + sc(4)}
			u.ren.DrawRect(&out)
		}
	}
	u.text(u.fontSm, "A/D ←→ nav   W/K keep   S/X reject   E/C clear   ⇧C clear all keeps   U undo   G next   T grid   I import   F peaking   L video   Z 1:1   Space pause   ,/. seek   ⌘, settings   Ctrl+Q quit", colDim, w/2, h-sc(16), true)
}

// countSnapshots derives the header's progress counters from the snapshots
// just taken — over the whole card, so twice a second rather than per frame.
func (u *ui) countSnapshots() {
	states, have := u.app.ThumbProgress()
	u.thumbHave, u.thumbTotal, u.thumbHealing = have, 0, 0
	for i := 0; i < len(states); i++ {
		if states[i] != '-' {
			u.thumbTotal++
		}
		if states[i] == '2' {
			u.thumbHealing++
		}
	}
	u.mdKnown, u.mdTotal = 0, 0
	for i := 0; i < len(u.orients); i++ {
		if c := u.orients[i]; c != '-' {
			u.mdTotal++
			if c != '0' {
				u.mdKnown++
			}
		}
	}
}

// countDecisions recounts keeps and rejects after u.decisions changes.
// editedDecisions notes a local change to u.decisions: recount, and take the
// engine's whole map at the next refresh.
func (u *ui) editedDecisions() {
	u.decisionsDirty = true
	u.decisionsRev = ""
}

func (u *ui) countDecisions() {
	u.keepN, u.rejectN = 0, 0
	for _, d := range u.decisions {
		if d == "keep" {
			u.keepN++
		} else {
			u.rejectN++
		}
	}
	u.decisionsDirty = false
}

// blinkOn is the phase of the half-second blink alerts use. Clock-driven: a
// frame counter blinks at whatever rate frames happen to be drawn.
func blinkOn() bool { return time.Now().UnixMilli()/500%2 == 0 }

// shedFull lets go of the native-size frames the cursor has moved away from,
// decoded and uploaded alike. A settled-on 26 MP frame is decoded and uploaded
// at every pixel (~104 MB each side) so zooming is instant, and both caches
// kept each one until the window or LRU order reached it: 8 GB footprint after
// browsing thirty shots, 1.4 GB of it textures, for frames drawn at a quarter
// of that resolution if at all. The shot being looked at and the one just left
// keep theirs, so flicking back to compare stays instant; any other gets its
// stage-sized frame back from the decode window.
func (u *ui) shedFull() {
	cur := ""
	if u.cursor >= 0 && u.cursor < len(u.shots) {
		cur = u.shots[u.cursor].ID
	}
	u.pool.KeepFull(cur, u.prevShot)
	for id, te := range u.full.m {
		if te.full && id != cur && id != u.prevShot {
			u.full.drop(id)
		}
	}
}

func coverSrc(tw, th, dw, dh int32) sdl.Rect {
	ta := float64(tw) / float64(th)
	da := float64(dw) / float64(dh)
	if ta > da { // source wider: crop sides
		cw := int32(float64(th) * da)
		return sdl.Rect{X: (tw - cw) / 2, Y: 0, W: cw, H: th}
	}
	ch := int32(float64(tw) / da)
	return sdl.Rect{X: 0, Y: (th - ch) / 2, W: tw, H: ch}
}

// orientAt is the shot's EXIF orientation per the server store (1 = upright
// or unknown). Thumb files carry no EXIF, so rotation is applied here.
// reloadFonts opens the UI fonts at the current effective scale.
func (u *ui) reloadFonts() error {
	f, err := ttf.OpenFont(u.fontPath, int(15*dpr*userScale+0.5))
	if err != nil {
		return err
	}
	fs, err := ttf.OpenFont(u.fontPath, int(12*dpr*userScale+0.5))
	if err != nil {
		f.Close()
		return err
	}
	if u.font != nil {
		u.font.Close()
	}
	if u.fontSm != nil {
		u.fontSm.Close()
	}
	u.font, u.fontSm = f, fs
	return nil
}

// applyScale re-derives everything that depends on the UI scale after a
// Ctrl+/- change: fonts, cached text textures, and the viewer fit.
func (u *ui) applyScale() {
	if userScale < 0.5 {
		userScale = 0.5
	}
	if userScale > 3 {
		userScale = 3
	}
	if err := u.reloadFonts(); err != nil {
		log.Printf("gui: font reload: %v", err)
	}
	u.texts.flush()
	u.curTexID = "" // refit the viewer to the new stage rect
	saveUserScale()
}

func (u *ui) orientAt(idx int) int {
	if idx >= 0 && idx < len(u.orients) && u.orients[idx] > '1' && u.orients[idx] <= '8' {
		return int(u.orients[idx] - '0')
	}
	return 1
}

func (u *ui) thumbTex(id, path string, orient int) *texEntry {
	if te := u.thumbs.get(id); te != nil {
		if te.orient == orient {
			return te
		}
		u.thumbs.drop(id) // orientation arrived after caching: re-decode upright
	}
	if t, bad := u.thumbBad[id]; bad && time.Since(t) < 30*time.Second {
		return nil // corrupt on disk; recheck occasionally (sweep may replace it)
	}
	u.frameWork = true
	img, err := turbo.DecodeFile(path)
	if err != nil {
		if u.thumbBad == nil {
			u.thumbBad = map[string]time.Time{}
		}
		u.thumbBad[id] = time.Now()
		return nil
	}
	delete(u.thumbBad, id)
	te, err := uploadRGBA(u.ren, img.Normalize(orient))
	if err != nil {
		return nil
	}
	te.orient = orient
	te.pic = thumbContent(img)
	u.thumbs.put(id, te)
	return te
}

// thumbContent locates the photograph inside an EXIF thumbnail. Fuji fits a
// 3:2 frame into a 4:3 thumbnail and pads the rest black, so a thumbnail used
// at any aspect but its own shows bars. Only a thin, uniformly black margin
// is trimmed: a genuinely dark sky is a photograph, not padding.
func thumbContent(img *turbo.Image) sdl.Rect {
	whole := sdl.Rect{W: int32(img.W), H: int32(img.H)}
	if img.W < 8 || img.H < 8 {
		return whole
	}
	limit := img.H / 5 // 3:2 in 4:3 costs 11% a side; past that it is content
	// A bar is not quite zero: JPEG ringing at the edge of the picture lifts
	// it a little, measurably so at this size.
	const barLevel = 24
	dark := func(y int) bool {
		row := y * img.W * 4
		for x := 0; x < img.W; x++ {
			p := row + x*4
			if img.Pix[p] > barLevel || img.Pix[p+1] > barLevel || img.Pix[p+2] > barLevel {
				return false
			}
		}
		return true
	}
	top := 0
	for top < limit && dark(top) {
		top++
	}
	bot := img.H - 1
	for img.H-1-bot < limit && dark(bot) {
		bot--
	}
	// Padding is thin and sits on both sides. Darkness running to the cap, or
	// down one side only, is the photograph — cropping off a night sky would
	// be a worse lie than leaving a black bar.
	head, tail := top, img.H-1-bot
	if head == 0 || tail == 0 || head >= limit || tail >= limit || head-tail > 2 || tail-head > 2 {
		return whole
	}
	// The row where bar meets picture holds a blend of the two; it goes with
	// the bar, or it shows as a dark line across the frame.
	top++
	bot--
	return sdl.Rect{Y: int32(top), W: int32(img.W), H: int32(bot - top + 1)}
}

// drawThumbFill paints the shot's own thumbnail across the stage while its
// full frame is still coming off the camera. Outrunning the buffer is normal
// rather than exceptional — a frame is ~10 MB and MTP carries about four a
// second, so any brisk pan gets ahead of it — and showing the RIGHT photo
// coarsely beats showing the previous one sharply: the strip, the grid and
// the viewer then never disagree about where the cursor is.
func (u *ui) drawThumbFill(id string, idx int, st sdl.Rect) bool {
	tp, ok := u.app.ThumbPathIfReady(id)
	if !ok {
		return false
	}
	te := u.thumbTex(id, tp, u.orientAt(idx))
	if te == nil {
		return false
	}
	src := te.picRect()
	fit := minf(float64(st.W)/float64(src.W), float64(st.H)/float64(src.H))
	w, h := float64(src.W)*fit, float64(src.H)*fit
	dst := sdl.Rect{
		X: st.X + int32((float64(st.W)-w)/2), Y: st.Y + int32((float64(st.H)-h)/2),
		W: int32(w), H: int32(h),
	}
	u.ren.Copy(te.tex, &src, &dst)
	return true
}

/* ── input ────────────────────────────────────────────────── */

func (u *ui) handleEvent(ev sdl.Event) bool {
	switch e := ev.(type) {
	case *sdl.QuitEvent:
		return false
	case *sdl.TextInputEvent:
		if u.mode == modeImport {
			// The I that opened the panel arrives again as a TEXTINPUT once
			// StartTextInput is active; drop text from that same keypress or
			// the dest field (persisted since import defaults) grows an "i"
			// per session.
			if e.Timestamp-u.impOpenTs > 20 {
				u.importText(e.GetText())
			}
		}
		if u.mode == modeSettings {
			// same trick: the comma that opened the panel would otherwise be
			// typed straight into the URL field
			if e.Timestamp-u.setOpenTs > 20 {
				u.settingsText(e.GetText())
			}
		}
		return true
	case *sdl.KeyboardEvent:
		if e.Type != sdl.KEYDOWN || u.shots == nil {
			return true
		}
		if u.mode == modeImport {
			u.importKey(e)
			return true
		}
		if u.mode == modeSettings {
			u.settingsKey(e)
			return true
		}
		if u.clearKeepsKey(e) {
			return true
		}
		if u.mode == modeGrid {
			switch e.Keysym.Sym {
			case sdl.K_t, sdl.K_ESCAPE, sdl.K_RETURN:
				u.mode = modeViewer
				return true
			case sdl.K_UP:
				u.gridRowStep(-1)
				return true
			case sdl.K_DOWN:
				u.gridRowStep(1)
				return true
			case sdl.K_PAGEUP:
				u.gridDayJump(-1)
				return true
			case sdl.K_PAGEDOWN:
				u.gridDayJump(1)
				return true
			case sdl.K_LEFTBRACKET:
				u.setUserCols(u.gridColCount() - 1) // fewer cols = bigger thumbs
				return true
			case sdl.K_RIGHTBRACKET:
				u.setUserCols(u.gridColCount() + 1)
				return true
			}
		}
		switch e.Keysym.Sym {
		case sdl.K_q:
			// Ctrl+Q quits; bare Q is ignored — W (keep) is its neighbour
			// and a one-handed mistype must not kill the app.
			if e.Keysym.Mod&sdl.KMOD_CTRL != 0 {
				return false
			}
		case sdl.K_ESCAPE:
			if u.scale > u.fit+1e-4 {
				u.scale = u.fit
				u.zoomMem = nil
				u.clampPan(u.stageRect())
			}
		// WASD cluster: navigate, keep, reject and clear with one hand
		// (arrows and K/X/C stay as synonyms).
		case sdl.K_RIGHT, sdl.K_d:
			u.nav(u.cursor + 1)
		case sdl.K_LEFT, sdl.K_h, sdl.K_a:
			u.nav(u.cursor - 1)
		case sdl.K_HOME:
			u.nav(0)
		case sdl.K_END:
			u.nav(len(u.shots) - 1)
		case sdl.K_k, sdl.K_w:
			u.decide("keep")
		case sdl.K_x, sdl.K_s:
			u.decide("reject")
		case sdl.K_c, sdl.K_e:
			u.decide("")
		case sdl.K_u:
			u.undoLast()
		case sdl.K_f:
			// Focus peaking. Overlays are full-frame bitmaps, so drop them on
			// the way out rather than holding a second set per frame.
			u.peaking = !u.peaking
			if !u.peaking {
				u.peaks.flush()
			}
		// Ctrl +/-/0: UI zoom (persisted)
		case sdl.K_EQUALS, sdl.K_KP_PLUS:
			if e.Keysym.Mod&sdl.KMOD_CTRL != 0 {
				userScale *= 1.1
				u.applyScale()
			}
		case sdl.K_MINUS, sdl.K_KP_MINUS:
			if e.Keysym.Mod&sdl.KMOD_CTRL != 0 {
				userScale /= 1.1
				u.applyScale()
			}
		case sdl.K_0:
			if e.Keysym.Mod&sdl.KMOD_CTRL != 0 {
				userScale = 1
				u.applyScale()
			}
		case sdl.K_g:
			u.nextUndecided()
		case sdl.K_t:
			if u.mode == modeGrid {
				u.mode = modeViewer
			} else {
				u.mode = modeGrid
			}
		case sdl.K_i:
			u.mode = modeImport
			u.impOpenTs = e.Timestamp
			_, _, _, _, u.immichReady = u.app.ImmichSettings()
			u.impImmich = u.immichReady // upload by default when it's possible
			u.impKeep = true            // never discard local copies unasked
			u.impReimport = false       // a fresh event is the common case
			sdl.StartTextInput()
		case sdl.K_l:
			s := u.shots[u.cursor]
			if s.Kind == "video" {
				u.app.EnsureVideo(s.ID)
			} else {
				u.nav(u.cursor + 1)
			}
		case sdl.K_r:
			if e.Keysym.Mod&sdl.KMOD_CTRL != 0 {
				// Ctrl+R: drop the catalog cache; re-index on next launch.
				if u.app.Rescan() {
					u.rescanMsgUntil = time.Now().Add(4 * time.Second)
				}
				break
			}
			s := u.shots[u.cursor]
			u.pool.mu.Lock()
			delete(u.pool.done, s.ID)
			u.pool.mu.Unlock()
		case sdl.K_COMMA:
			// Cmd+, is Preferences on macOS; bare comma stays video seek.
			if e.Keysym.Mod&sdl.KMOD_GUI != 0 {
				u.openSettings()
				u.setOpenTs = e.Timestamp
			} else if u.mpv != nil && u.videoID != "" {
				u.mpv.Seek(-5)
			}
		case sdl.K_PERIOD:
			if u.mpv != nil && u.videoID != "" {
				u.mpv.Seek(5)
			}
		case sdl.K_z:
			st := u.stageRect()
			if u.scale > u.fit+1e-4 {
				u.scale = u.fit
			} else {
				u.zoomAt(float64(st.W)/2, float64(st.H)/2, 1)
			}
			u.clampPan(st)
		case sdl.K_SPACE:
			if u.shots[u.cursor].Kind == "video" && u.mpv != nil {
				u.mpv.SetPause(!u.mpv.Paused())
			} else {
				st := u.stageRect()
				if u.scale > u.fit+1e-4 {
					u.scale = u.fit
				} else {
					u.zoomAt(float64(st.W)/2, float64(st.H)/2, 1)
				}
				u.clampPan(st)
			}
		}
	case *sdl.MouseWheelEvent:
		if u.shots == nil {
			return true
		}
		dy, ok := wheelDelta(e)
		if !ok {
			return true // mis-scaled duplicate stream; applying it lurches the view
		}
		dt := u.wheelBudget()
		if u.mode == modeGrid {
			u.gridScrollY -= int32(wheelStep(dy, dt, scrollClicksPerSec) * float64(sc(90)))
			if u.gridScrollY < 0 {
				u.gridScrollY = 0
			}
			return true
		}
		if u.curTexID == "" {
			return true
		}
		dy = wheelStep(dy, dt, zoomClicksPerSec)
		pmx, pmy, _ := sdl.GetMouseState()
		st := u.stageRect()
		u.zoomAt(float64(pmx)*dpr-float64(st.X), float64(pmy)*dpr-float64(st.Y), u.scale*zoomFactor(dy))
	case *sdl.MouseButtonEvent:
		if e.Button == sdl.BUTTON_LEFT && u.shots != nil {
			if e.Type == sdl.MOUSEBUTTONDOWN {
				mx, my := int32(float64(e.X)*dpr+0.5), int32(float64(e.Y)*dpr+0.5)
				if ptIn(u.cogRect, mx, my) {
					// clicking it again closes, like any toggle button
					if u.mode == modeSettings {
						u.mode = u.setPrevMode
						sdl.StopTextInput()
					} else {
						u.openSettings()
					}
					return true
				}
				if u.mode == modeGrid {
					if u.scrubHit(mx) {
						u.scrubDrag = true
						u.scrubTo(my)
						return true
					}
					if idx := u.gridClick(mx, my); idx >= 0 {
						if idx == u.cursor {
							u.mode = modeViewer // second click on selected opens it
						}
						u.nav(idx)
					}
					return true
				}
				// filmstrip click-to-jump
				_, h := u.outSize()
				if my > h-sc(62) {
					if idx := u.stripClick(mx); idx >= 0 {
						u.nav(idx)
					}
					return true
				}
				// video seek-bar click
				s := u.shots[u.cursor]
				if s.Kind == "video" && u.mpv != nil && u.videoBar.W > 0 &&
					my >= u.videoBar.Y-sc(6) && my <= u.videoBar.Y+u.videoBar.H+sc(6) &&
					mx >= u.videoBar.X && mx <= u.videoBar.X+u.videoBar.W {
					_, dur := u.mpv.Position()
					frac := float64(mx-u.videoBar.X) / float64(u.videoBar.W)
					u.mpv.Seek(frac*dur - func() float64 { p, _ := u.mpv.Position(); return p }())
					return true
				}
				if u.scale > u.fit+1e-4 {
					u.panning = true
					u.panStart = [2]int32{mx, my}
					u.panStartTx = [2]float64{u.tx, u.ty}
				}
			} else {
				u.panning = false
				u.scrubDrag = false
			}
		}
	case *sdl.MouseMotionEvent:
		u.mouseX, u.mouseY = int32(float64(e.X)*dpr+0.5), int32(float64(e.Y)*dpr+0.5)
		if u.scrubDrag {
			u.scrubTo(int32(float64(e.Y)*dpr + 0.5))
			return true
		}
		if u.panning {
			u.tx = u.panStartTx[0] + float64(e.X)*dpr - float64(u.panStart[0])
			u.ty = u.panStartTx[1] + float64(e.Y)*dpr - float64(u.panStart[1])
			u.clampPan(u.stageRect())
		}
	}
	return true
}

func (u *ui) nav(i int) {
	if i < 0 || i >= len(u.shots) {
		return
	}
	if u.shots[u.cursor].Kind == "video" && (i >= len(u.shots) || u.shots[i].ID != u.shots[u.cursor].ID) {
		u.stopVideo()
	}
	u.cursor = i
	u.app.SetCursor(i)
}

// stripClick maps a click in the strip band to a shot index.
func (u *ui) stripClick(mx int32) int {
	w, _ := u.outSize()
	pitch := sc(26) + sc(2)
	visible := int(w/pitch) + 2
	first := u.cursor - visible/2
	off := (w - int32(visible)*pitch) / 2
	idx := first + int((mx-off)/pitch)
	if idx < 0 || idx >= len(u.shots) {
		return -1
	}
	return idx
}

func (u *ui) decide(d string) {
	s := u.shots[u.cursor]
	u.undo = append(u.undo, undoEntry{idx: u.cursor, prev: u.decisions[s.ID]})
	if d == "" {
		delete(u.decisions, s.ID)
	} else {
		u.decisions[s.ID] = d
	}
	u.editedDecisions()
	go u.app.SetDecision(s.ID, d)
	if d != "" {
		u.nav(u.cursor + 1)
	}
}

func (u *ui) undoLast() {
	if len(u.undo) == 0 {
		return
	}
	last := u.undo[len(u.undo)-1]
	u.undo = u.undo[:len(u.undo)-1]
	if last.batch != nil {
		u.undoClear(last.batch)
		return
	}
	id := u.shots[last.idx].ID
	if last.prev == "" {
		delete(u.decisions, id)
	} else {
		u.decisions[id] = last.prev
	}
	u.editedDecisions()
	go u.app.SetDecision(id, last.prev)
	u.nav(last.idx)
}

func (u *ui) nextUndecided() {
	for d := 1; d <= len(u.shots); d++ {
		i := (u.cursor + d) % len(u.shots)
		if u.decisions[u.shots[i].ID] == "" {
			u.nav(i)
			return
		}
	}
}

/* ── drawing helpers ──────────────────────────────────────── */

func (u *ui) fillRect(r sdl.Rect, c sdl.Color) {
	if c.A < 255 {
		u.ren.SetDrawBlendMode(sdl.BLENDMODE_BLEND)
		defer u.ren.SetDrawBlendMode(sdl.BLENDMODE_NONE)
	}
	u.ren.SetDrawColor(c.R, c.G, c.B, c.A)
	u.ren.FillRect(&r)
}

// text renders (with caching) and draws a string; centered when center=true.
func (u *ui) text(f *ttf.Font, s string, c sdl.Color, x, y int32, center bool) {
	if s == "" || f == nil {
		return
	}
	key := fmt.Sprintf("%p|%s|%d%d%d", f, s, c.R, c.G, c.B)
	te := u.texts.get(key)
	if te == nil {
		surf, err := f.RenderUTF8Blended(s, c)
		if err != nil {
			return
		}
		tex, err := u.ren.CreateTextureFromSurface(surf)
		w, h := surf.W, surf.H
		surf.Free()
		if err != nil {
			return
		}
		te = &texEntry{tex: tex, w: w, h: h}
		u.texts.put(key, te)
	}
	dst := sdl.Rect{X: x, Y: y, W: te.w, H: te.h}
	if center {
		dst.X -= te.w / 2
	}
	u.ren.Copy(te.tex, nil, &dst)
}

// wheelSpurious is the magnitude past which a wheel event cannot be a real
// gesture. Measured against a Getech HUGE TrackBall on sdl2-compat (libSDL2
// here is a shim over SDL3), 6.8% of events arrive on what is plainly a second,
// mis-scaled stream: magnitudes in the hundreds — 1481 was the largest — where
// genuine events sit around 15. They give themselves away by carrying a
// timestamp EARLIER than the event before them; every single one of the 156
// backwards timestamps observed was one of these. Applied, a lone one of them
// threw the zoom across its whole range in a single frame, which is the
// "zooming out springs back in" this guards against.
const wheelSpurious = 50

// wheelDelta reduces a wheel event to a vertical step, reporting ok=false for
// an event that should be dropped. PreciseY is the authoritative value: the
// integer Y is rounded from it, and sdl2-compat rounds a real -1.0 scroll to
// y=0, which would drop a genuine event entirely.
func wheelDelta(e *sdl.MouseWheelEvent) (float64, bool) {
	dy := float64(e.PreciseY)
	if dy == 0 {
		dy = float64(e.Y) // driver filled only the integer field
	}
	if e.Direction == sdl.MOUSEWHEEL_FLIPPED {
		dy = -dy
	}
	if math.Abs(dy) > wheelSpurious {
		return 0, false
	}
	return dy, true
}

// Wheel input has to be rate limited, not just clamped per event. A mouse
// reports one click per detent, a few times a second. A trackball in
// libinput's on_button_down mode reports one click every 10ms — 100 a second —
// so a per-event step of any size compounds: at 15% per event the zoom
// travelled its whole range in about 0.15s and pinned itself against a stop.
// These caps are in clicks per second, which bounds the travel per unit of
// TIME and so behaves the same however often the device reports.
// Zoom travel is exponential, so the rate is an exponent: the scale moves by
// 1.15^(rate x seconds). At 35 a flick of ~0.15s doubles the zoom and a
// deliberate ~0.7s sweep crosses the whole fit-to-8x range. Turn this one
// number to taste; it is the only thing setting zoom speed.
const (
	zoomClicksPerSec   = 35 // ~130x zoom per second of continuous scrolling
	scrollClicksPerSec = 90 // ~8000 px per second down the grid
)

// wheelBudget returns the seconds elapsed since the previous wheel event, which
// is what a per-second cap gets multiplied by. It reads a monotonic clock
// rather than e.Timestamp: those timestamps are not monotonic here, and running
// backwards made the elapsed time underflow to a huge value, handing the very
// event that needed limiting an unlimited budget.
func (u *ui) wheelBudget() float64 {
	now := time.Now()
	dt := now.Sub(u.lastWheelAt).Seconds()
	u.lastWheelAt = now
	return dt
}

// wheelStep limits one event to the travel its rate allows over the elapsed
// time, and to one click regardless — so the first event after a pause (an
// isolated mouse detent, or the opening event of a trackball sweep) moves by
// exactly one click instead of lurching.
func wheelStep(dy, dt, clicksPerSec float64) float64 {
	lim := minf(1, clicksPerSec*dt)
	return maxf(-lim, minf(lim, dy))
}

// zoomFactor converts a wheel step into a scale multiplier. It has to be
// exponential: the old 1+0.15*dy went to zero at dy=-6.67 and NEGATIVE beyond
// it, so any burst bigger than a few clicks inverted the zoom and snapped the
// image back to fit instead of zooming out. Exponentiation keeps every step
// positive and makes zoom in and out exact inverses.
func zoomFactor(dy float64) float64 { return math.Pow(1.15, dy) }

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
func absf(a float64) float64 {
	if a < 0 {
		return -a
	}
	return a
}

var _ = sort.Ints // reserved
