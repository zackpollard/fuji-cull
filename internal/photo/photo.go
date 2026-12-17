// Package photo holds the shared file/shot types used across fuji-tools.
package photo

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

var (
	// FolderRe matches Fuji DCIM subfolders like "151_FUJI".
	FolderRe = regexp.MustCompile(`\b\d{3}_FUJI\b`)
	// FileRe matches Fuji media files like "DSCF0001.JPG".
	//
	// HEIF is spelled two ways on purpose. The camera names the file
	// "DSCF0001.HIF" and `ls` reports that, but the bulk `lsprops-all` listing
	// reports the very same object as "DSCF0001.HEIC". Discovery uses whichever
	// listing the camera answers, so a pattern that knows only one spelling
	// finds the shots on one code path and silently drops them on the other.
	FileRe = regexp.MustCompile(`DSCF\d+\.(JPG|MOV|RAF|MP4|HIF|HEIC)`)
)

// HEIFExts are the extensions holding a HEIF still. Nothing in the viewer can
// decode one directly — it is HEVC in an ISO-BMFF container, not a JPEG — so a
// shot carrying one gets a JPEG transcoded from it to display (see prefetch).
var HEIFExts = []string{"HIF", "HEIC"}

// IsHEIF reports whether an upper-case extension names a HEIF still.
func IsHEIF(ext string) bool {
	return slices.Contains(HEIFExts, ext)
}

// FileEntry is one media file moving through the import pipeline.
type FileEntry struct {
	Folder    string // e.g. "151_FUJI"
	Name      string // e.g. "DSCF0001.JPG"
	LocalPath string // absolute path on NAS
	Size      int64  // populated after pull
	SHA1      string // hex, populated after hash
	SHA1B64   string // base64, for Immich bulk-check
	AssetID   string // Immich asset ID after upload
}

func (f FileEntry) CameraPath() string { return f.Folder + "/" + f.Name }

// Shot groups files that belong to one exposure: a RAF+JPG pair, or a video.
type Shot struct {
	ID string // backend-local id "<CameraDir>/<Base>" — stable WITHIN a device; used for fetch/thumb/cache keys. NOT portable across backends.
	// CanonicalKey is the device-INDEPENDENT sync key: "<Folder>/<Base>", e.g.
	// "151_FUJI/DSCF0001". Unlike ID it drops the backend-specific slot/DCIM
	// prefix so the same physical frame gets the same key on every backend. A
	// "#<fingerprint>" suffix disambiguates dual-card overflow twins (§ sync).
	CanonicalKey string
	CameraDir    string // dir relative to the camera root, e.g. "SLOT 1/DCIM/151_FUJI"
	Folder       string // base folder name, e.g. "151_FUJI" (used for dest layout)
	Base         string // "DSCF0001"
	Date         string // capture day "2006-01-02" for timeline grouping; "" unknown
	// Taken is the camera's own timestamp for the file ("20260714T151530").
	// Kept at full precision because it is the cheapest proof that the bytes
	// we downloaded are the file we asked for: a rebound handle of identical
	// size passes every other check.
	Taken     string
	Kind      string            // "photo" | "video"
	Files     map[string]string // upper-case ext (without dot) -> filename, e.g. "JPG" -> "DSCF0001.JPG"
	Sizes     map[string]int64  // upper-case ext -> size in bytes
	ObjectIDs map[string]string // upper-case ext -> MTP object ID (cli backend; enables get-id). Read via ObjectID: it can change under a live catalog
}

// handleMu guards every Shot's ObjectIDs. Handles are the one part of a shot
// that moves under a running catalog: the camera renumbers its objects as files
// come and go (frames shot with the cable out shifted 40 handles on one card),
// and the engine re-reads them in place rather than go on reading one file's
// bytes under another's name. Everything else on a Shot is fixed once built.
var handleMu sync.RWMutex

// ObjectID is the camera's current handle for one of the shot's files, or ""
// when there is none.
func (s *Shot) ObjectID(ext string) string {
	handleMu.RLock()
	defer handleMu.RUnlock()
	return s.ObjectIDs[ext]
}

// RebindHandles runs fn with every shot's ObjectIDs writable.
func RebindHandles(fn func()) {
	handleMu.Lock()
	defer handleMu.Unlock()
	fn()
}

// SameFile reports whether two camera filenames name the same file. Exact,
// except that HEIF goes by two spellings: `ls` says "DSCF0001.HIF" where the
// bulk listing says "DSCF0001.HEIC" for the very same object, so a name taken
// from one source must not be judged a different file by the other.
func SameFile(a, b string) bool {
	if a == b {
		return true
	}
	ba, ea, oka := SplitMedia(a)
	bb, eb, okb := SplitMedia(b)
	return oka && okb && ba == bb && IsHEIF(ea) && IsHEIF(eb)
}

// DisplayExt returns the extension of the file used for on-screen preview.
func (s *Shot) DisplayExt() string {
	// A HEIF outranks a RAF: both need converting before they can be shown,
	// but the HEIF is the camera's own rendering of the frame.
	for _, ext := range []string{"JPG", "HIF", "HEIC", "RAF", "MOV", "MP4"} {
		if _, ok := s.Files[ext]; ok {
			return ext
		}
	}
	return ""
}

// TotalSize is the sum of all file sizes in the shot.
func (s *Shot) TotalSize() int64 {
	var n int64
	for _, sz := range s.Sizes {
		n += sz
	}
	return n
}

// safeIDReplacer is built once: a Replacer compiles its lookup table on first
// use, and building one per call made that the dominant cost of drawing a
// strip or grid of thumbnails (SafeID names each one's cache file).
var safeIDReplacer = strings.NewReplacer("/", "_", " ", "-")

// SafeID converts the shot ID into a filesystem-safe cache filename stem.
func (s *Shot) SafeID() string {
	return safeIDReplacer.Replace(s.ID)
}

// ShotKind classifies an upper-case extension.
func ShotKind(ext string) string {
	switch ext {
	case "MOV", "MP4":
		return "video"
	default:
		return "photo"
	}
}

// SplitMedia parses "DSCF0001.JPG" into base and upper-case ext; ok=false if not a Fuji media file.
func SplitMedia(name string) (base, ext string, ok bool) {
	upper := strings.ToUpper(name)
	if !FileRe.MatchString(upper) {
		return "", "", false
	}
	e := strings.TrimPrefix(strings.ToUpper(filepath.Ext(name)), ".")
	b := strings.TrimSuffix(name, filepath.Ext(name))
	return b, e, true
}
