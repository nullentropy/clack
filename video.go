package main

import (
	"net/url"
	"strings"
	"time"

	"github.com/nullentropy/caution"
	"github.com/nullentropy/caution/video"
	"github.com/nullentropy/clack/chat"
)

// reel outlives the rows that show it, because a row is rebuilt for a reaction
// or a presence change and a new player would start over from the poster.
type reel struct {
	v        *video.Node
	in       *caution.StackNode
	box      *caution.PanelNode
	f        chat.File
	poster   string
	at       float64
	err      string
	watching bool
}

func (w *window) video(f chat.File, maxW float64, inThread bool) caution.Node {
	key := "t/" + f.ID
	if inThread {
		key = "r/" + f.ID
	}
	c := w.reels[key]
	if c != nil && c.err != "" {
		return w.fileChip(f).Tip(c.err)
	}
	vw, vh := 480, 270
	if f.OrigW > 0 && f.OrigH > 0 {
		vw, vh = f.OrigW, f.OrigH
	} else if f.ThumbW > 0 && f.ThumbH > 0 {
		vw, vh = f.ThumbW, f.ThumbH
	}
	pw, ph := fit(vw, vh, maxW)
	poster := ""
	if f.Thumb != "" && f.Err == "" {
		poster = "/files/" + url.PathEscape(f.ID)
	}
	in := caution.HStack()
	if c == nil || !w.shows(c.v) {
		c = &reel{f: f}
		c.v = w.player(f).Anchor(fill).
			OnError(func(msg string) {
				c.err = msg
				c.in.Clear().Kids(w.fileChip(f).Tip(msg))
			}).
			OnTime(func(s float64) { c.at = s }).
			OnPlaying(func(playing bool) {
				if playing {
					w.watch(c)
				}
			})
		if w.reels == nil {
			w.reels = map[string]*reel{}
		}
		w.reels[key] = c
	} else {
		w.moving = append(w.moving, c)
	}
	c.in, c.poster = in, poster
	c.v.Poster(poster)
	c.box = caution.Panel().Width(pw).Height(ph).Tip(f.Name).Kids(
		enlargeIcon().Tip("Enlarge").Anchor(caution.A{Right: caution.Px(8), Top: caution.Px(8)}).Kids(
			caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { w.showVideo(c) })),
	)
	if c.v.Parent() == nil {
		c.box.Insert(0, c.v)
	}
	return in.Kids(c.box)
}

// enlargeIcon draws its corners from panels because the fonts have no glyph for it.
func enlargeIcon() *caution.PanelNode {
	stroke := func(a caution.A, w, h float64) caution.Node {
		return caution.Panel().Width(w).Height(h).Bg("$ink").Anchor(a)
	}
	px := caution.Px
	return caution.Panel().Width(26).Height(26).Bg("$panelAlt").Border("$edge", 1).Radius(4).Kids(
		stroke(caution.A{Left: px(7), Top: px(7)}, 6, 2),
		stroke(caution.A{Left: px(7), Top: px(7)}, 2, 6),
		stroke(caution.A{Right: px(7), Bottom: px(7)}, 6, 2),
		stroke(caution.A{Right: px(7), Bottom: px(7)}, 2, 6),
	)
}

func fullLabel(on bool) string {
	if on {
		return "Exit Fullscreen"
	}
	return "Fullscreen"
}

func (w *window) player(f chat.File) *video.Node {
	src, headers := f.URL, w.store.FileHeaders(f.URL)
	if !strings.HasPrefix(src, "https://") && !strings.HasPrefix(src, "http://") {
		src = "/files/" + url.PathEscape(f.ID) + "?video" // the demo's files have no address a player can fetch
	}
	v := video.New(src).Radius(4).Fit(caution.FitContain)
	for k, val := range headers {
		v.Header(k, val)
	}
	return v
}

// showVideo plays c in a dialog as large as the window allows, from where the
// inline player is, and hands the position back when the dialog closes.
func (w *window) showVideo(c *reel) {
	playing := c.v.Playing()
	c.v.Pause()
	at := c.at
	big := w.player(c.f).Poster(c.poster).Mute(c.v.Muted()).Seek(at).
		Anchor(caution.A{Left: caution.Px(12), Right: caution.Px(12), Top: caution.Px(12), Bottom: caution.Px(12)}).
		OnTime(func(s float64) { at = s })
	if playing {
		big.Play()
	}
	body := caution.Panel().Kids(big)
	big.OnError(func(msg string) {
		body.Clear().Kids(caution.Label(msg).Mono().FontSize(fontSize).Color("$inkDim").Wrap().Selectable().
			Anchor(caution.A{Left: caution.Px(16), Right: caution.Px(16), Top: caution.Px(14)}))
	})
	entered := false // only leave a fullscreen this dialog asked for
	full := caution.Button(fullLabel(w.s.Fullscreen())).Height(26).OnClick(func() {
		entered = !w.s.Fullscreen()
		w.s.SetFullscreen(entered)
	})
	dlg := w.showDialog(c.f.Name, 0, 0, caution.Dock().Anchor(fill).Kids(w.closeBar(full), body))
	dlg.OnDismiss(func() {
		if entered && w.s.Fullscreen() {
			w.s.SetFullscreen(false)
			return
		}
		w.closeOverlay()
	})
	w.fitOverlay = func(width, height float64) {
		pad := 80.0
		if w.s.Fullscreen() {
			pad = 0
		}
		dlg.CardSize(max(320, width-pad), max(240, height-pad))
	}
	w.fitOverlay(w.s.Viewport())
	w.s.OnFullscreen(func(on bool) {
		full.SetLabel(fullLabel(on))
		if !on {
			entered = false
		}
		w.fitOverlay(w.s.Viewport())
	})
	w.overlayClosed = func() {
		w.s.OnFullscreen(nil)
		if entered && w.s.Fullscreen() {
			w.s.SetFullscreen(false)
		}
		c.at = at
		c.v.Mute(big.Muted()).Seek(at)
		if big.Playing() {
			c.v.Play()
		}
	}
}

func (w *window) placeReels() {
	for _, c := range w.moving {
		c.box.Insert(0, c.v)
	}
	w.moving = nil
	for k, c := range w.reels {
		if c.err == "" && !w.shows(c.v) {
			delete(w.reels, k)
		}
	}
}

// watch pauses c once it is a screen or more out of sight, or out of the window.
func (w *window) watch(c *reel) {
	if w.s == nil || c.watching {
		return
	}
	c.watching = true
	v := c.v
	go func() {
		defer w.s.Update(func() { c.watching = false })
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
			case <-w.s.Done():
				return
			}
			done := make(chan bool, 1)
			w.s.Update(func() {
				switch {
				case !v.Playing():
				case !w.shows(v):
					v.Pause()
				default:
					v.Bounds(func(_, y, _, h float64) {
						if _, vh := w.s.Viewport(); y+h < -vh || y > 2*vh {
							v.Pause()
						}
					})
					done <- false
					return
				}
				done <- true
			})
			select {
			case stop := <-done:
				if stop {
					return
				}
			case <-w.s.Done():
				return
			}
		}
	}()
}
