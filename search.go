package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nullentropy/caution"
	"github.com/nullentropy/clack/chat"
)

const (
	searchPause = 300 * time.Millisecond
	findBarH    = 44
	// findControlsW leaves room right of the find field for "Searching…" and the buttons.
	findControlsW = 290
)

type finder struct {
	channel string
	query   string
	hits    []chat.Hit
	at      int
	seq     int // a reply to an older query is dropped
	bar     *caution.PanelNode
	field   *caution.TextFieldNode
	count   *caution.LabelNode
	unbind  func()
}

func (w *window) showFind() {
	if w.active == statusKey {
		w.showSearch("")
		return
	}
	if w.find != nil {
		w.find.field.Focus()
		return
	}
	f := &finder{channel: w.active}
	w.find = f
	label := w.active
	if c, ok := w.store.Channel(w.active); ok {
		label = w.channelLabel(c)
	}
	f.field = caution.TextField("").Placeholder("Find in " + label).Debounce(searchPause).
		Anchor(caution.A{Left: caution.Px(16), Right: caution.Px(findControlsW), CenterY: caution.Px(0)}).
		OnInput(func(q string) { w.findQuery(f, q) }).
		OnSubmit(func(string) { w.findStep(+1) }).
		OnNav(func(dir int) { w.findStep(-dir) }).
		OnDismiss(w.closeFind)
	f.count = caution.Label("").FontSize(12).Color("$inkFaint")
	f.bar = caution.Panel().Height(findBarH).Bg("$panel").Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)}).Kids(
		f.field,
		caution.HStack().Gap(8).Align("center").Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}).Kids(
			f.count,
			caution.Button("↑").Height(26).Tip("Older match").OnClick(func() { w.findStep(+1) }),
			caution.Button("↓").Height(26).Tip("Newer match").OnClick(func() { w.findStep(-1) }),
			caution.Button("Done").Height(26).OnClick(w.closeFind),
		),
		caution.Panel().Height(1).Bg("$edge").Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Bottom: caution.Px(0)}),
	)
	f.unbind = w.s.OnShortcut("shift+enter", func() { w.findStep(-1) })
	w.over.Add(f.bar)
	w.timeline.under = findBarH
	f.field.Focus()
}

func (w *window) closeFind() {
	f := w.find
	if f == nil {
		return
	}
	w.find = nil
	f.unbind()
	f.bar.Remove()
	w.timeline.under = 0
	w.timeline.setSpot("", nil)
	w.threadLog.setSpot("", nil)
	w.composer.Focus()
}

func (w *window) findQuery(f *finder, query string) {
	f.seq++
	seq := f.seq
	query = strings.TrimSpace(query)
	f.query = query
	if query == "" {
		f.hits, f.at = nil, 0
		f.count.SetText("")
		w.timeline.setSpot("", nil)
		return
	}
	f.count.SetText("Searching…")
	go func() {
		hits, err := w.store.Search(context.Background(), query+" in:<#"+f.channel+">", true)
		w.s.Update(func() {
			if seq != f.seq || w.find != f {
				return
			}
			if err != nil {
				f.count.SetText("Search failed")
				w.notice("search failed: " + err.Error())
				return
			}
			f.hits, f.at = hits, 0
			w.findShow(f)
		})
	}()
}

// findStep moves by older matches, or newer ones when by is negative, and
// wraps around like any Mac find bar.
func (w *window) findStep(by int) {
	f := w.find
	if f == nil || len(f.hits) == 0 {
		return
	}
	n := len(f.hits)
	f.at = ((f.at+by)%n + n) % n
	w.findShow(f)
}

func (w *window) findShow(f *finder) {
	if len(f.hits) == 0 {
		f.count.SetText("No matches")
		w.timeline.setSpot("", nil)
		return
	}
	f.count.SetText(fmt.Sprintf("%d of %d", f.at+1, len(f.hits)))
	w.jump(f.hits[f.at], f.query)
	f.field.Focus()
}

type results struct {
	hits      []chat.Hit
	sel       int
	seq       int
	ran       string
	searching bool
	pane      *caution.PanelNode
	field     *caution.TextFieldNode
	count     *caution.LabelNode
	list      *caution.StackNode
	scroll    *caution.ScrollNode
}

func (w *window) showSearch(query string) {
	r := w.results
	if r == nil {
		r = &results{}
		w.results = r
		r.count = caution.Label("").FontSize(12).Color("$inkFaint")
		r.field = caution.TextField("").Placeholder("Search messages").Debounce(searchPause).
			Anchor(caution.A{Left: caution.Px(12), Right: caution.Px(12), Top: caution.Px(8)}).
			OnInput(func(q string) { w.runSearch(r, q) }).
			OnSubmit(func(q string) {
				if strings.TrimSpace(q) != r.ran {
					w.runSearch(r, q)
				} else if r.sel < len(r.hits) {
					w.pickResult(r, r.sel)
				}
			}).
			OnNav(func(dir int) { w.moveResult(r, dir) }).
			OnDismiss(w.closeSearch)
		r.list = caution.VStack().Gap(0).Align("stretch").NoFade().
			Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)})
		r.scroll = caution.Scroll().InsetBottom(8).Kids(r.list)
		r.pane = caution.Panel().Kids(caution.Dock().Anchor(fill).Kids(
			headerBar(
				caution.VStack().Gap(2).Anchor(caution.A{Left: caution.Px(16), CenterY: caution.Px(0)}).Kids(
					caution.Label("Search").FontSize(16).Weight(700), r.count),
				caution.Button("Close").Height(26).Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}).
					OnClick(w.closeSearch),
			),
			caution.Panel().Dock("top").Height(48).Kids(r.field),
			r.scroll,
		), caution.Panel().Width(1).Bg("$edge").Anchor(caution.A{Left: caution.Px(0), Top: caution.Px(0), Bottom: caution.Px(0)}))
	}
	if query != "" {
		r.field.SetValueNow(query)
		w.runSearch(r, query)
	}
	w.closeThread()
	w.showResults()
}

func (w *window) showResults() {
	if w.results == nil {
		return
	}
	w.threadView.Remove()
	w.thread = target{}
	if w.results.pane.Parent() == nil {
		w.content.Add(w.results.pane)
	}
	w.results.field.Focus()
}

func (w *window) closeSearch() {
	if w.results == nil {
		return
	}
	w.results.pane.Remove()
	w.results = nil
	w.threadBack.Hidden(true)
	w.composer.Focus()
}

func (w *window) runSearch(r *results, query string) {
	r.seq++
	seq := r.seq
	query = strings.TrimSpace(query)
	r.ran, r.searching = query, query != ""
	if query == "" {
		r.hits, r.sel = nil, 0
		r.count.SetText("")
		w.renderResults(r)
		return
	}
	r.count.SetText("Searching…")
	go func() {
		hits, err := w.store.Search(context.Background(), query, false)
		w.s.Update(func() {
			if seq != r.seq || w.results != r {
				return
			}
			r.searching = false
			if err != nil {
				r.count.SetText("Search failed: " + err.Error())
				return
			}
			r.hits, r.sel = hits, 0
			r.count.SetText(fmt.Sprintf("%d %s", len(hits), plural(len(hits), "result", "results")))
			w.renderResults(r)
		})
	}()
}

func (w *window) moveResult(r *results, dir int) {
	if n := len(r.hits); n > 0 {
		r.sel = ((r.sel+dir)%n + n) % n
		w.renderResults(r)
	}
}

func (w *window) pickResult(r *results, i int) {
	r.sel = i
	w.renderResults(r)
	h := r.hits[i]
	w.jump(h, r.ran)
	if h.Thread == "" && w.results == r {
		r.field.Focus()
	}
}

func (w *window) renderResults(r *results) {
	r.list.Clear()
	for i, h := range r.hits {
		bg := "#00000000"
		if i == r.sel {
			bg = "$accent"
		}
		where := "#" + h.ChannelName
		if c, ok := w.store.Channel(h.Channel); ok {
			where = w.channelLabel(c)
		}
		if h.Thread != "" {
			where += " · thread"
		}
		head := w.richText([]caution.Span{
			{Text: where, Bold: true, Color: "$ink"},
			{Text: "  " + w.nickName(h.Msg), Color: nickColor(h.Msg.User + h.Msg.Username)},
			{Text: "  " + hitTime(h.Msg.TS.Time(), time.Now()), Color: "$inkFaint"},
		}, "$ink").FontSize(12).SingleLine()
		text := strings.Join(strings.Fields(chat.Plain(h.Msg.Text, w.userName, w.channelName)), " ")
		if t := []rune(text); len(t) > hitChars {
			text = string(t[:hitChars]) + "…"
		}
		body := caution.Panel().Height(hitTextH).Clips().Kids(
			w.richText(markTerms(text, findPattern(h.Words, r.ran)), "$inkDim").Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)}))
		row := caution.Panel().Height(hitRowH).Clips().Bg(bg).Kids(
			caution.VStack().Gap(4).Align("stretch").Anchor(caution.A{Left: caution.Px(16), Right: caution.Px(16), Top: caution.Px(9)}).Kids(head, body),
			caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { w.pickResult(r, i) }),
		)
		r.list.Add(row)
		if i == r.sel {
			row.Reveal()
		}
	}
	if len(r.hits) == 0 && r.ran != "" && !r.searching {
		r.list.Add(caution.Panel().Height(40).Kids(caution.Label("No messages match.").Mono().FontSize(fontSize).Color("$inkFaint").
			Anchor(caution.A{Left: caution.Px(16), CenterY: caution.Px(0)})))
	}
}

// hitTextH is two lines of a message.
const (
	hitChars = 200
	hitTextH = 42
	hitRowH  = hitTextH + 38
)

func hitTime(t, now time.Time) string {
	switch {
	case sameDay(t, now):
		return t.Format("15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2 15:04")
	}
	return t.Format("Jan 2, 2006")
}

// searchTerms leaves out Slack's modifiers, such as in:#general, and
// excluded words, since neither appears in a hit's text.
func searchTerms(query string) []string {
	var out []string
	for _, f := range strings.Fields(query) {
		f = strings.Trim(f, `"*`)
		if f == "" || strings.HasPrefix(f, "-") || strings.Contains(f, ":") {
			continue
		}
		out = append(out, f)
	}
	return out
}

// findPattern matches the words slack says it matched, or failing that any
// word starting with a term, since slack matches words and their stems.
func findPattern(words []string, query string) *regexp.Regexp {
	end := `\w*`
	if len(words) > 0 {
		end = `\b`
	} else {
		words = searchTerms(query)
	}
	if len(words) == 0 {
		return nil
	}
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = regexp.QuoteMeta(w)
	}
	return regexp.MustCompile(`(?i)\b(?:` + strings.Join(quoted, "|") + `)` + end)
}

type piece struct {
	text  string
	match bool
}

func findPieces(text string, find *regexp.Regexp) []piece {
	var out []piece
	last := 0
	for _, m := range find.FindAllStringIndex(text, -1) {
		if m[0] > last {
			out = append(out, piece{text: text[last:m[0]]})
		}
		out = append(out, piece{text: text[m[0]:m[1]], match: true})
		last = m[1]
	}
	if last < len(text) || len(out) == 0 {
		out = append(out, piece{text: text[last:]})
	}
	return out
}

func markTerms(text string, find *regexp.Regexp) []caution.Span {
	if find == nil {
		return []caution.Span{{Text: text, Mono: true}}
	}
	var out []caution.Span
	for _, p := range findPieces(text, find) {
		sp := caution.Span{Text: p.text, Mono: true}
		if p.match {
			sp.Bold, sp.Color = true, "$ink"
		}
		out = append(out, sp)
	}
	return out
}

type farView struct {
	channel string
	msgs    []chat.Message
}

// jump shows a hit in its conversation, or in Slack when the user isn't in it.
func (w *window) jump(h chat.Hit, query string) {
	if _, ok := w.store.Channel(h.Channel); !ok {
		if err := openURL(h.Permalink); err != nil {
			w.notice("couldn't open the message: " + err.Error())
		}
		return
	}
	w.store.SetOpen(h.Channel, true)
	if w.active != h.Channel {
		w.open(h.Channel)
	}
	find := findPattern(h.Words, query)
	if h.Thread == "" {
		w.showAt(h.Channel, h.Msg.TS, find)
		w.threadLog.setSpot("", nil)
		return
	}
	w.showAt(h.Channel, h.Thread, nil)
	w.openThread(h.Channel, h.Thread)
	w.threadLog.setSpot(h.Msg.TS, find)
}

func (w *window) showAt(channel string, ts chat.TS, find *regexp.Regexp) {
	w.timeline.setSpot(ts, find)
	if w.far != nil && slices.ContainsFunc(w.far.msgs, func(m chat.Message) bool { return m.TS == ts }) {
		return
	}
	if msgs, _ := w.store.Timeline(channel); len(msgs) > 0 && ts >= msgs[0].TS {
		w.leaveFar()
		return
	}
	go func() {
		far, err := w.store.Around(context.Background(), channel, ts)
		w.s.Update(func() {
			if w.active != channel || w.timeline.spot != ts {
				return
			}
			if err != nil {
				w.notice("couldn't load the message: " + err.Error())
				return
			}
			if far == nil {
				w.leaveFar()
				return
			}
			w.far = &farView{channel: channel, msgs: far}
			if w.farBar.Parent() == nil {
				w.main.Insert(w.main.NumKids()-1, w.farBar)
			}
			w.renderTimeline()
		})
	}()
}

func (w *window) dropFar() {
	w.far = nil
	w.farBar.Remove()
}

func (w *window) leaveFar() {
	if w.far != nil {
		w.dropFar()
		w.renderTimeline()
	}
}

func (w *window) toLatest() {
	w.timeline.setSpot("", nil)
	w.dropFar()
	if last := w.renderTimeline(); last != nil {
		last.Reveal()
	}
}
