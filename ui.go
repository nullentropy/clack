package main

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nullentropy/caution"
	"github.com/nullentropy/clack/chat"
)

const (
	groupWindow = 5 * time.Minute

	fontSize    = 13
	lineHeight  = 18
	threadWidth = 480

	nickWidth   = 140
	threadNick  = 120
	monoAdvance = 0.6 * fontSize

	imageW       = 360
	imageH       = 270
	threadImageW = 240

	statusKey = "status"
)

type target struct {
	channel string
	thread  chat.TS
}

type window struct {
	s            *caution.Session
	store        *chat.Store
	quit         func()
	openSettings func()
	app          *app
	focused      func() bool
	unsubscribe  func()
	changesMu    sync.Mutex
	changes      []chat.Change // drained on the session goroutine
	changesKick  chan struct{}

	showing chan struct{}
	closed  bool
	parked  map[*caution.ImageNode]parkedGIF
	reels   map[string]*reel
	moving  []*reel

	backdrop *caution.PanelNode
	backFrag string
	shimmer  bool

	menu        func()
	menuBuffers []string

	active     string  // a channel ID, or statusKey
	newSince   chat.TS // the read cursor when active opened with unread messages
	notes      []statusEntry
	local      map[string][]chat.Message // command output, never sent to slack
	statusTo   map[chat.TS]string        // the channel each status buffer line opens
	cleared    map[string]chat.TS        // the last message /clear hid, per buffer
	subtitle   string
	shownTitle string
	drafts     map[target]string
	sidebar    *sidebar
	title      *caution.LabelNode
	status     *caution.LabelNode
	timeline   *logView
	composer   *caution.TextFieldNode
	root       *caution.PanelNode

	thread         target // zero while no thread is open
	content        *caution.SplitNode
	threadView     *caution.PanelNode
	threadChannel  *caution.LabelNode
	threadLog      *logView
	threadComposer *caution.TextFieldNode

	main       *caution.DockNode
	over       *caution.PanelNode // the timeline's scroll, and what floats over it
	find       *finder
	results    *results
	threadBack *caution.ButtonNode
	far        *farView // a stretch of older history shown in place of the timeline
	farBar     *caution.PanelNode
	directory  []chat.Channel // public channels, while Jump to is open

	overlay       *caution.DialogNode
	fitOverlay    func(width, height float64)
	overlayClosed func()
	dropHint      *caution.PanelNode
	toasts        *caution.StackNode
	toastCorner   string
	threadW       float64
}

func newWindow(sc *screen, store *chat.Store) *window {
	s := sc.s
	w := &window{s: s, store: store, changesKick: make(chan struct{}, 1), app: sc.a, quit: sc.a.quit, openSettings: sc.askTokens, menu: sc.setMenu, focused: sc.isFocused,
		drafts: sc.a.takeDrafts()}
	w.renderTitle()

	me, _ := store.User(store.Self())
	w.sidebar = newSidebar(store.Team(), me.Display(), sc.a.trafficLights, w.open)

	w.title = caution.Label("").FontSize(16).Weight(700)
	w.status = caution.Label("").FontSize(12).Color("$inkFaint")
	w.timeline = newLogView(nickWidth, w.nickName, func(m chat.Message, prev *chat.Message, nickW float64) caution.Node {
		return w.messageRow(m, prev, nickW, true, w.timeline.findIn(m))
	})
	w.timeline.self = store.Self()
	w.timeline.placed = w.placeReels
	// room above the oldest message, so the find bar never covers it
	w.timeline.col.Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(8 + findBarH)})

	header := headerBar(
		caution.VStack().Gap(2).Anchor(caution.A{Left: caution.Px(20), Right: caution.Px(20), CenterY: caution.Px(0)}).
			Kids(w.title, w.status),
	)
	body := caution.Panel().Clips().Kids(caution.Scroll().InsetBottom(8).StickBottom().Anchor(fill).Kids(w.timeline.col))
	w.composer = w.mentionComposer("Message", body, func() string { return w.active }, w.drafted(w.composerKey),
		func(text string) { w.submit(w.composer, w.composerTarget(), text) })
	footer := caution.Panel().Dock("bottom").Height(60).Kids(w.composer)

	w.threadChannel = caution.Label("").FontSize(12).Color("$inkFaint")
	w.threadLog = newLogView(threadNick, w.nickName, func(m chat.Message, prev *chat.Message, nickW float64) caution.Node {
		return w.messageRow(m, prev, nickW, false, w.threadLog.findIn(m))
	})
	w.threadLog.placed = w.placeReels
	threadBody := caution.Panel().Kids(caution.Scroll().InsetBottom(8).StickBottom().Anchor(fill).Kids(w.threadLog.col))
	w.threadBack = caution.Button("‹ Results").Height(26).Hidden(true).Anchor(caution.A{Right: caution.Px(84), CenterY: caution.Px(0)}).
		OnClick(w.showResults)
	w.threadComposer = w.mentionComposer("Reply", threadBody, func() string { return w.thread.channel }, w.drafted(func() target { return w.thread }),
		func(text string) { w.submit(w.threadComposer, w.thread, text) })
	w.threadView = caution.Panel().Kids(caution.Dock().Anchor(fill).Kids(
		headerBar(
			caution.VStack().Gap(2).Anchor(caution.A{Left: caution.Px(16), CenterY: caution.Px(0)}).Kids(
				caution.Label("Thread").FontSize(16).Weight(700), w.threadChannel),
			w.threadBack,
			caution.Button("Close").Height(26).Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}).
				OnClick(w.closeThread),
		),
		caution.Panel().Dock("bottom").Height(60).Kids(w.threadComposer),
		threadBody,
	), caution.Panel().Width(1).Bg("$edge").Anchor(caution.A{Left: caution.Px(0), Top: caution.Px(0), Bottom: caution.Px(0)}))

	w.farBar = caution.Panel().Dock("bottom").Height(36).Kids(
		caution.Panel().Height(1).Bg("$edge").Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)}),
		caution.Label("Older messages").FontSize(12).Color("$inkFaint").Anchor(caution.A{Left: caution.Px(20), CenterY: caution.Px(0)}),
		caution.Button("Jump to Latest").Height(24).Anchor(caution.A{Right: caution.Px(12), CenterY: caution.Px(0)}).OnClick(w.toLatest),
	)
	w.over = body
	w.main = caution.Dock().Kids(header, footer, body)
	w.content = caution.HSplit().PinEnd().Pos(threadWidth).Min(360, 300).Kids(w.main)
	w.threadW = threadWidth
	w.content.OnResize(func(pos float64) { w.threadW = pos; w.content.Pos(pos) })

	w.backdrop = caution.Panel()
	w.root = caution.Panel().Kids(caution.HSplit().Pos(260).Min(180, 360).Anchor(fill).Kids(
		caution.Panel().Bg("$panelAlt").Kids(w.backdrop.Anchor(fill), w.sidebar.root.Anchor(fill)),
		w.content,
	))

	s.OnResize(func(width, height float64) {
		if w.fitOverlay != nil {
			w.fitOverlay(width, height)
		}
	})
	w.unsubscribe = store.Subscribe(w.queueChange)
	go w.deliverChanges()

	if last := store.Last(); store.IsOpen(last) {
		w.open(last)
	} else {
		w.open(statusKey)
	}
	if store.GroupsUnavailable() {
		w.notice("user groups are off: add the usergroups:read scope to the slack app under App Manifest and reinstall it")
	}
	return w
}

func (w *window) renderTitle() {
	title := w.store.Team()
	if n := w.store.Pings(); n > 0 {
		title = fmt.Sprintf("%s (%d)", title, n)
	}
	if title != w.shownTitle {
		w.shownTitle = title
		w.s.SetTitle(title)
	}
}

func (w *window) close() {
	w.unsubscribe()
	w.closed = true
	w.noteVisible(true)
}

var fill = caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0), Bottom: caution.Px(0)}

func headerBar(kids ...caution.Node) *caution.PanelNode {
	return caution.Panel().Dock("top").Height(56).WindowDrag().Kids(kids...).Kids(
		caution.Panel().Height(1).Bg("$edge").Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Bottom: caution.Px(0)}),
	)
}

// queueChange runs on the goroutine reading slack events. It must not wait on
// the UI, because a late ack makes slack send the event again.
func (w *window) queueChange(c chat.Change) {
	w.changesMu.Lock()
	if !slices.Contains(w.changes, c) {
		w.changes = append(w.changes, c)
	}
	w.changesMu.Unlock()
	select {
	case w.changesKick <- struct{}{}:
	default:
	}
}

func (w *window) deliverChanges() {
	defer w.unsubscribe()
	for {
		select {
		case <-w.s.Done():
			return
		case <-w.changesKick:
		}
		w.changesMu.Lock()
		cs := w.changes
		w.changes = nil
		w.changesMu.Unlock()
		w.s.Update(func() {
			for _, c := range cs {
				w.changed(c)
			}
		})
	}
}

func (w *window) changed(c chat.Change) {
	w.renderTitle()
	if c.User != "" {
		w.timeline.restyle(c.User)
		w.threadLog.restyle(c.User)
		w.renderHeader()
	}
	if c.Channel == "" {
		w.renderStatus()
	}
	if w.active == statusKey || c.Channel != "" && c.Channel == w.active {
		w.markRead()
		w.renderHeader()
		w.renderTimeline()
	}
	if c.Channel != "" && c.Channel == w.thread.channel {
		w.renderThread()
	}
	w.renderSidebar()
}

func (w *window) open(id string) {
	if id != w.thread.channel {
		w.closeThread()
	}
	if id != w.active {
		w.composer.SetValueNow(w.drafts[target{channel: id}])
		w.dropFar()
		w.timeline.spot = ""
		if w.find != nil {
			w.closeFind()
		}
	}
	w.store.SetLast(id)
	w.store.Activity()
	if id == statusKey {
		w.active = id
		w.renderHeader()
		w.composer.Placeholder("/join a channel or person, or /help")
		w.markRead()
		w.renderTimeline()
		w.renderSidebar()
		w.composer.Focus()
		return
	}
	c, ok := w.store.Channel(id)
	if !ok {
		return
	}
	w.active = id
	w.renderHeader()
	w.composer.Placeholder("Message " + w.channelLabel(c))
	w.store.Load(context.Background(), id)
	w.newSince = ""
	if w.store.Unread(id) > 0 {
		w.newSince = w.store.LastRead(id)
	}
	w.markRead()
	if last := w.renderTimeline(); last != nil {
		last.Reveal()
	}
	w.renderSidebar()
	w.composer.Focus()
}

// markRead does nothing until the window has the user's attention.
func (w *window) markRead() {
	switch {
	case !w.focused():
	case w.active == statusKey:
		w.store.SeeMentions()
	default:
		w.store.MarkRead(w.active)
	}
}

func (w *window) composerTarget() target {
	if w.active == statusKey {
		return target{}
	}
	return target{channel: w.active}
}

func (w *window) composerKey() target { return target{channel: w.active} }

func (w *window) drafted(key func() target) func(string) {
	return func(text string) {
		w.typed(text)
		if text == "" {
			delete(w.drafts, key())
		} else {
			w.drafts[key()] = text
		}
	}
}

func (w *window) mentionComposer(placeholder string, host *caution.PanelNode, channel func() string, input, submit func(string)) *caution.TextFieldNode {
	field := caution.TextField("").Placeholder(placeholder).
		Anchor(caution.A{Left: caution.Px(16), Right: caution.Px(16), Top: caution.Px(8)})
	p := w.newMentionPopup(field, channel, host)
	return field.OnInput(func(text string) { input(text); p.update(text) }).
		OnSubmit(p.onSubmit(submit)).
		OnNav(p.move).
		OnTab(p.onTab(w.onTab(field, channel)))
}

func (w *window) reactionLine(rs []chat.Reaction) *caution.StackNode {
	row := caution.HStack().Gap(12)
	for _, r := range rs {
		color := "$inkDim"
		if slices.Contains(r.Users, w.store.Self()) {
			color = "$accent"
		}
		row.Add(caution.Label(reactionLabel(r)).Mono().FontSize(fontSize).Color(color).
			Tip(strings.Join(w.userNames(r.Users), ", ")))
	}
	return row
}

func reactionLabel(r chat.Reaction) string {
	name, ok := chat.EmojiName(r.Name)
	if !ok {
		name = r.Name
	}
	return fmt.Sprintf("%s ×%d", name, len(r.Users))
}

func (w *window) userNames(ids []string) []string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = w.userName(id)
	}
	return names
}

// body marks what find matches, the first match strongest, as Mac find does.
func (w *window) body(runs []chat.Run, color string, find *regexp.Regexp) []caution.Node {
	var nodes []caution.Node
	var spans []caution.Span
	found := false
	flush := func() {
		if len(spans) > 0 {
			nodes = append(nodes, w.richText(spans, color))
			spans = nil
		}
	}
	for _, r := range runs {
		if r.Pre {
			flush()
			var text caution.Node = caution.Label(r.Text).Mono().FontSize(fontSize).Color("$ink").Wrap().Selectable().Grow(1)
			if find != nil && find.MatchString(r.Text) {
				text = w.richText(w.findSpans(chat.Run{Text: r.Text}, find, &found), "$ink").Grow(1)
			}
			nodes = append(nodes, caution.HStack().Gap(8).Align("stretch").Kids(caution.Panel().Width(3).Bg("$code"), text))
			continue
		}
		spans = append(spans, w.findSpans(r, find, &found)...)
	}
	flush()
	if len(nodes) == 0 {
		nodes = append(nodes, w.richText([]caution.Span{{Text: "", Mono: true}}, color))
	}
	return nodes
}

func (w *window) findSpans(r chat.Run, find *regexp.Regexp, found *bool) []caution.Span {
	if find == nil {
		return []caution.Span{w.span(r)}
	}
	var out []caution.Span
	for _, p := range findPieces(r.Text, find) {
		piece := r
		piece.Text = p.text
		sp := w.span(piece)
		switch {
		case p.match && !*found:
			sp.Bg, sp.Color, *found = "$findNow", "$findNowInk", true
		case p.match:
			sp.Bg = "$find"
		}
		out = append(out, sp)
	}
	return out
}

func (w *window) richText(spans []caution.Span, color string) *caution.RichTextNode {
	return caution.RichText(spans...).FontSize(fontSize).Color(color).Selectable().OnSpanClick(w.spanClick)
}

func (w *window) span(r chat.Run) caution.Span {
	sp := caution.Span{Text: r.Text, Mono: true, Bold: r.Bold, Italic: r.Italic}
	switch {
	case r.User == w.store.Self():
		sp.Color, sp.Bold = "$highlight", true
	case r.User != "":
		sp.Color = nickColor(r.User)
	case r.Channel != "":
		sp.Color, sp.Action = "$link", "channel:"+r.Channel
	case r.Link != "":
		sp.Color, sp.Action = "$link", "url:"+r.Link
	}
	if r.Code {
		sp.Bg = "$code"
	}
	if r.Strike {
		sp.Color = "$inkFaint"
	}
	return sp
}

func (w *window) spanClick(action string) {
	kind, ref, _ := strings.Cut(action, ":")
	switch kind {
	case "url":
		if err := openURL(ref); err != nil {
			w.notice("couldn't open link: " + err.Error())
		}
	case "channel":
		if _, ok := w.store.Channel(ref); !ok {
			w.notice("you're not in that channel · /join it first")
			return
		}
		w.store.SetOpen(ref, true)
		w.open(ref)
	case "huddle":
		w.openHuddle(ref)
	case "file":
		w.download(ref)
	case "thread":
		channel, ts, _ := strings.Cut(ref, "/")
		w.openThread(channel, chat.TS(ts))
	}
}

func (w *window) download(id string) {
	f, ok := w.store.File(id)
	if !ok {
		return
	}
	dir, err := downloadsDir()
	if err != nil {
		w.notice("couldn't find your Downloads folder: " + err.Error())
		return
	}
	w.notice(fmt.Sprintf("downloading %s (%s)…", f.Name, byteSize(f.Size)))
	go func() {
		path, err := saveFile(context.Background(), w.store, id, dir)
		w.s.Update(func() {
			if err != nil {
				w.notice(fmt.Sprintf("couldn't download %s: %v", f.Name, err))
				return
			}
			w.notice("saved " + path)
		})
	}()
}

func (w *window) linkLine(u string) *caution.RichTextNode {
	return w.richText([]caution.Span{
		{Text: "↗ ", Mono: true, Color: "$link", Action: "url:" + u},
		{Text: u, Mono: true, Color: "$inkFaint", Action: "url:" + u},
	}, "$inkFaint")
}

func openURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("clack only opens web links, not %s:", u.Scheme)
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "/usr/bin/open"
	}
	cmd := exec.Command(opener, u.String())
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// for auto-away
func (w *window) typed(text string) {
	if text != "" {
		w.store.Typed()
	}
}

func (w *window) submit(field *caution.TextFieldNode, to target, text string) {
	if field == w.composer {
		delete(w.drafts, w.composerKey())
	} else {
		delete(w.drafts, w.thread)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	field.ClearValue()
	if sb, ok := parseSubst(text); ok {
		w.substitute(to, sb)
		return
	}
	if w.command(to, text) || to.channel == "" {
		return
	}
	w.post(to, strings.TrimPrefix(text, "/")) // "//x" sends "/x"
}

func (w *window) post(to target, text string) {
	text = linkMentions(text, w.mentionables(to.channel))
	go func() {
		if err := w.store.Send(context.Background(), to.channel, to.thread, text); err != nil {
			w.s.Update(func() { w.notice("send failed: " + err.Error()) })
		}
	}()
}

const maxLocal = 50

func (w *window) notice(text string) {
	if w.active == statusKey || w.active == "" {
		w.note(text)
		return
	}
	if w.local == nil {
		w.local = map[string][]chat.Message{}
	}
	lines := append(w.local[w.active], chat.Message{TS: chat.TSFromTime(time.Now()), Username: noteNick, Text: text})
	w.local[w.active] = lines[max(0, len(lines)-maxLocal):]
	w.renderTimeline()
}

func (w *window) openThread(channel string, ts chat.TS) {
	if t := (target{channel, ts}); t != w.thread {
		w.threadComposer.SetValueNow(w.drafts[t])
		w.thread = t
		w.threadLog.spot = ""
	}
	if w.results != nil {
		w.results.pane.Remove()
	}
	w.threadBack.Hidden(w.results == nil)
	if c, ok := w.store.Channel(channel); ok {
		w.threadChannel.SetText(w.channelLabel(c))
	}
	if w.threadView.Parent() == nil {
		w.content.Add(w.threadView)
	}
	w.store.LoadThread(context.Background(), channel, ts)
	if last := w.renderThread(); last != nil {
		last.Reveal()
	}
	w.unpark()
	w.threadComposer.Focus()
}

func (w *window) closeThread() {
	if w.thread == (target{}) {
		return
	}
	w.thread = target{}
	w.threadView.Remove()
	w.composer.Focus()
}

func (w *window) setFX(cfg fxSettings, theme map[string]string, focused bool) {
	var back caution.FX
	if cfg.sidebar {
		back = backdrop(theme)
		back.Animate = focused
	}
	cfg.shimmer = cfg.shimmer && focused
	// the theme's colors are in the frag's uniforms, so compare those too
	if key := fmt.Sprint(back.Frag, back.Uniforms, back.Animate); key != w.backFrag {
		w.backFrag = key
		w.backdrop.Clear()
		if back.Frag != "" {
			w.backdrop.Add(caution.Shader(back).Anchor(fill))
		}
	}
	if cfg.shimmer != w.shimmer {
		w.shimmer = cfg.shimmer
		w.timeline.key, w.threadLog.key = "", "" // rows are cached, so build them again
		w.renderTimeline()
		if w.thread.channel != "" {
			w.renderThread()
		}
	}
}

func (w *window) renderThread() *caution.StackNode {
	t := w.thread
	w.store.MarkThreadRead(t.channel, t.thread)
	return w.threadLog.sync(t.channel+"/"+string(t.thread), w.store.Thread(t.channel, t.thread), "Loading…")
}

func (w *window) channelLabel(c chat.Channel) string {
	switch c.Kind {
	case chat.Direct:
		return w.userName(c.Peer)
	case chat.Group:
		if len(c.Members) == 0 {
			return c.Name
		}
		names := make([]string, len(c.Members))
		for i, id := range c.Members {
			names[i] = w.userName(id)
		}
		slices.Sort(names)
		return strings.Join(names, ", ")
	}
	return "#" + c.Name
}

// presenceLine is "" when the user is neither away nor has a status.
func (w *window) presenceLine(id string) string {
	if id == "" {
		return ""
	}
	var parts []string
	if w.store.UserAway(id) {
		parts = append(parts, "away")
	}
	if u, ok := w.store.User(id); ok {
		if s := u.StatusLine(time.Now()); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " · ")
}

func (w *window) userName(id string) string {
	if u, ok := w.store.User(id); ok {
		return u.Display()
	}
	return id
}

func (w *window) channelName(id string) string {
	if c, ok := w.store.Channel(id); ok {
		return c.Name
	}
	return ""
}

var kindLabel = map[chat.ChannelKind]string{
	chat.Public:  "public channel",
	chat.Private: "private channel",
	chat.Group:   "group message",
	chat.Direct:  "direct message",
}

func (w *window) renderHeader() {
	if w.active == statusKey {
		w.title.SetText("status")
		w.subtitle = "mentions from conversations you haven't opened"
	} else if c, ok := w.store.Channel(w.active); ok {
		w.title.SetText(w.channelLabel(c))
		w.subtitle = kindLabel[c.Kind]
		if c.Topic != "" {
			w.subtitle = chat.Plain(c.Topic, w.userName, w.channelName)
		}
		if p := w.presenceLine(c.Peer); c.Kind == chat.Direct && p != "" {
			w.subtitle = p
		}
	}
	w.renderStatus()
}

func (w *window) renderStatus() {
	line := w.subtitle
	if w.store.Away() {
		line = "away · " + line
	}
	if p := w.store.MarkProblem(); p != "" {
		line += " · " + p
	}
	switch l := w.store.Link(); l.State {
	case chat.Connecting:
		line += " · connecting…"
	case chat.Offline:
		line += " · offline: " + fmt.Sprint(l.Err) + " · /tokens to change them"
	}
	w.status.SetText(line)
}

func (w *window) renderTimeline() *caution.StackNode {
	if w.active == statusKey {
		return w.renderStatusBuffer()
	}
	if w.far != nil && w.far.channel == w.active {
		w.timeline.newSince = ""
		return w.timeline.sync("far|"+w.active, w.far.msgs, "")
	}
	msgs, _ := w.store.Timeline(w.active)
	if lines := w.local[w.active]; len(lines) > 0 {
		msgs = slices.SortedStableFunc(slices.Values(append(msgs, lines...)), func(a, b chat.Message) int { return cmp.Compare(a.TS, b.TS) })
	}
	msgs = w.afterClear(w.active, msgs)
	w.timeline.newSince = w.newSince
	return w.timeline.sync(w.active+"|"+string(w.newSince), msgs, "No messages yet.")
}

func (w *window) afterClear(buffer string, msgs []chat.Message) []chat.Message {
	mark, ok := w.cleared[buffer]
	if !ok {
		return msgs
	}
	return slices.DeleteFunc(slices.Clone(msgs), func(m chat.Message) bool { return m.TS <= mark })
}

func (w *window) clear() {
	var msgs []chat.Message
	if w.active == statusKey {
		w.notes = nil
		for _, m := range w.store.Mentions() {
			msgs = append(msgs, m.Msg)
		}
	} else {
		msgs, _ = w.store.Timeline(w.active)
	}
	if len(msgs) == 0 {
		w.renderTimeline()
		return
	}
	if w.cleared == nil {
		w.cleared = map[string]chat.TS{}
	}
	w.cleared[w.active] = slices.MaxFunc(msgs, func(a, b chat.Message) int { return strings.Compare(string(a.TS), string(b.TS)) }).TS
	w.renderTimeline()
}

type logView struct {
	col            *caution.StackNode
	row            func(m chat.Message, prev *chat.Message, nickW float64) caution.Node
	nick           func(m chat.Message) string
	nickW, maxNick float64
	key            string
	empty          string
	shown          []chat.Message
	slots          []*caution.StackNode
	newSince       chat.TS
	self           string
	markAt         int // index of the message under the rule, -1 before it's placed, or markDropped
	spot           chat.TS
	find           *regexp.Regexp // what to mark in the spot's text
	reveal         bool           // scroll to spot once its row is built
	under          float64        // the height of a bar floating over the top
	spotReach      *caution.PanelNode
	placed         func() // runs once new rows are in, before the rows they replace go
}

const markDropped = -2

func newLogView(maxNick float64, nick func(chat.Message) string, row func(m chat.Message, prev *chat.Message, nickW float64) caution.Node) *logView {
	col := caution.VStack().Gap(0).Align("stretch").NoFade().
		Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(8)})
	return &logView{col: col, row: row, nick: nick, maxNick: maxNick, markAt: -1}
}

func (v *logView) sync(key string, msgs []chat.Message, empty string) *caution.StackNode {
	nickW := v.nickWidth(msgs)
	if v.key == key && nickW <= v.nickW && v.dropFront(msgs) {
		n := len(v.shown)
		for i := range n {
			if !msgs[i].Equal(v.shown[i]) {
				v.refill(msgs, i)
			}
		}
		v.add(msgs, n)
		v.shown = slices.Clone(msgs)
		return nil
	}
	if v.key == key && len(v.shown) == 0 && len(msgs) == 0 && v.empty == empty {
		return nil
	}
	v.key, v.empty, v.shown, v.slots, v.markAt, v.nickW = key, empty, slices.Clone(msgs), nil, -1, nickW
	v.col.Clear()
	if len(msgs) == 0 {
		v.col.Add(caution.Panel().Height(40).Kids(caution.Label(empty).Mono().FontSize(fontSize).Color("$inkFaint").
			Anchor(caution.A{Left: caution.Px(20), Right: caution.Px(20), CenterY: caution.Px(0)})))
		return nil
	}
	return v.add(msgs, 0)
}

func (v *logView) restyle(user string) {
	for i, m := range v.shown {
		if m.User == user {
			v.refill(v.shown, i)
		}
	}
}

func (v *logView) nickWidth(msgs []chat.Message) float64 {
	longest := 0
	for _, m := range msgs {
		longest = max(longest, utf8.RuneCountInString(v.nick(m)))
	}
	return min(math.Ceil(float64(longest)*monoAdvance), v.maxNick)
}

func (v *logView) dropFront(msgs []chat.Message) bool {
	if len(v.shown) == 0 || len(msgs) == 0 {
		return false
	}
	k := slices.IndexFunc(v.shown, func(m chat.Message) bool { return m.TS == msgs[0].TS })
	if k < 0 || len(msgs) < len(v.shown)-k ||
		!slices.EqualFunc(msgs[:len(v.shown)-k], v.shown[k:], func(a, b chat.Message) bool { return a.TS == b.TS }) {
		return false
	}
	if k == 0 {
		return true
	}
	for _, s := range v.slots[:k] {
		s.Remove()
	}
	v.slots, v.shown = v.slots[k:], v.shown[k:]
	if v.markAt >= 0 {
		if v.markAt -= k; v.markAt < 0 {
			v.markAt = markDropped
		}
	}
	v.refill(msgs, 0)
	return true
}

func (v *logView) refill(msgs []chat.Message, i int) {
	slot := v.slots[i]
	old := slot.NumKids()
	slot.Kids(v.fill(msgs, i)...)
	if v.placed != nil {
		v.placed()
	}
	for range old {
		slot.Kid(0).Base().Remove()
	}
}

func (v *logView) add(msgs []chat.Message, from int) *caution.StackNode {
	var last *caution.StackNode
	for i := from; i < len(msgs); i++ {
		if m := msgs[i]; v.newSince != "" && v.markAt == -1 && m.TS > v.newSince && m.User != v.self {
			v.markAt = i
		}
		last = caution.VStack().Gap(0).Align("stretch").Kids(v.fill(msgs, i)...)
		v.col.Add(last)
		v.slots = append(v.slots, last)
		if v.reveal && msgs[i].TS == v.spot {
			v.revealSpot()
		}
	}
	if v.placed != nil {
		v.placed()
	}
	return last
}

// setSpot marks find's matches in the message at ts, scrolling to it now or
// once it loads.
func (v *logView) setSpot(ts chat.TS, find *regexp.Regexp) {
	old := v.spot
	v.spot, v.find, v.reveal = ts, find, ts != ""
	for i, m := range v.shown {
		if m.TS != old && m.TS != ts {
			continue
		}
		v.refill(v.shown, i)
		if m.TS == ts && ts != "" {
			v.revealSpot()
		}
	}
}

func (v *logView) findIn(m chat.Message) *regexp.Regexp {
	if v.spot != "" && m.TS == v.spot {
		return v.find
	}
	return nil
}

func (v *logView) revealSpot() {
	v.spotReach.Reveal()
	v.reveal = false
}

func (v *logView) fill(msgs []chat.Message, i int) []caution.Node {
	var kids []caution.Node
	if prevOnScreen(msgs, i) == nil {
		kids = append(kids, dayDivider(msgs[i].TS.Time()))
	}
	if i == v.markAt {
		kids = append(kids, newMarker())
	}
	row := v.row(msgs[i], v.prev(msgs, i), v.nickW)
	if v.spot != "" && msgs[i].TS == v.spot {
		row.Base().Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)})
		// revealing this, which reaches up behind any floating bar, keeps the row itself in sight
		v.spotReach = caution.Panel().Width(1).Anchor(caution.A{Left: caution.Px(0), Top: caution.Px(-v.under), Bottom: caution.Px(0)})
		row = caution.Panel().Kids(v.spotReach, row)
	}
	return append(kids, row)
}

func (v *logView) prev(msgs []chat.Message, i int) *chat.Message {
	if i == v.markAt {
		return nil
	}
	return prevOnScreen(msgs, i)
}

func prevOnScreen(msgs []chat.Message, i int) *chat.Message {
	if i == 0 || !sameDay(msgs[i-1].TS.Time(), msgs[i].TS.Time()) {
		return nil
	}
	return &msgs[i-1]
}

func (w *window) nickName(m chat.Message) string {
	if m.System {
		return noteNick
	}
	if u, ok := w.store.User(m.User); ok && u.Display() != "" {
		return u.Display()
	}
	return m.Username
}

func (w *window) messageRow(m chat.Message, prev *chat.Message, nickW float64, replies bool, find *regexp.Regexp) *caution.StackNode {
	grouped := prev != nil && !prev.System && !m.System && prev.User == m.User && prev.Username == m.Username &&
		m.TS.Time().Sub(prev.TS.Time()) < groupWindow

	name := w.nickName(m)
	if fit := int(nickW / monoAdvance); utf8.RuneCountInString(name) > fit {
		name = string([]rune(name)[:fit-1]) + "…"
	}
	nick := caution.Panel().Width(nickW).Height(lineHeight)
	if !grouped {
		color := nickColor(m.User + m.Username)
		if m.User != "" && w.store.UserAway(m.User) {
			color = faded(color)
		}
		label := caution.Label(name).Mono().FontSize(fontSize).Weight(700).Color(color).
			Anchor(caution.A{Right: caution.Px(0), Top: caution.Px(0)})
		if tip := w.presenceLine(m.User); tip != "" {
			label.Tip(w.nickName(m) + " · " + tip)
		}
		nick.Kids(label)
	}

	var lines []caution.Node
	if replies && m.Broadcast {
		lines = append(lines, w.broadcastLine(w.active, m))
	}
	color := "$ink"
	if isNote(m) || m.System || m.Pending {
		color = "$inkDim"
	}
	runs := chat.Format(m.Text, w.userName, w.channelName)
	if m.System && len(runs) > 0 {
		runs[0].Text = strings.TrimPrefix(runs[0].Text, "@") // "@Arthur has joined the channel" reads as IRC's "arthur has joined"
	}
	if len(runs) > 0 || len(m.Files) == 0 && len(m.Attachments) == 0 && len(m.Tables) == 0 {
		lines = append(lines, w.body(runs, color, find)...)
	}
	for _, u := range chat.HiddenURLs(m.Text) {
		lines = append(lines, w.linkLine(u))
	}
	if replies && m.Huddle == chat.HuddleLive && w.active != statusKey {
		lines = append(lines, w.huddleLine(w.active))
	}
	maxW := float64(imageW)
	if !replies {
		maxW = threadImageW
	}
	for _, f := range m.Files {
		lines = append(lines, w.attachment(f, maxW, !replies))
	}
	for _, a := range m.Attachments {
		lines = append(lines, w.card(a))
	}
	for _, t := range m.Tables {
		lines = append(lines, w.table(t)...)
	}
	if len(m.Reactions) > 0 {
		lines = append(lines, w.reactionLine(m.Reactions))
	}
	if to := w.statusTo[m.TS]; replies && w.active == statusKey && to != "" {
		lines = append(lines, w.openLine(to))
	}
	if replies && m.Replies > 0 {
		channel, ts := w.active, m.TS
		lines = append(lines, caution.Panel().Height(lineHeight).Kids(
			caution.Label(replyLine(m)).
				Mono().FontSize(fontSize).Color(replyColor(m)).Anchor(caution.A{Left: caution.Px(0), Top: caution.Px(0)}),
			caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { w.openThread(channel, ts) }),
		))
	}

	return caution.HStack().Gap(8).Pad(1).Kids(
		caution.Panel().Width(8).Height(1),
		caution.Label(m.TS.Time().Format("15:04")).Mono().FontSize(fontSize).Color("$inkFaint"),
		nick,
		caution.Label("│").Mono().FontSize(fontSize).Color("$inkFaint"),
		w.textColumn(m, lines),
		caution.Panel().Width(8).Height(1),
	).Tip(m.TS.Time().Format("Monday, January 2 at 15:04"))
}

func (w *window) broadcastLine(channel string, m chat.Message) *caution.PanelNode {
	text := "replied to a thread"
	if root := snippet(chat.Plain(m.Root, w.userName, w.channelName)); root != "" {
		text += ": " + root
	}
	return caution.Panel().Height(lineHeight).Clips().Kids(
		w.richText([]caution.Span{{Text: text, Mono: true, Color: "$inkFaint", Action: "thread:" + channel + "/" + string(m.ThreadTS)}}, "$inkFaint").
			Anchor(caution.A{Left: caution.Px(0), Right: caution.Px(0), Top: caution.Px(0)}))
}

const snippetChars = 80

func snippet(text string) string {
	text, _, cut := strings.Cut(strings.TrimSpace(text), "\n")
	if r := []rune(text); len(r) > snippetChars {
		text, cut = string(r[:snippetChars]), true
	}
	if cut {
		return strings.TrimRight(text, " ") + "…"
	}
	return text
}

func (w *window) card(a chat.Attachment) *caution.StackNode {
	var runs []chat.Run
	for _, part := range []struct {
		text string
		bold bool
	}{{a.Title, true}, {clip(a.Text), false}} {
		if part.text == "" {
			continue
		}
		if len(runs) > 0 {
			runs = append(runs, chat.Run{Text: "\n"})
		}
		for _, r := range chat.Format(part.text, w.userName, w.channelName) {
			r.Bold = r.Bold || part.bold
			runs = append(runs, r)
		}
	}
	bar := a.Color
	if bar == "" {
		bar = "$inkFaint"
	}
	card := caution.HStack().Gap(8).Align("stretch").Kids(
		caution.Panel().Width(3).Bg(bar),
		caution.VStack().Gap(2).Align("stretch").Grow(1).Kids(w.body(runs, "$ink", nil)...))
	if a.Pretext == "" {
		return card
	}
	return caution.VStack().Gap(2).Align("stretch").Kids(append(w.body(chat.Format(a.Pretext, w.userName, w.channelName), "$ink", nil), card)...)
}

const tableCellChars = 40

func (w *window) table(t chat.Table) []caution.Node {
	var out []caution.Node
	for _, line := range tableLines(t, func(s string) string { return chat.Plain(s, w.userName, w.channelName) }) {
		out = append(out, caution.Panel().Height(lineHeight).Clips().Kids(
			caution.Label(line).Mono().FontSize(fontSize).Color("$ink").Anchor(caution.A{Left: caution.Px(0), Top: caution.Px(0)})))
	}
	return out
}

// cellWidth counts mono columns, drawing an emoji two wide.
func cellWidth(s string) int {
	n, last, prev, flag := 0, 0, rune(0), false
	for _, r := range s {
		w := 1
		switch {
		case prev == '\u200D', r == '\u200D', r >= 0x1F3FB && r <= 0x1F3FF, r == 0x20E3:
			w = 0
		case r == '\uFE0F':
			w = 2 - last // a text symbol drawn as emoji
			if last == 0 {
				w = 0
			}
		case r >= 0x1F1E6 && r <= 0x1F1FF:
			w = 2
			if flag {
				w = 0
			}
		case r >= 0x1F000:
			w = 2
		}
		flag = r >= 0x1F1E6 && r <= 0x1F1FF && !flag
		n += w
		if r != '\uFE0F' {
			last = w
		} else {
			last += w
		}
		prev = r
	}
	return n
}

func tableLines(t chat.Table, plain func(string) string) []string {
	cols := 0
	for _, row := range t.Rows {
		cols = max(cols, len(row))
	}
	cells := make([][]string, len(t.Rows))
	widths := make([]int, cols)
	for i, row := range t.Rows {
		cells[i] = make([]string, cols)
		for j, c := range row {
			text := strings.Join(strings.Fields(plain(c)), " ")
			if r := []rune(text); len(r) > tableCellChars {
				text = string(r[:tableCellChars-1]) + "…"
			}
			cells[i][j] = text
			widths[j] = max(widths[j], cellWidth(text))
		}
	}
	rule := func(left, mid, right string) string {
		var b strings.Builder
		b.WriteString(left)
		for j, wd := range widths {
			if j > 0 {
				b.WriteString(mid)
			}
			b.WriteString(strings.Repeat("─", wd+2))
		}
		return b.String() + right
	}
	out := []string{rule("┌", "┬", "┐")}
	for i, row := range cells {
		var b strings.Builder
		b.WriteString("│")
		for j, text := range row {
			gap := widths[j] - cellWidth(text)
			left := 0
			if j < len(t.Align) {
				switch t.Align[j] {
				case "right":
					left = gap
				case "center":
					left = gap / 2
				}
			}
			fmt.Fprintf(&b, " %*s%s%*s │", left, "", text, gap-left, "")
		}
		out = append(out, b.String())
		if i == 0 && len(cells) > 1 {
			out = append(out, rule("├", "┼", "┤"))
		}
	}
	return append(out, rule("└", "┴", "┘"))
}

// cardLines and cardChars match where slack folds a long card.
const (
	cardLines = 6
	cardChars = 600
)

func clip(text string) string {
	cut := len(text)
	if lines := strings.SplitAfterN(text, "\n", cardLines+1); len(lines) > cardLines {
		cut = len(text) - len(lines[cardLines]) - 1
	}
	if cut > cardChars {
		cut = cardChars
		for !utf8.RuneStart(text[cut]) {
			cut--
		}
	}
	if cut == len(text) {
		return text
	}
	text = text[:cut]
	if open := strings.LastIndexByte(text, '<'); open > strings.LastIndexByte(text, '>') {
		text = text[:open] // don't leave half a link
	}
	return strings.TrimRight(text, " \n") + " …"
}

func (w *window) textColumn(m chat.Message, lines []caution.Node) *caution.StackNode {
	col := caution.VStack().Gap(2).Align("stretch").Grow(1).Kids(lines...)
	if w.shimmer && w.store.MentionsMe(m) {
		col.Effect(shimmer)
	}
	return col
}

func replyLine(m chat.Message) string {
	s := fmt.Sprintf("└─ %d %s", m.Replies, plural(m.Replies, "reply", "replies"))
	if m.NewReplies > 0 {
		s += fmt.Sprintf(" · %d new", m.NewReplies)
	}
	return s
}

func replyColor(m chat.Message) string {
	if m.NewReplies > 0 {
		return "$highlight"
	}
	return "$accent"
}

func (w *window) attachment(f chat.File, maxW float64, inThread bool) caution.Node {
	if f.IsVideo() {
		return w.video(f, maxW, inThread)
	}
	if f.Err != "" {
		return caution.Label(fmt.Sprintf("[%s · couldn't load: %s]", f.Name, f.Err)).
			Mono().FontSize(fontSize).Color("$inkDim").Wrap().Selectable()
	}
	if !f.IsImage() || f.ThumbW <= 0 || f.ThumbH <= 0 {
		return w.fileChip(f)
	}
	pw, ph := fit(f.ThumbW, f.ThumbH, maxW)
	img := caution.Image("/files/" + url.PathEscape(f.ID)).Anchor(fill).Fit("contain").Radius(4).Alt(f.Name)
	w.animate(img, f, false)
	return caution.HStack().Kids(caution.Panel().Width(pw).Height(ph).Tip(f.Name).Kids(
		img,
		caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { w.showImage(f) }),
	))
}

func (w *window) fileChip(f chat.File) *caution.RichTextNode {
	return w.richText([]caution.Span{
		{Text: "[", Mono: true},
		{Text: "↓ " + f.Name, Mono: true, Color: "$link", Action: "file:" + f.ID},
		{Text: " · " + byteSize(f.Size) + "]", Mono: true},
	}, "$inkDim")
}

func fit(w, h int, maxW float64) (float64, float64) {
	scale := min(1, maxW/float64(w), imageH/float64(h))
	return float64(w) * scale, float64(h) * scale
}

func (w *window) showImage(f chat.File) {
	img := caution.Image("/files/" + url.PathEscape(f.ID) + "?full").Fit("contain").Alt(f.Name).
		Anchor(caution.A{Left: caution.Px(12), Right: caution.Px(12), Top: caution.Px(12), Bottom: caution.Px(12)})
	dlg := w.showDialog(f.Name, 0, 0, caution.Dock().Anchor(fill).Kids(
		w.closeBar(),
		caution.Panel().Kids(
			img,
			caution.Glass().Anchor(fill).OnPick(func(float64, float64, caution.Node) { w.closeOverlay() }),
		),
	))
	w.fitOverlay = func(width, height float64) {
		dlg.CardSize(max(320, width-80), max(240, height-80))
	}
	w.fitOverlay(w.s.Viewport())
	w.animate(img, f, true)
}

func byteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

func nickColor(key string) string {
	h := fnv.New32a()
	h.Write([]byte(key))
	return fmt.Sprintf("$nick%d", h.Sum32()%nickColors)
}

func newMarker() *caution.PanelNode {
	return caution.Panel().Height(20).Kids(
		caution.Panel().Height(1).Bg("$danger").Anchor(caution.A{Left: caution.Px(16), Right: caution.Px(56), CenterY: caution.Px(0)}),
		caution.Label("new").Mono().FontSize(12).Weight(700).Color("$danger").
			Anchor(caution.A{Right: caution.Px(16), CenterY: caution.Px(0)}),
	)
}

func dayDivider(t time.Time) *caution.PanelNode {
	label := t.Format("Monday, January 2")
	if sameDay(t, time.Now()) {
		label = "Today"
	} else if sameDay(t, time.Now().AddDate(0, 0, -1)) {
		label = "Yesterday"
	}
	return caution.Panel().Height(28).Kids(
		caution.Label("── " + label + " ──").Mono().FontSize(fontSize).Color("$inkDim").
			Anchor(caution.A{CenterX: caution.Px(0), CenterY: caution.Px(0)}),
	)
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
