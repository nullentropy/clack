package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/nullentropy/clack/chat"
)

const zaphod = "UZAPHOD01"

var (
	arthur   = chat.User{ID: "UARTHUR01", Name: "arthur", RealName: "Arthur Dent"}
	ford     = chat.User{ID: "UFORD0001", Name: "ford", RealName: "Ford Prefect"}
	marvin   = chat.User{ID: "UMARVIN01", Name: "marvin", Bot: true}
	beeble   = chat.User{ID: zaphod, Name: "zaphod", RealName: "Zaphod Beeblebrox"}
	dm       = chat.Channel{ID: "DARTHUR01", Kind: chat.Direct, Peer: arthur.ID}
	heart    = chat.Channel{ID: "CHEART001", Name: "heart-of-gold"}
	vogons   = chat.Channel{ID: "GVOGON001", Name: "mpdm-arthur--ford--zaphod-1", Kind: chat.Group}
	everyone = []chat.User{arthur, ford, marvin, beeble}
)

func TestWanted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		msg    chat.Message
		in     chat.Channel
		sender chat.User
		want   bool
	}{
		{"dm", chat.Message{User: arthur.ID, Text: "Where's my towel?"}, dm, arthur, true},
		{"own", chat.Message{User: zaphod, Text: "Hey Arthur"}, dm, chat.User{ID: zaphod}, false},
		{"bot user", chat.Message{User: marvin.ID, Text: "Life. Don't talk to me about life."}, dm, marvin, false},
		{"webhook", chat.Message{Username: "Deep Thought", Text: "42", Bot: true}, dm, chat.User{}, false},
		{"system", chat.Message{User: ford.ID, Text: "has joined", System: true}, heart, ford, false},
		{"unmentioned", chat.Message{User: ford.ID, Text: "Don't panic"}, heart, ford, false},
		{"broadcast", chat.Message{User: ford.ID, Text: "<!here> Don't panic"}, heart, ford, false},
		{"mention", chat.Message{User: ford.ID, Text: "<@" + zaphod + "> the Improbability Drive"}, heart, ford, true},
		{"labelled", chat.Message{User: ford.ID, Text: "<@" + zaphod + "|zaphod> hi"}, heart, ford, true},
		{"group", chat.Message{User: ford.ID, Text: "Vogons"}, vogons, ford, true},
	} {
		if got := wanted(tc.msg, tc.in, tc.sender, zaphod); got != tc.want {
			t.Errorf("%s: wanted = %v", tc.name, got)
		}
	}
}

type fakeSlack struct {
	users    map[string]chat.User
	channels map[string]chat.Channel
	members  map[string][]string
}

func (f fakeSlack) Info(_ context.Context, id string) (chat.Channel, error) {
	if c, ok := f.channels[id]; ok {
		return c, nil
	}
	return chat.Channel{}, errors.New("channel_not_found")
}

func (f fakeSlack) UserInfo(_ context.Context, id string) (chat.User, error) {
	if u, ok := f.users[id]; ok {
		return u, nil
	}
	return chat.User{}, errors.New("user_not_found")
}

func (f fakeSlack) Members(_ context.Context, id string) ([]string, error) { return f.members[id], nil }
func (f fakeSlack) TeamURL() string                                        { return "https://hhgttg.slack.com/" }

func newFake() fakeSlack {
	f := fakeSlack{users: map[string]chat.User{}, channels: map[string]chat.Channel{}, members: map[string][]string{
		vogons.ID: {arthur.ID, ford.ID, zaphod},
	}}
	for _, u := range everyone {
		f.users[u.ID] = u
	}
	for _, c := range []chat.Channel{dm, heart, vogons} {
		f.channels[c.ID] = c
	}
	return f
}

func TestFeed(t *testing.T) {
	var got []record
	f := newFeed(newFake(), func(r record) { got = append(got, r) })
	f.names.self = zaphod
	ctx := context.Background()
	for _, p := range []chat.Posted{
		{Channel: dm.ID, Msg: chat.Message{TS: "1.000100", User: arthur.ID, Text: "Ask <@" + zaphod + "> about <#CHEART001>"}},
		{Channel: dm.ID, Msg: chat.Message{TS: "1.000100", User: arthur.ID, Text: "Ask <@" + zaphod + "> about <#CHEART001>"}},
		{Channel: dm.ID, Msg: chat.Message{TS: "2.000100", User: zaphod, Text: "Later"}},
		{Channel: heart.ID, Msg: chat.Message{TS: "3.000100", User: marvin.ID, Text: "<@" + zaphod + "> brain the size of a planet"}},
		{Channel: heart.ID, Msg: chat.Message{TS: "4.000200", ThreadTS: "4.000100", User: ford.ID, Text: "<@" + zaphod + "> towel"}},
		{Channel: vogons.ID, Msg: chat.Message{TS: "5.000100", User: ford.ID, Text: "Poetry"}},
		{Channel: "CUNKNOWN1", Msg: chat.Message{TS: "6.000100", User: ford.ID, Text: "<@" + zaphod + ">"}},
	} {
		f.handle(ctx, p)
	}
	want := []record{
		{Channel: dm.ID, ChannelName: "Arthur Dent", Kind: "dm", User: arthur.ID, UserName: "Arthur Dent", TS: "1.000100",
			Text: "Ask @Zaphod Beeblebrox about #heart-of-gold", Permalink: "https://hhgttg.slack.com/archives/DARTHUR01/p1000100"},
		{Channel: heart.ID, ChannelName: "heart-of-gold", Kind: "channel", User: ford.ID, UserName: "Ford Prefect", TS: "4.000200", ThreadTS: "4.000100",
			Text: "@Zaphod Beeblebrox towel", Permalink: "https://hhgttg.slack.com/archives/CHEART001/p4000200?thread_ts=4.000100&cid=CHEART001"},
		{Channel: vogons.ID, ChannelName: "Arthur Dent, Ford Prefect", Kind: "group", User: ford.ID, UserName: "Ford Prefect", TS: "5.000100",
			Text: "Poetry", Permalink: "https://hhgttg.slack.com/archives/GVOGON001/p5000100"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestRecordFiles(t *testing.T) {
	var got []record
	f := newFeed(newFake(), func(r record) { got = append(got, r) })
	f.names.self = zaphod
	f.handle(context.Background(), chat.Posted{Channel: dm.ID, Msg: chat.Message{TS: "7.000100", User: arthur.ID, Files: []chat.File{
		{ID: "F0TOWEL01", Name: "towel.png", Mime: "image/png", URL: "https://files.slack.com/files-pri/T1-F0TOWEL01/towel.png", Thumb: "https://files.slack.com/t.png"},
		{ID: "link-0123abcd", Name: "image", Mime: "image/jpeg", URL: "https://example.com/babel.jpg"},
	}}})
	if len(got) != 1 {
		t.Fatalf("got %d records", len(got))
	}
	line, err := encodeLine(got[0])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"channel":"DARTHUR01","channel_name":"Arthur Dent","kind":"dm","user":"UARTHUR01","user_name":"Arthur Dent","ts":"7.000100","text":"",` +
		`"files":[{"id":"F0TOWEL01","name":"towel.png","mimetype":"image/png"}],"permalink":"https://hhgttg.slack.com/archives/DARTHUR01/p7000100"}` + "\n"
	if string(line) != want {
		t.Errorf("got  %s\nwant %s", line, want)
	}
}

type fakeFiles map[string]chat.File

func (f fakeFiles) FileInfo(_ context.Context, id string) (chat.File, error) {
	if x, ok := f[id]; ok {
		return x, nil
	}
	return chat.File{}, errors.New("file_not_found")
}

func (f fakeFiles) Download(_ context.Context, url string, w io.Writer) error {
	_, err := io.WriteString(w, "bytes of "+url)
	return err
}

func TestFetchFile(t *testing.T) {
	ctx := context.Background()
	src := fakeFiles{
		"F0TOWEL01": {ID: "F0TOWEL01", Name: "towel.png", Mime: "image/png", URL: "https://files.slack.com/towel.png", Thumb: "https://files.slack.com/t.png"},
		"F0SNEAKY1": {ID: "F0SNEAKY1", Name: "../../etc/passwd", URL: "https://files.slack.com/p"},
	}
	dir := t.TempDir()
	for _, tc := range []struct{ id, out, want string }{
		{"F0TOWEL01", "", filepath.Join(dir, "F0TOWEL01", "towel.png")},
		{"F0TOWEL01", filepath.Join(dir, "here.png"), filepath.Join(dir, "here.png")},
		{"F0TOWEL01", dir, filepath.Join(dir, "towel.png")},
		{"F0SNEAKY1", "", filepath.Join(dir, "F0SNEAKY1", "passwd")},
	} {
		got, err := fetchFile(ctx, src, tc.id, tc.out, dir)
		if err != nil || got.Path != tc.want {
			t.Errorf("%s %q: got %+v, %v; want %s", tc.id, tc.out, got, err, tc.want)
			continue
		}
		if data, _ := os.ReadFile(got.Path); string(data) != "bytes of "+src[tc.id].URL {
			t.Errorf("%s: wrote %q, want the original, not the thumbnail", tc.id, data)
		}
	}
	if _, err := fetchFile(ctx, src, "F0MISSING", "", dir); err == nil {
		t.Error("missing file: no error")
	}
}

func TestBatcher(t *testing.T) {
	t0 := time.Date(1979, 10, 12, 0, 0, 0, 0, time.UTC)
	half := func() float64 { return 0.5 }
	b := newBatcher(quietRange{10 * time.Second, 20 * time.Second}, half)
	msg := func(ts, thread chat.TS) record {
		return record{Channel: heart.ID, ChannelName: heart.Name, Kind: "channel", TS: ts, ThreadTS: thread}
	}
	b.add(t0, msg("1.0", ""))
	b.add(t0.Add(time.Second), msg("2.0", "1.0"))
	b.add(t0.Add(10*time.Second), msg("3.0", ""))
	if next, _ := b.next(); !next.Equal(t0.Add(16 * time.Second)) {
		t.Fatalf("next = %v", next.Sub(t0))
	}
	if got := b.ready(t0.Add(15 * time.Second)); len(got) != 0 {
		t.Fatalf("ready early: %+v", got)
	}
	got := b.ready(t0.Add(16 * time.Second))
	if len(got) != 1 || got[0].ThreadTS != "1.0" || len(got[0].Messages) != 1 {
		t.Fatalf("thread batch = %+v", got)
	}
	if next, _ := b.next(); !next.Equal(t0.Add(25 * time.Second)) {
		t.Fatalf("restarted timer: next = %v", next.Sub(t0))
	}
	got = b.ready(t0.Add(25 * time.Second))
	if len(got) != 1 || got[0].ThreadTS != "" || got[0].Channel != heart.ID ||
		!reflect.DeepEqual(got[0].Messages, []record{msg("1.0", ""), msg("3.0", "")}) {
		t.Fatalf("channel batch = %+v", got)
	}
	if _, ok := b.next(); ok {
		t.Fatal("batcher not empty")
	}
}

func TestFlush(t *testing.T) {
	t0 := time.Date(1979, 10, 12, 0, 0, 0, 0, time.UTC)
	b := newBatcher(defaultWindow, func() float64 { return 0 })
	b.add(t0, record{Channel: dm.ID, TS: "1.0"})
	b.add(t0, record{Channel: heart.ID, TS: "2.0"})
	got := b.flush()
	if len(got) != 2 || got[0].Channel != dm.ID || got[1].Channel != heart.ID {
		t.Fatalf("flush = %+v", got)
	}
}

func TestStreamArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want *quietRange
	}{
		{nil, nil},
		{[]string{"--window"}, &defaultWindow},
		{[]string{"--window", "5s-1m"}, &quietRange{5 * time.Second, time.Minute}},
		{[]string{"-window=30s"}, &quietRange{30 * time.Second, 30 * time.Second}},
	} {
		got, err := parseStream(tc.args)
		if err != nil || (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%q: got %v, %v", tc.args, got, err)
		}
	}
	for _, bad := range [][]string{{"--window", "20s-15s"}, {"--window", "soon"}, {"--towel"}} {
		if _, err := parseStream(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestSplitArgs(t *testing.T) {
	for _, tc := range []struct {
		args, pos     []string
		thread, limit string
	}{
		{[]string{"C1", "--limit", "5", "--thread", "1.2"}, []string{"C1"}, "1.2", "5"},
		{[]string{"--thread=1.2", "C1", "Mostly harmless"}, []string{"C1", "Mostly harmless"}, "1.2", ""},
		{[]string{"C1", "--", "-42"}, []string{"C1", "-42"}, "", ""},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		thread := fs.String("thread", "", "")
		limit := fs.String("limit", "", "")
		pos, err := splitArgs(fs, tc.args)
		if err != nil || !slices.Equal(pos, tc.pos) || *thread != tc.thread || *limit != tc.limit {
			t.Errorf("%q: %q thread=%q limit=%q %v", tc.args, pos, *thread, *limit, err)
		}
	}
}

func TestHub(t *testing.T) {
	dir, err := os.MkdirTemp("", "clk")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := streamSock(dir)
	h := &hub{}
	if err := h.serve(sock); err != nil {
		t.Fatal(err)
	}
	if err := (&hub{}).serve(sock); err == nil {
		t.Error("a second hub took over the socket")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	for !h.active() {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recs := make(chan record, 1)
	go readFeed(ctx, conn, recs)
	sent := record{Channel: dm.ID, ChannelName: "Arthur Dent", Kind: "dm", User: arthur.ID, TS: "1.0", Text: "<So long> & thanks"}
	h.publish(sent)
	if got := <-recs; !reflect.DeepEqual(got, sent) {
		t.Errorf("got %+v", got)
	}
}

func TestDispatch(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		cmd       string
		gui, fail bool
	}{
		{nil, "", true, false},
		{[]string{"-config", "/tmp/heart-of-gold"}, "", true, false},
		{[]string{"--native"}, "", true, false},
		{[]string{"stream", "--window"}, "stream", false, false},
		{[]string{"whoami"}, "whoami", false, false},
		{[]string{"file", "F0TOWEL01"}, "file", false, false},
		{[]string{"towel"}, "", false, true},
	} {
		cmd, gui, fail := dispatch(tc.args)
		if cmd != tc.cmd || gui != tc.gui || fail != tc.fail {
			t.Errorf("%q: got %q gui=%v fail=%v", tc.args, cmd, gui, fail)
		}
	}
}
