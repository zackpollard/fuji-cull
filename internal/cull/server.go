package cull

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zack/fuji-tools/internal/photo"
	"github.com/zack/fuji-tools/internal/pipeline"
)

//go:embed ui
var uiFS embed.FS

// App wires the catalog, session, prefetcher and importer behind the HTTP API.
// The HTTP server binds before camera discovery finishes: until ready, only
// /api/state answers (with live discovery progress) and everything else 503s.
type App struct {
	backend      Backend
	catalog      *Catalog
	session      *Session
	prefetch     *Prefetcher
	importer     *Importer
	imcheck      *immichChecker
	pipelineOpts pipeline.Options
	sessionName  string
	dest         string
	album        string

	engineKey string // when set, /api/* requires this key (network exposure)

	mu         sync.RWMutex
	ready      bool
	discStage  string
	discFiles  int
	discErr    string
	camera     string // "X-H2S 21AQ00123" once discovery identified it
	cameraSlug string // sanitized identity used as the sync namespace
	// indexPath is which index the session is serving from ("ptp" or
	// "icc-objects"). The ICC fallback is silent and sticky, so a session can
	// spend its whole life on the slower path with nothing saying so.
	indexPath string
	sync      *syncer

	derived derivedCache
}

// derivedCache holds what every status poll works out from the decisions and
// the imported markers — the counts and the import queue, each a walk of the
// whole catalog over a copy of the decisions — for as long as the session
// revision they were worked out at is current.
type derivedCache struct {
	mu      sync.Mutex
	rev     string
	counts  map[string]int // shared with callers: read-only
	pending [2]*[2]int     // [includeDone] -> {shots, skipped}
}

// derivedAt returns the cache, emptied first if the session has moved on since
// it was filled. The revision is read before anything is computed from the
// session, so an entry can only ever be newer than the revision it sits under
// (and is redone at the next change), never older. Caller holds d.mu.
func (a *App) derivedAt() *derivedCache {
	d := &a.derived
	if rev := a.session.Rev(); rev != d.rev {
		d.rev, d.counts, d.pending = rev, nil, [2]*[2]int{}
	}
	return d
}

// syncTarget returns the current session + sync slug under the lock. The session
// pointer is swapped live at re-key, so the syncer must call this every cycle
// rather than caching either value.
func (a *App) syncTarget() (*Session, string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.session, a.cameraSlug
}

// syncInfo is the /api/status.sync payload; nil when sync is not configured so
// un-updated clients (which ignore the field) are unaffected.
func (a *App) syncInfo() map[string]any {
	a.mu.RLock()
	sy, sess := a.sync, a.session
	a.mu.RUnlock()
	if sy == nil {
		return nil
	}
	st := sy.status()
	info := map[string]any{
		"enabled":  true,
		"lastOkMs": st.lastOkMs,
		"error":    st.lastErr,
	}
	if sess != nil {
		info["pending"] = sess.OutboxLen()
		_, epoch, _ := sess.SyncMeta()
		info["epoch"] = epoch
	}
	return info
}

// pendingInfo describes the next import: how many shots it would send and how
// many are held back as already imported.
func (a *App) pendingInfo() map[string]any {
	if !a.isReady() {
		return nil
	}
	shots, skipped := a.PendingImport(false)
	return map[string]any{"shots": shots, "imported": skipped}
}

func (a *App) setDiscovery(stage string, files int) {
	a.mu.Lock()
	a.discStage, a.discFiles = stage, files
	a.discErr = "" // a new attempt is making progress; clear the stale error
	a.mu.Unlock()
}

func (a *App) setDiscoveryError(err error) {
	a.mu.Lock()
	a.discErr = err.Error()
	a.mu.Unlock()
}

// finishInit publishes the fully-initialized catalog/prefetcher to handlers.
func (a *App) finishInit(cat *Catalog, pf *Prefetcher) {
	a.mu.Lock()
	a.catalog = cat
	a.prefetch = pf
	sess := a.session
	a.mu.Unlock()
	// Install the canonical<->legacy bridges and re-project any records applied
	// before discovery, so the legacy Decisions map is complete BEFORE clients
	// can read it (ready flips below).
	if sess != nil {
		sess.SetResolvers(cat.Canonical, cat.Legacy)
	}
	a.mu.Lock()
	a.ready = true
	a.mu.Unlock()
}

func (a *App) isReady() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.ready
}

// videoDirect reports whether videos can stream straight off the backend
// (dir backend) or must be pulled to cache first (cli backend).
func (a *App) videoDirect() bool {
	_, ok := a.backend.(*dirBackend)
	return ok
}

type shotDTO struct {
	ID     string            `json:"id"`
	Folder string            `json:"folder"`
	Base   string            `json:"base"`
	Kind   string            `json:"kind"`
	Files  map[string]string `json:"files"`
	Size   int64             `json:"size"`
	Date   string            `json:"date"`
}

func (a *App) counts() map[string]int {
	a.derived.mu.Lock()
	defer a.derived.mu.Unlock()
	dc := a.derivedAt()
	if dc.counts == nil {
		dc.counts = a.countDecisions()
	}
	return dc.counts
}

func (a *App) countDecisions() map[string]int {
	d := a.session.Decisions()
	c := map[string]int{"keep": 0, "reject": 0, "undecided": 0}
	for _, s := range a.catalog.Shots {
		switch d[s.ID] {
		case "keep":
			c["keep"]++
		case "reject":
			c["reject"]++
		default:
			c["undecided"]++
		}
	}
	return c
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()

	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServerFS(sub))

	a.registerAuthRoutes(mux)

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		if !a.isReady() {
			a.mu.RLock()
			resp := map[string]any{
				"discovering": true,
				"stage":       a.discStage,
				"files":       a.discFiles,
				"error":       a.discErr,
			}
			a.mu.RUnlock()
			writeJSON(w, resp)
			return
		}
		shots := make([]shotDTO, len(a.catalog.Shots))
		for i, s := range a.catalog.Shots {
			shots[i] = shotDTO{
				ID: s.ID, Folder: s.Folder, Base: s.Base, Kind: s.Kind,
				Files: s.Files, Size: s.TotalSize(), Date: s.Date,
			}
		}
		a.mu.RLock()
		cam, idx := a.camera, a.indexPath
		a.mu.RUnlock()
		decisions, rev := a.session.DecisionsSince("")
		writeJSON(w, map[string]any{
			"session":     a.sessionName,
			"camera":      cam,
			"backend":     a.backend.Name(),
			"indexPath":   idx,
			"videoDirect": a.videoDirect(),
			"dest":        a.dest,
			"album":       a.album,
			"cursor":      a.session.Cursor(),
			"shots":       shots,
			"decisions":   decisions,
			// hand back as ?decisionsRev= on /api/status (see there)
			"decisionsRev": rev,
			"counts":       a.counts(),
			"import":       a.importer.Status(),
			"sync":         a.syncInfo(),
		})
	})

	// Polled about once a second by every client. The decisions map is most of
	// its weight (a few hundred KB on a big card) and rarely changes between
	// polls, so a client that passes back the decisionsRev it last got only
	// receives "decisions" when they have changed since. Without the
	// parameter — older clients — the map comes every time, as it always has.
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		bulkSick, partSick := a.prefetch.LinkSick()
		decisions, rev := a.session.DecisionsSince(r.URL.Query().Get("decisionsRev"))
		resp := map[string]any{
			"cursor":       a.session.Cursor(),
			"decisionsRev": rev,
			"fetch":        a.prefetch.Snapshot(),
			"counts":       a.counts(),
			"import":       a.importer.Status(),
			"sync":         a.syncInfo(),
			"bulkSick":     bulkSick,
			"partSick":     partSick,
			"streaming":    a.prefetch.StreamingAvailable() && !a.importer.Status().Running,
			"posters":      a.prefetch.PostersAvailable(),
			// What an import would actually carry: "keep" is a queue, so a
			// finished event drops out and clients must be able to say so
			// rather than promising to send everything again.
			"pending": a.pendingInfo(),
		}
		if decisions != nil {
			resp["decisions"] = decisions
		}
		writeJSON(w, resp)
	})

	mux.HandleFunc("GET /api/image", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		// max= asks for a downscaled copy sized to the client's screen: ~4x
		// fewer bytes and a much cheaper decode, which is what makes buffering
		// ahead keep up with a swipe. Any failure below falls through to the
		// full frame, so this only ever costs speed, never the image.
		size := 0
		if v := r.URL.Query().Get("max"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				size = previewSize(n)
			}
		}
		var shot *photo.Shot
		if size > 0 {
			shot = a.catalog.Get(id)
			// A cached preview answers without waiting on the full frame —
			// and so without touching the camera.
			if shot != nil {
				if hit := a.prefetch.CachedPreview(shot, size); hit != "" {
					w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
					w.Header().Set("Content-Type", "image/jpeg")
					http.ServeFile(w, r, hit)
					return
				}
			}
		}
		path, err := a.prefetch.Wait(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if size > 0 && shot != nil {
			if pp, err := a.prefetch.PreviewPath(shot, path, size); err == nil {
				path = pp
			} else {
				log.Printf("preview: %s @%d: %v (serving full frame)", id, size, err)
			}
		}
		// The bytes for a given shot never change: let the browser cache them
		// so re-visiting a shot works even after the server evicts its copy.
		w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeFile(w, r, path)
	})

	mux.HandleFunc("GET /api/video", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		s := a.catalog.Get(id)
		if s == nil {
			http.Error(w, "unknown shot", http.StatusNotFound)
			return
		}
		var name, ext string
		for _, e := range []string{"MOV", "MP4"} {
			if n, ok := s.Files[e]; ok {
				name, ext = n, e
				break
			}
		}
		if name == "" {
			http.Error(w, "shot has no video file", http.StatusNotFound)
			return
		}
		// Name the container explicitly. ServeContent would otherwise infer
		// it from the file extension, and Go's builtin mime table has no
		// .mov/.mp4 — with no system mime.types (iOS, Android) it sniffs,
		// and QuickTime's "qt  " brand doesn't match Go's mp4 signature, so
		// it served application/octet-stream. AVPlayer, given a URL with no
		// extension either, then refuses the stream with "Cannot Open".
		//
		// video/mp4 deliberately, ALSO for .MOV: Fuji MOVs are plain
		// ISO-BMFF, and AVPlayer range-streams video/mp4 normally where
		// video/quicktime dropped it into a ~64 KB-per-request sequential
		// crawl (~2 MB/s effective — a stall for 40 MB/s footage).
		w.Header().Set("Content-Type", "video/mp4")

		// Local copies win (direct backend path or the pulled cache copy);
		// otherwise stream ranges straight off the camera via the persistent
		// partial-read session. Explicit /api/loadvideo still pulls a full
		// local copy for smoother scrubbing and import reuse.
		path, ok := a.backend.LocalPath(s, ext)
		if !ok {
			path, ok = a.prefetch.CachedFile(s, ext)
		}
		if !ok {
			if a.CanStreamVideo(id) {
				rs, err := a.prefetch.StreamReader(s, ext)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				// request-level trace: cache-hit serving is invisible at the
				// chunk-fetch layer, so player stalls need THIS to show
				// whether the client stopped asking or we stopped answering
				t0 := time.Now()
				cw := &countingWriter{ResponseWriter: w}
				http.ServeContent(cw, r, name, time.Time{}, rs)
				log.Printf("videoreq: range=%q sent %.1f MB in %s",
					r.Header.Get("Range"), float64(cw.n)/(1<<20),
					time.Since(t0).Round(time.Millisecond))
				return
			}
			http.Error(w, "video not buffered; POST /api/loadvideo first", http.StatusConflict)
			return
		}
		f, err := os.Open(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, name, time.Time{}, f) // Range support for seeking
	})

	mux.HandleFunc("GET /api/thumb", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		s := a.catalog.Get(id)
		if s == nil || !a.prefetch.HasThumb(s) {
			http.Error(w, "no thumbnail", http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
		w.Header().Set("Content-Type", "image/jpeg")
		// Thumb files stay in sensor orientation; rotate at delivery once the
		// shot's orientation is known. Clients re-request with an &o= cache
		// buster when orientation data arrives after the first fetch.
		//
		// raw=1 opts out: iOS applies EXIF orientation at display time for
		// free (UIImage.Orientation), so it takes the file as stored — one
		// stable, HTTP-cacheable URL and no per-request decode-rotate-encode,
		// which is what made photo tiles visibly "load in" while local video
		// posters appeared instantly.
		if r.URL.Query().Get("raw") == "1" {
			http.ServeFile(w, r, a.prefetch.ThumbPath(s))
			return
		}
		if or := a.prefetch.OrientOf(id); or > 1 {
			if data, err := rotatedThumbJPEG(a.prefetch.ThumbPath(s), or); err == nil {
				w.Write(data)
				return
			}
		}
		http.ServeFile(w, r, a.prefetch.ThumbPath(s))
	})

	mux.HandleFunc("GET /api/thumbs", func(w http.ResponseWriter, r *http.Request) {
		states, have := a.prefetch.ThumbStates()
		writeJSON(w, map[string]any{"states": states, "have": have,
			"orient": a.prefetch.OrientStates(), "immich": a.ImmichStates()})
	})

	// Forget which shots have been imported, putting every keeper back in the
	// queue. Decisions are untouched.
	mux.HandleFunc("POST /api/clearimported", func(w http.ResponseWriter, r *http.Request) {
		n, err := a.session.ClearImported()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("import: cleared %d imported marker(s)", n)
		writeJSON(w, map[string]any{"cleared": n})
	})

	// Focus scores, separate from /api/thumbs because that one is polled hard
	// while the thumbnail sweep runs and this map only creeps forward.
	//
	// ?scores=0 leaves the raw scores out: a client that only draws the burst
	// marker needs "best", and the scores are a whole-card map.
	mux.HandleFunc("GET /api/sharpness", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			// the sharpest frame of each burst — the only focus comparison
			// that means anything (see BurstBest)
			"best": a.prefetch.BurstBest(),
		}
		if r.URL.Query().Get("scores") != "0" {
			resp["scores"] = a.prefetch.Sharpness()
		}
		writeJSON(w, resp)
	})

	mux.HandleFunc("POST /api/thumbhint", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Index int `json:"index"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Index >= 0 && req.Index < len(a.catalog.Shots) {
			a.prefetch.SetThumbHint(req.Index)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/loadvideo", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s := a.catalog.Get(req.ID)
		if s == nil || s.Kind != "video" {
			http.Error(w, "unknown video shot", http.StatusNotFound)
			return
		}
		a.EnsureVideo(req.ID) // releases any live stream holding the link
		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("POST /api/decision", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID       string `json:"id"`
			Decision string `json:"decision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Decision == "clear" {
			req.Decision = ""
		}
		if req.Decision != "" && req.Decision != "keep" && req.Decision != "reject" {
			http.Error(w, "decision must be keep, reject or clear", http.StatusBadRequest)
			return
		}
		if a.catalog.Get(req.ID) == nil {
			http.Error(w, "unknown shot", http.StatusNotFound)
			return
		}
		if err := a.session.SetDecision(req.ID, req.Decision); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"counts": a.counts()})
	})

	// Bulk form of /api/decision — what undoing "clear all keeps" sends. Shots
	// the catalog no longer has (a rescan since) are skipped and not counted,
	// rather than failing the shots that are still there.
	mux.HandleFunc("POST /api/decisions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs      []string `json:"ids"`
			Decision string   `json:"decision"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Decision == "clear" {
			req.Decision = ""
		}
		if req.Decision != "" && req.Decision != "keep" && req.Decision != "reject" {
			http.Error(w, "decision must be keep, reject or clear", http.StatusBadRequest)
			return
		}
		known := make([]string, 0, len(req.IDs))
		for _, id := range req.IDs {
			if a.catalog.Get(id) != nil {
				known = append(known, id)
			}
		}
		if err := a.SetDecisions(known, req.Decision); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"applied": len(known), "counts": a.counts()})
	})

	// Clears every keep on the card. Returns the cleared IDs so a client can
	// offer an undo through /api/decisions. Clients confirm before calling.
	mux.HandleFunc("POST /api/clearkeeps", func(w http.ResponseWriter, r *http.Request) {
		ids, err := a.ClearKeeps()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ids == nil {
			ids = []string{} // [] not null: every client decodes a list
		}
		writeJSON(w, map[string]any{"cleared": ids, "counts": a.counts()})
	})

	mux.HandleFunc("POST /api/cursor", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Index int `json:"index"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Index < 0 || req.Index >= len(a.catalog.Shots) {
			http.Error(w, "index out of range", http.StatusBadRequest)
			return
		}
		if err := a.session.SetCursor(req.Index); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.prefetch.SetCursor(req.Index)
		w.WriteHeader(http.StatusNoContent)
	})

	// First 8 MB of a video for client-side poster extraction — via the
	// shared partial-read session, so it never steals the streaming claim
	// or triggers stream readahead. 503 = link busy, try again later.
	mux.HandleFunc("GET /api/videohead", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		s := a.catalog.Get(id)
		if s == nil || s.Kind != "video" {
			http.Error(w, "unknown video", http.StatusNotFound)
			return
		}
		var ext string
		for _, e := range []string{"MOV", "MP4"} {
			if _, ok := s.Files[e]; ok {
				ext = e
				break
			}
		}
		data, err := a.prefetch.VideoHead(s, ext)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "video/quicktime")
		w.Write(data)
	})

	// Poster extraction reads one frame off a streaming session and is done;
	// without an explicit release the session idles for 20s holding the
	// camera claim — per video, the sweep freezes for the janitor interval.
	mux.HandleFunc("POST /api/releasestream", func(w http.ResponseWriter, r *http.Request) {
		a.prefetch.CloseStream()
		w.WriteHeader(http.StatusNoContent)
	})

	// Drops the catalog cache so the next engine start re-reads the whole
	// card index (covers card swaps and in-camera deletions).
	mux.HandleFunc("POST /api/rescan", func(w http.ResponseWriter, r *http.Request) {
		if cb, ok := a.backend.(*cliBackend); ok && cb.cacheDir != "" {
			os.Remove(cb.cachePath())
			log.Printf("catalog cache dropped — full rescan on next engine start")
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// App-side events (poster jobs, UI-level failures) join the engine log
	// so the diagnostics screen tells one coherent story.
	mux.HandleFunc("POST /api/log", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Msg string `json:"msg"`
		}
		if json.NewDecoder(r.Body).Decode(&req) == nil && req.Msg != "" {
			log.Printf("app: %.300s", req.Msg)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/retry", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.prefetch.Retry(req.ID)
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/import", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Dest  string `json:"dest"`
			Album string `json:"album"`
			// Optional, so existing clients keep today's behaviour: upload
			// when Immich is configured, and keep the local copies.
			Immich    *bool `json:"immich"`
			KeepLocal *bool `json:"keepLocal"`
			Reimport  *bool `json:"reimport"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		dest, album := a.dest, a.album
		if req.Dest != "" {
			dest = req.Dest
		}
		if req.Album != "" {
			album = req.Album
		}
		_, _, _, _, immichActive := a.ImmichSettings()
		opt := ImportOptions{Immich: immichActive, KeepLocal: true}
		if req.Immich != nil {
			opt.Immich = *req.Immich
		}
		if req.KeepLocal != nil {
			opt.KeepLocal = *req.KeepLocal
		}
		if req.Reimport != nil {
			opt.Reimport = *req.Reimport
		}
		if err := a.importer.Start(a, dest, album, opt); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		log.Printf("import started: dest=%s album=%q immich=%v keepLocal=%v",
			dest, album, opt.Immich, opt.KeepLocal)
		writeJSON(w, a.importer.Status())
	})

	// Until discovery finishes, only the UI itself and /api/state (which
	// reports discovery progress) are served; other API calls 503.
	readiness := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.isReady() && strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/state" {
			http.Error(w, "still discovering camera contents", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	})
	// Auth is the outermost layer: reject unauthorized /api/* before readiness
	// or any handler runs. A no-op when no engine key is configured.
	return logFailures(a.withAuth(readiness))
}

// logFailures logs any response that failed, with the message the client was
// handed.
//
// Thirty-odd handlers call http.Error and not one of them logged. A camera that
// 502s, an import refused with 409, a response that fails to encode — the
// server stayed silent, and every client discards the response body anyway. So
// an engine error was invisible at both ends at once, which is the worst
// possible arrangement: the UI simply stops updating and nothing anywhere says
// why. One wrapper covers every handler, including ones added later.
func logFailures(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		// 404 is routine here rather than a fault: a thumbnail that is not
		// cached yet, a video with no poster. Logging those would bury
		// everything worth reading.
		if sw.status < 400 || sw.status == http.StatusNotFound {
			return
		}
		if msg := strings.TrimSpace(sw.body.String()); msg != "" {
			log.Printf("api: %s %s -> %d: %s", r.Method, r.URL.Path, sw.status, msg)
			return
		}
		log.Printf("api: %s %s -> %d", r.Method, r.URL.Path, sw.status)
	})
}

// statusWriter records the status code and, for failures only, a bounded copy
// of the body — which for http.Error is the error text itself.
type statusWriter struct {
	http.ResponseWriter
	status int
	body   strings.Builder
}

// maxLoggedBody keeps a stray large error body from filling the log; the
// engine's messages are one line.
const maxLoggedBody = 400

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK // an implicit 200, as net/http would
	}
	if s.status >= 400 && s.body.Len() < maxLoggedBody {
		s.body.Write(b[:min(len(b), maxLoggedBody-s.body.Len())])
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap keeps http.ResponseController working through the wrapper, so a future
// handler that needs Flush or a deadline is not quietly broken by this.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("WARN: encode response: %v", err)
	}
}

// countingWriter counts response bytes for the videoreq trace.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}
