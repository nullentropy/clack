package main

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/nullentropy/caution"
	"github.com/nullentropy/clack/chat"
)

func (sc *screen) bindKeys() {
	on := func(fn func(w *window), combos ...string) {
		for _, c := range combos {
			sc.s.OnShortcut(c, sc.onChat(fn))
		}
	}
	for n := 1; n <= 9; n++ {
		on(func(w *window) { w.openNth(n) }, fmt.Sprintf("alt+%d", n), fmt.Sprintf("cmd+%d", n))
	}
	on(func(w *window) { w.step(-1) }, "alt+up")
	on(func(w *window) { w.step(+1) }, "alt+down")
	on((*window).showSwitcher, "cmd+k", "ctrl+k")
	// macOS text fields use ctrl+f to move the caret and ctrl+g to cancel
	find, next, prev := []string{"cmd+f"}, []string{"cmd+g"}, []string{"cmd+shift+g"}
	if runtime.GOOS != "darwin" {
		find, next, prev = append(find, "ctrl+f"), append(next, "ctrl+g"), append(prev, "ctrl+shift+g")
	}
	on((*window).showFind, find...)
	on(func(w *window) { w.findStep(+1) }, next...)
	on(func(w *window) { w.findStep(-1) }, prev...)
	on(func(w *window) { w.openHuddle(w.active) }, "cmd+shift+h", "ctrl+shift+h")
}

func (w *window) buffers() []string {
	var keys []string
	for _, r := range w.sidebarRows() {
		if r.key != "" {
			keys = append(keys, r.key)
		}
	}
	return keys
}

func (w *window) openNth(n int) {
	if keys := w.buffers(); n <= len(keys) {
		w.open(keys[n-1])
	}
}

func (w *window) step(by int) {
	keys := w.buffers()
	i := slices.Index(keys, w.active)
	w.open(keys[((i+by)%len(keys)+len(keys))%len(keys)])
}

func (w *window) closeOverlay() {
	if closed := w.overlayClosed; closed != nil {
		w.overlayClosed = nil
		closed()
	}
	w.fitOverlay = nil
	w.directory = nil
	if w.overlay != nil {
		w.overlay.Remove()
		w.overlay = nil
		w.composer.Focus()
	}
}

func (w *window) showDialog(title string, width, height float64, content caution.Node) *caution.DialogNode {
	w.closeOverlay()
	dlg := caution.Dialog(title).CardSize(width, height)
	dlg.OnDismiss(w.closeOverlay)
	dlg.Kids(content)
	w.overlay = dlg
	w.root.Add(dlg)
	return dlg
}

func (w *window) closeBar(more ...caution.Node) *caution.PanelNode {
	close := caution.Button("Close").Height(26).OnClick(w.closeOverlay)
	close.Focus()
	return caution.Panel().Dock("bottom").Height(closeBarH).Kids(
		caution.HStack().Gap(8).Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}).Kids(append(more, close)...))
}

const closeBarH = 44

func (w *window) showHelp() {
	w.showDialog("Help", 620, 540, caution.Dock().Anchor(fill).Kids(
		w.closeBar(),
		caution.Scroll().Kids(
			caution.Label(helpText).Mono().FontSize(12).Wrap().Selectable().
				Anchor(caution.A{Left: caution.Px(16), Top: caution.Px(14), Right: caution.Px(16)}))))
}

const switchLimit = 8

func (w *window) showSwitcher() {
	sw := &switcher{matches: w.switchMatches, label: w.bufferLabel, hint: w.switchHint, list: caution.VStack().Gap(0).Align("stretch").NoFade(),
		pick: func(id string) {
			w.closeOverlay()
			w.switchTo(id)
		},
		search: func(query string) {
			w.closeOverlay()
			w.showSearch(query)
		}}
	field := caution.TextField("").Placeholder("Jump to or search…").OnInput(sw.filter).
		OnNav(sw.move).OnSubmit(func(string) { sw.choose() })
	sw.filter("")
	// 110 is the title bar, padding and field; each row is 26, and one more for the search row.
	w.showDialog("Jump to", 440, 110+(switchLimit+1)*26, caution.VStack().Gap(8).Align("stretch").Pad(12).Anchor(fill).Kids(field, sw.list))
	field.Focus()
	overlay := w.overlay
	go func() {
		chans, err := w.store.Browse(context.Background())
		w.s.Update(func() {
			if err != nil || w.overlay != overlay {
				return
			}
			w.directory = chans
			sw.filter(sw.query)
		})
	}()
}

func (w *window) switchTo(id string) {
	kind, ref, _ := strings.Cut(id, ":")
	switch kind {
	case "dm":
		w.notice("opening a conversation with " + w.userName(ref) + "…")
		go func() {
			c, err := w.store.OpenDM(context.Background(), ref)
			w.s.Update(func() {
				if err != nil {
					w.notice(err.Error())
					return
				}
				w.open(c.ID)
			})
		}()
	case "join":
		w.join("#" + ref)
	default:
		if id != statusKey {
			w.store.SetOpen(id, true)
		}
		w.open(id)
	}
}

type switcher struct {
	matches func(query string) []string
	label   func(id string) string
	hint    func(id string) string
	pick    func(id string)
	search  func(query string)
	list    *caution.StackNode

	query string
	shown []string
	sel   int
}

const searchRow = "search:"

func (sw *switcher) filter(query string) {
	sw.query, sw.shown, sw.sel = query, sw.matches(query), 0
	if strings.TrimSpace(query) != "" && sw.search != nil {
		sw.shown = append(sw.shown, searchRow)
	}
	sw.render()
}

func (sw *switcher) move(dir int) {
	if n := len(sw.shown); n > 0 {
		sw.sel = ((sw.sel+dir)%n + n) % n
		sw.render()
	}
}

func (sw *switcher) choose() {
	if sw.sel < len(sw.shown) {
		sw.open(sw.shown[sw.sel])
	}
}

func (sw *switcher) open(id string) {
	if id == searchRow {
		sw.search(strings.TrimSpace(sw.query))
		return
	}
	sw.pick(id)
}

func (sw *switcher) render() {
	sw.list.Clear()
	for i, id := range sw.shown {
		bg, color := "", "$inkDim"
		if i == sw.sel {
			bg, color = "$accent", "$ink"
		}
		label, hint := "", ""
		if id == searchRow {
			label = "Search messages for “" + strings.TrimSpace(sw.query) + "”"
		} else {
			label = sw.label(id)
			if sw.hint != nil {
				hint = sw.hint(id)
			}
		}
		sw.list.Add(caution.Panel().Height(26).Bg(bg).Kids(
			caution.Label(label).FontSize(14).Color(color).Anchor(caution.A{Left: caution.Px(12), Right: caution.Px(100), CenterY: caution.Px(0)}),
			caution.Label(hint).FontSize(12).Color("$inkFaint").Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}),
			caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { sw.open(id) }),
		))
	}
}

// switchMatches lists open buffers, then the user's other conversations, then
// people without a DM and public channels the user isn't in.
func (w *window) switchMatches(query string) []string {
	query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "#"))
	open := w.buffers()
	ids := slices.Clone(open)
	dms := map[string]bool{}
	joined := map[string]bool{}
	for _, c := range w.store.Channels() {
		joined[c.ID] = true
		if c.Kind == chat.Direct {
			dms[c.Peer] = true
		}
		if !slices.Contains(open, c.ID) {
			ids = append(ids, c.ID)
		}
	}
	for _, u := range w.store.Users() {
		if !dms[u.ID] && !u.Bot && u.ID != w.store.Self() {
			ids = append(ids, "dm:"+u.ID)
		}
	}
	for _, c := range w.directory {
		if !joined[c.ID] {
			ids = append(ids, "join:"+c.Name)
		}
	}
	rank := func(id string) int {
		name := strings.ToLower(strings.TrimPrefix(w.bufferLabel(id), "#"))
		r := 0
		switch {
		case strings.HasPrefix(name, query):
		case strings.Contains(name, query):
			r = 3
		default:
			return -1
		}
		switch {
		case strings.Contains(id, ":"):
			r += 2
		case !slices.Contains(open, id):
			r++
		}
		return r
	}
	var out []string
	for r := 0; r < 6; r++ {
		for _, id := range ids {
			if rank(id) == r {
				out = append(out, id)
			}
		}
	}
	return out[:min(len(out), switchLimit)]
}

func (w *window) bufferLabel(id string) string {
	kind, ref, _ := strings.Cut(id, ":")
	switch kind {
	case "dm":
		return w.userName(ref)
	case "join":
		return "#" + ref
	}
	if c, ok := w.store.Channel(id); ok {
		return w.channelLabel(c)
	}
	return id // the status buffer
}

func (w *window) switchHint(id string) string {
	kind, ref, _ := strings.Cut(id, ":")
	switch kind {
	case "dm":
		if u, ok := w.store.User(ref); ok {
			return "@" + u.Name
		}
	case "join":
		return "not joined"
	}
	return ""
}
