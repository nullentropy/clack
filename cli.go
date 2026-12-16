package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/nullentropy/clack/chat"
	"github.com/nullentropy/clack/slackapi"
)

var subcommands = map[string]func(ctx context.Context, dir string, args []string, out io.Writer) error{
	"stream":  stream,
	"history": history,
	"post":    post,
	"react":   react,
	"whoami":  whoami,
	"file":    fileCmd,
}

func dispatch(args []string) (cmd string, gui, fail bool) {
	switch {
	case len(args) == 0 || strings.HasPrefix(args[0], "-"):
		return "", true, false
	case subcommands[args[0]] != nil:
		return args[0], false, false
	}
	return "", false, true
}

const usage = `usage:
  clack stream [--window [min-max]]
  clack history <channel> [--thread ts] [--limit n]
  clack post <channel> <text> [--thread ts]
  clack react <channel> <ts> <emoji>
  clack file <file-id> [--out path]
  clack whoami`

func runCLI(name string, args []string) int {
	log.SetFlags(0)
	log.SetPrefix("clack " + name + ": ")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := subcommands[name](ctx, configDir(), args, os.Stdout); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

func splitArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if i := firstPositional(args); i > 0 {
			if err := fs.Parse(args[:i]); err != nil {
				return nil, fmt.Errorf("%w\n%s", err, usage)
			}
			args = args[i:]
		}
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func firstPositional(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
			return i
		}
		if !strings.Contains(a, "=") {
			i++ // every flag takes a value
		}
	}
	return len(args)
}

func userBackend(ctx context.Context, dir string) (*slackapi.Backend, *names, string, error) {
	t := (&app{dir: dir}).tokens()
	if !strings.HasPrefix(t.UserToken, "xoxp-") {
		return nil, nil, "", errors.New("no user token: run clack once to set it up, or set SLACK_USER_TOKEN")
	}
	b := slackapi.New(t.UserToken, t.AppToken)
	self, team, err := b.Whoami(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	n := newNames(b)
	n.self = self
	return b, n, team, nil
}

var (
	channelID = regexp.MustCompile(`^[CDG][A-Z0-9]{6,}$`)
	userID    = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
)

func resolve(ctx context.Context, b *slackapi.Backend, arg string) (string, error) {
	switch {
	case channelID.MatchString(arg):
		return arg, nil
	case userID.MatchString(arg):
		c, err := b.OpenDM(ctx, arg)
		return c.ID, err
	}
	c, err := b.Find(ctx, strings.TrimPrefix(arg, "#"))
	return c.ID, err
}

func history(ctx context.Context, dir string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	thread := fs.String("thread", "", "a thread's ts, to read its replies")
	limit := fs.Int("limit", 20, "how many messages, up to 999")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	if *limit < 1 || *limit > 999 {
		return errors.New("--limit must be from 1 to 999")
	}
	b, n, _, err := userBackend(ctx, dir)
	if err != nil {
		return err
	}
	id, err := resolve(ctx, b, pos[0])
	if err != nil {
		return err
	}
	c, err := n.channel(ctx, id)
	if err != nil {
		return err
	}
	var msgs []chat.Message
	if *thread != "" {
		msgs, err = b.Replies(ctx, id, chat.TS(*thread))
		msgs = msgs[max(0, len(msgs)-*limit):]
	} else {
		msgs, err = b.Latest(ctx, id, *limit)
	}
	if err != nil {
		return err
	}
	for _, m := range msgs {
		if m.System {
			continue
		}
		if err := writeLine(out, n.record(ctx, c, m)); err != nil {
			return err
		}
	}
	return nil
}

func post(ctx context.Context, dir string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	thread := fs.String("thread", "", "a thread's ts, to reply in it")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 || strings.TrimSpace(pos[1]) == "" {
		return errors.New(usage)
	}
	b, _, _, err := userBackend(ctx, dir)
	if err != nil {
		return err
	}
	id, err := resolve(ctx, b, pos[0])
	if err != nil {
		return err
	}
	ts, err := b.Send(ctx, id, chat.TS(*thread), pos[1])
	if err != nil {
		return fmt.Errorf("chat.postMessage: %w", err)
	}
	return writeLine(out, struct {
		Channel  string  `json:"channel"`
		TS       chat.TS `json:"ts"`
		ThreadTS string  `json:"thread_ts,omitempty"`
	}{id, ts, *thread})
}

func react(ctx context.Context, dir string, args []string, out io.Writer) error {
	pos, err := splitArgs(flag.NewFlagSet("react", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(pos) != 3 {
		return errors.New(usage)
	}
	b, _, _, err := userBackend(ctx, dir)
	if err != nil {
		return err
	}
	id, err := resolve(ctx, b, pos[0])
	if err != nil {
		return err
	}
	name := strings.Trim(pos[2], ":")
	if err := b.React(ctx, id, chat.TS(pos[1]), name); err != nil {
		return fmt.Errorf("reactions.add: %w", err)
	}
	return writeLine(out, struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Emoji   string `json:"emoji"`
		OK      bool   `json:"ok"`
	}{id, pos[1], name, true})
}

func whoami(ctx context.Context, dir string, args []string, out io.Writer) error {
	if len(args) > 0 {
		return errors.New(usage)
	}
	b, n, team, err := userBackend(ctx, dir)
	if err != nil {
		return err
	}
	return writeLine(out, struct {
		User     string `json:"user"`
		UserName string `json:"user_name"`
		Team     string `json:"team"`
		TeamURL  string `json:"team_url"`
	}{n.self, n.user(ctx, n.self).Display(), team, b.TeamURL()})
}

type fileSource interface {
	FileInfo(ctx context.Context, id string) (chat.File, error)
	Download(ctx context.Context, url string, w io.Writer) error
}

type fileResult struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	MimeType string `json:"mimetype"`
	Path     string `json:"path"`
}

func fileCmd(ctx context.Context, dir string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("file", flag.ContinueOnError)
	to := fs.String("out", "", "a file path, or a directory to save into")
	pos, err := splitArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	b, _, _, err := userBackend(ctx, dir)
	if err != nil {
		return err
	}
	r, err := fetchFile(ctx, b, pos[0], *to, filepath.Join(os.TempDir(), "clack-files"))
	if err != nil {
		return err
	}
	return writeLine(out, r)
}

func fetchFile(ctx context.Context, src fileSource, id, out, tmp string) (fileResult, error) {
	f, err := src.FileInfo(ctx, id)
	if err != nil {
		return fileResult{}, err
	}
	name := filepath.Base(f.Name)
	if name == "." || name == ".." || name == string(filepath.Separator) {
		name = f.ID
	}
	path := out
	if path == "" {
		path = filepath.Join(tmp, f.ID, name)
	} else if st, err := os.Stat(path); err == nil && st.IsDir() {
		path = filepath.Join(path, name)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fileResult{}, err
	}
	if path, err = filepath.Abs(path); err != nil {
		return fileResult{}, err
	}
	w, err := os.Create(path)
	if err != nil {
		return fileResult{}, err
	}
	err = src.Download(ctx, f.URL, w)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return fileResult{}, err
	}
	return fileResult{f.ID, f.Name, f.Mime, path}, nil
}

func writeLine(w io.Writer, v any) error {
	line, err := encodeLine(v)
	if err != nil {
		return err
	}
	_, err = w.Write(line)
	return err
}

func parseStream(args []string) (*quietRange, error) {
	var w *quietRange
	for i := 0; i < len(args); i++ {
		a := strings.TrimPrefix(args[i], "-")
		switch {
		case a == "-window" || a == "window":
			d := defaultWindow
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				var err error
				if d, err = parseWindow(args[i+1]); err != nil {
					return nil, err
				}
				i++
			}
			w = &d
		case strings.HasPrefix(a, "-window=") || strings.HasPrefix(a, "window="):
			_, v, _ := strings.Cut(a, "=")
			d, err := parseWindow(v)
			if err != nil {
				return nil, err
			}
			w = &d
		default:
			return nil, fmt.Errorf("unknown argument %q\n%s", args[i], usage)
		}
	}
	return w, nil
}

const switchEvery = 5 * time.Second

func stream(ctx context.Context, dir string, args []string, out io.Writer) error {
	w, err := parseStream(args)
	if err != nil {
		return err
	}
	recs := make(chan record, 256)
	printed := make(chan error, 1)
	go func() { printed <- printStream(ctx, recs, w, out) }()
	sock := streamSock(dir)
	started := false
	for ctx.Err() == nil {
		if conn, err := net.Dial("unix", sock); err == nil {
			log.Print("reading from the running clack app")
			started = true
			readFeed(ctx, conn, recs)
			continue
		}
		err := listenAlone(ctx, dir, sock, recs, func() { started = true })
		if err != nil && !started {
			return err
		}
		if err != nil && ctx.Err() == nil {
			log.Print(err)
			select {
			case <-ctx.Done():
			case <-time.After(switchEvery):
			}
		}
	}
	return <-printed
}

func listenAlone(ctx context.Context, dir, sock string, recs chan<- record, started func()) error {
	t := (&app{dir: dir}).tokens()
	if !strings.HasPrefix(t.UserToken, "xoxp-") || !strings.HasPrefix(t.AppToken, "xapp-") {
		return errors.New("no tokens: run clack once to set them up, or set SLACK_USER_TOKEN and SLACK_APP_TOKEN")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	backend := slackapi.New(t.UserToken, t.AppToken)
	f := newFeed(backend, func(r record) {
		select {
		case recs <- r:
		case <-ctx.Done():
		}
	})
	store := chat.NewStore(tapped{backend, f.tap}, "")
	f.names.store = store
	if err := store.Start(ctx); err != nil {
		return err
	}
	started()
	log.Print("connected to Slack directly")
	go f.run(ctx)
	tick := time.NewTicker(switchEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if conn, err := net.Dial("unix", sock); err == nil {
				conn.Close()
				return nil
			}
		}
	}
}

func printStream(ctx context.Context, recs <-chan record, w *quietRange, out io.Writer) error {
	if w == nil {
		for {
			select {
			case <-ctx.Done():
				return nil
			case r := <-recs:
				if err := writeLine(out, r); err != nil {
					return err
				}
			}
		}
	}
	b := newBatcher(*w, rand.Float64)
	emit := func(bs []batch) error {
		for _, x := range bs {
			if err := writeLine(out, x); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		var due <-chan time.Time
		if next, ok := b.next(); ok {
			due = time.After(time.Until(next))
		}
		select {
		case <-ctx.Done():
			return emit(b.flush())
		case r := <-recs:
			b.add(time.Now(), r)
		case now := <-due:
			if err := emit(b.ready(now)); err != nil {
				return err
			}
		}
	}
}
