package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nullentropy/clack/chat"
)

type record struct {
	Channel     string  `json:"channel"`
	ChannelName string  `json:"channel_name"`
	Kind        string  `json:"kind"`
	User        string  `json:"user"`
	UserName    string  `json:"user_name"`
	TS          chat.TS `json:"ts"`
	ThreadTS    chat.TS `json:"thread_ts,omitempty"`
	Text        string  `json:"text"`
	Files       []file  `json:"files,omitempty"`
	Permalink   string  `json:"permalink,omitempty"`
}

type file struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimetype"`
}

// clack makes the link- IDs itself. Slack can't look them up.
func recordFiles(in []chat.File) []file {
	var out []file
	for _, f := range in {
		if !strings.HasPrefix(f.ID, "link-") {
			out = append(out, file{f.ID, f.Name, f.Mime})
		}
	}
	return out
}

func kindName(k chat.ChannelKind) string {
	switch k {
	case chat.Direct:
		return "dm"
	case chat.Group:
		return "group"
	}
	return "channel"
}

func permalink(base, channel string, ts, thread chat.TS) string {
	if base == "" {
		return ""
	}
	u := strings.TrimSuffix(base, "/") + "/archives/" + channel + "/p" + strings.Replace(string(ts), ".", "", 1)
	if thread != "" && thread != ts {
		u += "?thread_ts=" + string(thread) + "&cid=" + channel
	}
	return u
}

func wanted(m chat.Message, c chat.Channel, sender chat.User, self string) bool {
	if m.User == "" || m.User == self || m.Bot || m.System || sender.Bot {
		return false
	}
	return c.Kind.IsDM() || strings.Contains(m.Text, "<@"+self+">") || strings.Contains(m.Text, "<@"+self+"|")
}

type lookup interface {
	Info(ctx context.Context, channel string) (chat.Channel, error)
	UserInfo(ctx context.Context, id string) (chat.User, error)
	Members(ctx context.Context, channel string) ([]string, error)
	TeamURL() string
}

type known interface {
	Self() string
	User(id string) (chat.User, bool)
	Channel(id string) (chat.Channel, bool)
}

type names struct {
	api   lookup
	store known
	self  string

	mu       sync.Mutex
	users    map[string]chat.User
	channels map[string]chat.Channel
}

func newNames(api lookup) *names {
	return &names{api: api, users: map[string]chat.User{}, channels: map[string]chat.Channel{}}
}

func (n *names) me() string {
	if n.store != nil {
		return n.store.Self()
	}
	return n.self
}

func (n *names) user(ctx context.Context, id string) chat.User {
	if n.store != nil {
		if u, ok := n.store.User(id); ok {
			return u
		}
	}
	n.mu.Lock()
	u, ok := n.users[id]
	n.mu.Unlock()
	if ok {
		return u
	}
	u, err := n.api.UserInfo(ctx, id)
	if err != nil {
		log.Printf("user %s: %v", id, err)
		u = chat.User{ID: id}
	}
	n.mu.Lock()
	n.users[id] = u
	n.mu.Unlock()
	return u
}

func (n *names) channel(ctx context.Context, id string) (chat.Channel, error) {
	if n.store != nil {
		if c, ok := n.store.Channel(id); ok {
			return c, nil
		}
	}
	n.mu.Lock()
	c, ok := n.channels[id]
	n.mu.Unlock()
	if ok {
		return c, nil
	}
	c, err := n.api.Info(ctx, id)
	if err != nil {
		return chat.Channel{}, err
	}
	if c.Kind == chat.Group && len(c.Members) == 0 {
		ids, err := n.api.Members(ctx, id)
		if err != nil {
			log.Printf("members %s: %v", id, err)
		}
		for _, m := range ids {
			if m != n.me() {
				c.Members = append(c.Members, m)
			}
		}
	}
	n.mu.Lock()
	n.channels[id] = c
	n.mu.Unlock()
	return c, nil
}

func (n *names) channelName(ctx context.Context, c chat.Channel) string {
	switch c.Kind {
	case chat.Direct:
		return cmp.Or(n.user(ctx, c.Peer).Display(), c.Peer)
	case chat.Group:
		var who []string
		for _, id := range c.Members {
			who = append(who, cmp.Or(n.user(ctx, id).Display(), id))
		}
		if len(who) > 0 {
			return strings.Join(who, ", ")
		}
	}
	return c.Name
}

func (n *names) record(ctx context.Context, c chat.Channel, m chat.Message) record {
	user := func(id string) string { return n.user(ctx, id).Display() }
	channel := func(id string) string {
		c, err := n.channel(ctx, id)
		if err != nil {
			return ""
		}
		return n.channelName(ctx, c)
	}
	r := record{
		Channel: c.ID, ChannelName: n.channelName(ctx, c), Kind: kindName(c.Kind),
		User: m.User, TS: m.TS, Text: chat.Plain(m.Text, user, channel), Files: recordFiles(m.Files),
		Permalink: permalink(n.api.TeamURL(), c.ID, m.TS, m.ThreadTS),
	}
	if m.IsReply() {
		r.ThreadTS = m.ThreadTS
	}
	r.UserName = m.Username
	if m.User != "" {
		r.UserName = cmp.Or(user(m.User), m.Username, m.User)
	}
	return r
}

type feed struct {
	names  *names
	in     chan chat.Posted
	out    func(record)
	active func() bool

	seen  map[msgKey]bool
	order []msgKey
}

type msgKey struct {
	channel string
	ts      chat.TS
}

const maxSeen = 1000

func newFeed(api lookup, out func(record)) *feed {
	return &feed{names: newNames(api), in: make(chan chat.Posted, 256), out: out, seen: map[msgKey]bool{}}
}

func (f *feed) tap(ev chat.Event) {
	p, ok := ev.(chat.Posted)
	if !ok || f.active != nil && !f.active() {
		return
	}
	select {
	case f.in <- p:
	default:
		log.Printf("stream: dropped %s %s, too many waiting", p.Channel, p.Msg.TS)
	}
}

func (f *feed) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-f.in:
			f.handle(ctx, p)
		}
	}
}

func (f *feed) handle(ctx context.Context, p chat.Posted) {
	k := msgKey{p.Channel, p.Msg.TS}
	if f.seen[k] {
		return
	}
	f.seen[k] = true
	if f.order = append(f.order, k); len(f.order) > maxSeen {
		delete(f.seen, f.order[0])
		f.order = f.order[1:]
	}
	if p.Msg.User == "" || p.Msg.User == f.names.me() {
		return
	}
	c, err := f.names.channel(ctx, p.Channel)
	if err != nil {
		log.Printf("stream: %s: %v", p.Channel, err)
		return
	}
	if !wanted(p.Msg, c, f.names.user(ctx, p.Msg.User), f.names.me()) {
		return
	}
	f.out(f.names.record(ctx, c, p.Msg))
}

type tapped struct {
	chat.Backend
	tap func(chat.Event)
}

func (t tapped) Listen(ctx context.Context, emit func(chat.Event)) error {
	return t.Backend.Listen(ctx, func(ev chat.Event) {
		emit(ev)
		t.tap(ev)
	})
}

func streamSock(dir string) string { return filepath.Join(dir, "stream.sock") }

type hub struct {
	mu      sync.Mutex
	clients map[chan []byte]bool
}

func (h *hub) active() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients) > 0
}

func (h *hub) publish(r record) {
	line, err := encodeLine(r)
	if err != nil {
		log.Printf("stream: %v", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c <- line:
		default:
			log.Printf("stream: a reader fell behind, dropped %s", r.TS)
		}
	}
}

func (h *hub) serve(path string) error {
	if c, err := net.Dial("unix", path); err == nil {
		c.Close()
		return fmt.Errorf("another clack is already using %s", tilde(path))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return err
	}
	h.clients = map[chan []byte]bool{}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				log.Printf("stream: %v", err)
				return
			}
			go h.client(conn)
		}
	}()
	return nil
}

func (h *hub) client(conn net.Conn) {
	c := make(chan []byte, 256)
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(gone)
	}()
	defer func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		conn.Close()
	}()
	for {
		select {
		case <-gone:
			return
		case line := <-c:
			if _, err := conn.Write(line); err != nil {
				return
			}
		}
	}
}

func encodeLine(v any) ([]byte, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func readFeed(ctx context.Context, conn net.Conn, out chan<- record) {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	defer func() {
		if err := sc.Err(); err != nil && ctx.Err() == nil {
			log.Print(err)
		}
	}()
	for sc.Scan() {
		var r record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			log.Printf("stream: %v", err)
			continue
		}
		select {
		case out <- r:
		case <-ctx.Done():
			return
		}
	}
}
