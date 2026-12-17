package main

import (
	"fmt"
	"log"
	"time"

	"github.com/veandco/go-sdl2/sdl"
)

// undoEntry is one step U takes back: a single decision (idx, prev), or a bulk
// "clear all keeps" (batch holds the shots that were keeps).
type undoEntry struct {
	idx   int
	prev  string
	batch []string
}

const (
	// clearArmFor is how long a first Shift+C stays armed. Wall-clock, not
	// frames: the idle loop runs at ~30 fps, which would double a frame count.
	clearArmFor = 5 * time.Second
	// clearConfirmGap is how soon after arming a second press may confirm.
	// Two deliberate presses, not a bounce, a doubled event or a twitch;
	// anything inside the gap is ignored.
	clearConfirmGap = 300 * time.Millisecond
)

func (u *ui) clearArmed() bool { return time.Since(u.clearArmedAt) < clearArmFor }

// clearKeepsKey handles Shift+C / Shift+E — "clear all keeps" — and reports
// whether it consumed the key. It is the one key that can throw away a whole
// cull, so it takes two presses: the first says what would go, the second does
// it, and U puts it all back. Any other key disarms it, as does waiting.
func (u *ui) clearKeepsKey(e *sdl.KeyboardEvent) bool {
	sym := e.Keysym.Sym
	switch sym {
	case sdl.K_LSHIFT, sdl.K_RSHIFT, sdl.K_LCTRL, sdl.K_RCTRL,
		sdl.K_LALT, sdl.K_RALT, sdl.K_LGUI, sdl.K_RGUI, sdl.K_CAPSLOCK:
		return false // reaching for Shift is not a decision to cancel
	}
	mod := e.Keysym.Mod
	shiftOnly := mod&sdl.KMOD_SHIFT != 0 && mod&(sdl.KMOD_CTRL|sdl.KMOD_ALT|sdl.KMOD_GUI) == 0
	if !shiftOnly || (sym != sdl.K_c && sym != sdl.K_e) {
		u.clearArmedAt = time.Time{}
		return false
	}
	if e.Repeat != 0 {
		return true // a held key must not arm and then fire on its own repeat
	}

	if !u.clearArmed() {
		keeps := 0
		for _, s := range u.shots {
			if u.decisions[s.ID] == "keep" {
				keeps++
			}
		}
		if keeps == 0 {
			u.note("no keeps to clear")
			return true
		}
		msg := fmt.Sprintf("clear all %d keeps?", keeps)
		if pending, _ := u.app.PendingImportCounts(false); pending > 0 {
			msg += fmt.Sprintf("  %d not imported yet.", pending)
		} else {
			msg += "  all already imported."
		}
		u.clearArmedMsg = msg + "  Shift+C again to confirm"
		u.clearArmedAt = time.Now()
		return true
	}
	if time.Since(u.clearArmedAt) < clearConfirmGap {
		return true
	}

	u.clearArmedAt = time.Time{}
	ids, err := u.app.ClearKeeps()
	if err != nil {
		log.Printf("clear keeps: %v", err)
		u.note("clearing keeps failed: " + err.Error())
		return true
	}
	u.decisions = u.app.Decisions()
	u.editedDecisions()
	u.undo = append(u.undo, undoEntry{batch: ids})
	u.note(fmt.Sprintf("cleared %d keeps — U to undo", len(ids)))
	return true
}

// undoClear restores the keeps a "clear all keeps" removed.
func (u *ui) undoClear(ids []string) {
	if err := u.app.SetDecisions(ids, "keep"); err != nil {
		log.Printf("undo clear keeps: %v", err)
		u.note("undo failed: " + err.Error())
		return
	}
	u.decisions = u.app.Decisions()
	u.editedDecisions()
	u.note(fmt.Sprintf("restored %d keeps", len(ids)))
}

// note shows a one-line message for a few seconds.
func (u *ui) note(msg string) {
	u.noteMsg, u.noteUntil = msg, time.Now().Add(4*time.Second)
}

// drawNotes draws the armed confirmation, or failing that the latest note, on a
// panel so it reads over any photo.
func (u *ui) drawNotes() {
	msg, c := "", colAmber
	switch {
	case u.clearArmed():
		msg, c = u.clearArmedMsg, colReject
	case time.Now().Before(u.noteUntil):
		msg = u.noteMsg
	default:
		return
	}
	w, h := u.outSize()
	tw, th, err := u.font.SizeUTF8(msg)
	if err != nil {
		return
	}
	pad := sc(14)
	box := sdl.Rect{X: w/2 - int32(tw)/2 - pad, Y: h/2 - int32(th)/2 - pad/2, W: int32(tw) + 2*pad, H: int32(th) + pad}
	u.fillRect(box, sdl.Color{R: colPanel.R, G: colPanel.G, B: colPanel.B, A: 235})
	u.ren.SetDrawColor(c.R, c.G, c.B, 255)
	u.ren.DrawRect(&box)
	u.text(u.font, msg, c, w/2, h/2-int32(th)/2, true)
}
