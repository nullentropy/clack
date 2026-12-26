package slackapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nullentropy/clack/chat"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

type Backend struct {
	api     *slack.Client
	token   string
	apiURL  string
	Debug   bool
	self    string
	url     string
	handles map[string]string // handle to ID, for reading group DM names

	mu   sync.Mutex
	bots map[string]string // ID to name, for apps whose messages don't name them
}

func New(userToken, appToken string) *Backend {
	return &Backend{api: slack.New(userToken, slack.OptionAppLevelToken(appToken)), token: userToken, apiURL: slack.APIURL, bots: map[string]string{}}
}

func (b *Backend) Bootstrap(ctx context.Context) (chat.Snapshot, error) {
	auth, err := b.api.AuthTestContext(ctx)
	if err != nil {
		return chat.Snapshot{}, fmt.Errorf("auth.test: %w", err)
	}
	// Socket mode gives up when slack refuses the token, so try it now
	// while the error can still be reported.
	if _, _, err := b.api.StartSocketModeContext(ctx); err != nil {
		return chat.Snapshot{}, fmt.Errorf("the app-level token can't open Socket Mode (%w): check Socket Mode is on, and make a new token with connections:write under Basic Information", err)
	}
	members, err := b.api.GetUsersContext(ctx)
	if err != nil {
		return chat.Snapshot{}, fmt.Errorf("users.list: %w", err)
	}
	b.self, b.url = auth.UserID, auth.URL
	b.handles = make(map[string]string, len(members))
	users := make([]chat.User, 0, len(members))
	for _, u := range members {
		b.handles[u.Name] = u.ID
		if u.Deleted {
			continue
		}
		users = append(users, user(u))
	}

	channels, err := b.conversations(ctx)
	if err != nil {
		return chat.Snapshot{}, err
	}
	snap := chat.Snapshot{Team: auth.Team, TeamID: auth.TeamID, Self: auth.UserID, Users: users, Channels: channels}
	snap.Groups, snap.GroupsUnavailable = b.groups(ctx)
	if p, err := b.api.GetUserPresenceContext(ctx, auth.UserID); err == nil {
		snap.Away = p.ManualAway
	} else {
		log.Printf("users.getPresence: %v", err)
	}
	return snap, nil
}

func (b *Backend) conversations(ctx context.Context) ([]chat.Channel, error) {
	var channels []chat.Channel
	params := &slack.GetConversationsForUserParameters{
		Types:           []string{"public_channel", "private_channel", "mpim", "im"},
		Limit:           200,
		ExcludeArchived: true,
	}
	for {
		page, cursor, err := b.api.GetConversationsForUserContext(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("users.conversations: %w", err)
		}
		for _, c := range page {
			channels = append(channels, b.channel(c))
		}
		if cursor == "" {
			return channels, nil
		}
		params.Cursor = cursor
	}
}

func (b *Backend) Whoami(ctx context.Context) (user, team string, err error) {
	auth, err := b.api.AuthTestContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("auth.test: %w", err)
	}
	b.self, b.url = auth.UserID, auth.URL
	return auth.UserID, auth.Team, nil
}

func (b *Backend) TeamURL() string { return b.url }

func (b *Backend) UserInfo(ctx context.Context, id string) (chat.User, error) {
	var u *slack.User
	err := retry(ctx, func() (err error) {
		u, err = b.api.GetUserInfoContext(ctx, id)
		return err
	})
	if err != nil {
		return chat.User{}, fmt.Errorf("users.info: %w", err)
	}
	return user(*u), nil
}

func (b *Backend) Find(ctx context.Context, name string) (chat.Channel, error) {
	all, err := b.conversations(ctx)
	if err != nil {
		return chat.Channel{}, err
	}
	for _, c := range all {
		if c.Name == name {
			return c, nil
		}
	}
	return chat.Channel{}, fmt.Errorf("you aren't in a conversation called #%s", name)
}

func (b *Backend) groups(ctx context.Context) ([]chat.UserGroup, bool) {
	gs, err := b.api.GetUserGroupsContext(ctx, slack.GetUserGroupsOptionIncludeUsers(true))
	if err != nil {
		if strings.Contains(err.Error(), "missing_scope") {
			return nil, true
		}
		log.Printf("usergroups.list: %v", err)
		return nil, false
	}
	out := make([]chat.UserGroup, 0, len(gs))
	for _, g := range gs {
		if g.DateDelete != 0 {
			continue
		}
		out = append(out, chat.UserGroup{ID: g.ID, Handle: g.Handle, Name: g.Name, Members: g.Users})
	}
	return out, false
}

func user(u slack.User) chat.User {
	out := chat.User{
		ID: u.ID, Name: u.Name, RealName: cmp.Or(u.Profile.DisplayName, u.RealName), Avatar: u.Profile.Image72,
		Status: u.Profile.StatusText, StatusEmoji: u.Profile.StatusEmoji,
		Bot: u.IsBot || u.ID == "USLACKBOT",
	}
	if u.Profile.StatusExpiration > 0 {
		out.StatusUntil = time.Unix(int64(u.Profile.StatusExpiration), 0)
	}
	return out
}

// slackUser copies only the fields that user reads.
func slackUser(u slackevents.User) slack.User {
	return slack.User{ID: u.ID, Name: u.Name, RealName: u.RealName, IsBot: u.IsBot, Profile: slack.UserProfile{
		DisplayName: u.Profile.DisplayName, Image72: u.Profile.Image72,
		StatusText: u.Profile.StatusText, StatusEmoji: u.Profile.StatusEmoji, StatusExpiration: u.Profile.StatusExpiration,
	}}
}

func (b *Backend) channel(c slack.Channel) chat.Channel {
	out := chat.Channel{ID: c.ID, Name: c.Name, Topic: c.Topic.Value}
	switch {
	case c.IsIM:
		out.Kind, out.Peer = chat.Direct, c.User
	case c.IsMpIM:
		out.Kind = chat.Group
		out.Members = groupMembers(c.Name, b.handles, b.self)
	case c.IsPrivate:
		out.Kind = chat.Private
	}
	return out
}

var groupName = regexp.MustCompile(`^mpdm-(.+)-\d+$`)

func groupMembers(name string, handles map[string]string, self string) []string {
	m := groupName.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	var out []string
	for _, h := range strings.Split(m[1], "--") {
		if id, ok := handles[h]; ok && id != self {
			out = append(out, id)
		}
	}
	return out
}
func retry(ctx context.Context, call func() error) error {
	for {
		err := call()
		var limited *slack.RateLimitedError
		if !errors.As(err, &limited) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(limited.RetryAfter):
		}
	}
}

func (b *Backend) Info(ctx context.Context, channel string) (chat.Channel, error) {
	var c *slack.Channel
	err := retry(ctx, func() (err error) {
		c, err = b.api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channel})
		return err
	})
	if err != nil {
		return chat.Channel{}, fmt.Errorf("conversations.info: %w", err)
	}
	return b.channel(*c), nil
}

func (b *Backend) Upload(ctx context.Context, channel string, thread chat.TS, name string, data []byte) error {
	_, err := b.api.UploadFileContext(ctx, slack.UploadFileParameters{
		Reader: bytes.NewReader(data), FileSize: len(data), Filename: name, Title: name,
		Channel: channel, ThreadTimestamp: string(thread),
	})
	if err != nil && strings.Contains(err.Error(), "missing_scope") {
		return errors.New("Slack refused: the user token needs the files:write scope")
	}
	if err != nil {
		return fmt.Errorf("files upload: %w", err)
	}
	return nil
}

func (b *Backend) ReadCursor(ctx context.Context, channel string) (chat.TS, error) {
	var c *slack.Channel
	err := retry(ctx, func() (err error) {
		c, err = b.api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channel})
		return err
	})
	if err != nil {
		return "", fmt.Errorf("conversations.info: %w", err)
	}
	return chat.TS(c.LastRead), nil
}

func (b *Backend) Join(ctx context.Context, name string) (chat.Channel, error) {
	all, err := b.Browse(ctx)
	if err != nil {
		return chat.Channel{}, err
	}
	for _, c := range all {
		if c.Name != name {
			continue
		}
		joined, _, _, err := b.api.JoinConversationContext(ctx, c.ID)
		if err != nil {
			return chat.Channel{}, fmt.Errorf("conversations.join: %w", err)
		}
		return b.channel(*joined), nil
	}
	return chat.Channel{}, fmt.Errorf("no public channel called #%s", name)
}

func (b *Backend) Browse(ctx context.Context) ([]chat.Channel, error) {
	var out []chat.Channel
	params := &slack.GetConversationsParameters{Types: []string{"public_channel"}, ExcludeArchived: true, Limit: 1000}
	for {
		var page []slack.Channel
		var cursor string
		err := retry(ctx, func() (err error) {
			page, cursor, err = b.api.GetConversationsContext(ctx, params)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("conversations.list: %w", err)
		}
		for _, c := range page {
			out = append(out, b.channel(c))
		}
		if cursor == "" {
			return out, nil
		}
		params.Cursor = cursor
	}
}

func (b *Backend) OpenDM(ctx context.Context, user string) (chat.Channel, error) {
	c, _, _, err := b.api.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{user}, ReturnIM: true})
	if err != nil {
		return chat.Channel{}, fmt.Errorf("conversations.open: %w", err)
	}
	return chat.Channel{ID: c.ID, Kind: chat.Direct, Peer: user}, nil
}

func (b *Backend) History(ctx context.Context, channel string) ([]chat.Message, error) {
	return b.Latest(ctx, channel, 100)
}

func (b *Backend) Latest(ctx context.Context, channel string, n int) ([]chat.Message, error) {
	resp, err := b.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: channel, Limit: n})
	if err != nil {
		return nil, fmt.Errorf("conversations.history: %w", err)
	}
	// slack returns newest first
	out := make([]chat.Message, len(resp.Messages))
	for i, m := range resp.Messages {
		out[len(out)-1-i] = withRoot(b.message(ctx, m.Msg), m.Root)
	}
	b.huddleStates(ctx, channel, out)
	return out, nil
}

func (b *Backend) huddleStates(ctx context.Context, channel string, msgs []chat.Message) {
	newest := true
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Huddle == chat.NotHuddle {
			continue
		}
		if !newest {
			msgs[i].Huddle = chat.HuddleEnded
			continue
		}
		newest = false
		room, err := b.huddleRoom(ctx, channel, msgs[i].TS)
		if err != nil {
			log.Printf("huddle %s/%s: %v", channel, msgs[i].TS, err)
			continue
		}
		msgs[i].Huddle = huddleState(room)
	}
}

func (b *Backend) huddleRoom(ctx context.Context, channel string, ts chat.TS) (*slack.HuddleRoom, error) {
	var r struct {
		slack.SlackResponse
		Messages []struct {
			Room *slack.HuddleRoom `json:"room"`
		} `json:"messages"`
	}
	form := url.Values{"channel": {channel}, "latest": {string(ts)}, "inclusive": {"true"}, "limit": {"1"}}
	if err := b.call(ctx, "conversations.history", form, &r); err != nil {
		return nil, err
	}
	if len(r.Messages) == 0 {
		return nil, nil
	}
	return r.Messages[0].Room, nil
}

func huddleState(room *slack.HuddleRoom) chat.Huddle {
	switch {
	case room == nil:
		return chat.HuddleUnknown
	case room.HasEnded || room.DateEnd > 0:
		return chat.HuddleEnded
	}
	return chat.HuddleLive
}

func (b *Backend) Members(ctx context.Context, channel string) ([]string, error) {
	var out []string
	params := &slack.GetUsersInConversationParameters{ChannelID: channel, Limit: 1000}
	for {
		page, cursor, err := b.api.GetUsersInConversationContext(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("conversations.members: %w", err)
		}
		out = append(out, page...)
		if cursor == "" {
			return out, nil
		}
		params.Cursor = cursor
	}
}

func (b *Backend) Search(ctx context.Context, query string, byTime bool) ([]chat.Hit, error) {
	params := slack.NewSearchParameters()
	params.Count, params.Highlight = searchHits, true
	if byTime {
		params.Sort, params.SortDirection, params.Count = "timestamp", "desc", searchMax
	}
	var resp *slack.SearchMessages
	err := retry(ctx, func() (err error) {
		resp, err = b.api.SearchMessagesContext(ctx, query, params)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("search.messages: %w", err)
	}
	out := make([]chat.Hit, len(resp.Matches))
	for i, m := range resp.Matches {
		words, text := highlighted(m.Text)
		out[i] = chat.Hit{Channel: m.Channel.ID, ChannelName: m.Channel.Name, Thread: permalinkThread(m.Permalink), Permalink: m.Permalink,
			Words: words, Msg: chat.Message{TS: chat.TS(m.Timestamp), User: m.User, Username: m.Username, Text: text}}
		if out[i].Thread == out[i].Msg.TS {
			out[i].Thread = ""
		}
	}
	return out, nil
}

const (
	searchHits = 50
	searchMax  = 100 // as many as search.messages returns in one page
)

// highlighted takes out the marks slack puts around each word it matched,
// and returns those words.
func highlighted(text string) (words []string, plain string) {
	parts := strings.Split(text, "\ue000")
	for _, p := range parts[1:] {
		if w, _, ok := strings.Cut(p, "\ue001"); ok && w != "" && !slices.Contains(words, strings.ToLower(w)) {
			words = append(words, strings.ToLower(w))
		}
	}
	return words, strings.NewReplacer("\ue000", "", "\ue001", "").Replace(text)
}

// permalinkThread reads the parent's TS from a reply's permalink, the only
// place search.messages says a hit is in a thread.
func permalinkThread(link string) chat.TS {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return chat.TS(u.Query().Get("thread_ts"))
}

func (b *Backend) Around(ctx context.Context, channel string, ts chat.TS, before, after int) ([]chat.Message, bool, error) {
	var older, newer *slack.GetConversationHistoryResponse
	err := retry(ctx, func() (err error) {
		older, err = b.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: channel, Latest: string(ts), Inclusive: true, Limit: before + 1})
		return err
	})
	if err == nil {
		// with only oldest set, slack returns the messages just after it
		err = retry(ctx, func() (err error) {
			newer, err = b.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
				ChannelID: channel, Oldest: string(ts), Limit: after})
			return err
		})
	}
	if err != nil {
		return nil, false, fmt.Errorf("conversations.history: %w", err)
	}
	all := append(newer.Messages, older.Messages...) // each newest first
	out := make([]chat.Message, len(all))
	for i, m := range all {
		out[len(out)-1-i] = withRoot(b.message(ctx, m.Msg), m.Root)
	}
	b.huddleStates(ctx, channel, out)
	return out, !newer.HasMore, nil
}

var systemSubtypes = map[string]bool{
	"channel_topic": true, "group_topic": true,
	"channel_join": true, "group_join": true,
	"channel_leave": true, "group_leave": true,
	"huddle_thread": true,
}

func (b *Backend) message(ctx context.Context, m slack.Msg) chat.Message {
	username := m.Username
	switch {
	// a user posting through an app, clack included, is still that user
	case username != "" || m.BotID == "" || m.User != "":
	case m.BotProfile != nil:
		username = m.BotProfile.Name
	default: // incoming webhooks have no user and no bot profile
		username = b.botName(ctx, m.BotID)
	}
	text := m.Text
	if m.SubType == "huddle_thread" && text == "" {
		text = "A huddle started" // slack's wording; the huddle's thread hangs off this message
	}
	return chat.Message{
		System:      systemSubtypes[m.SubType],
		TS:          chat.TS(m.Timestamp),
		User:        m.User,
		Username:    username,
		Text:        text,
		ThreadTS:    chat.TS(m.ThreadTimestamp),
		Broadcast:   m.SubType == "thread_broadcast",
		Replies:     m.ReplyCount,
		Files:       append(files(m.Files), linkedImages(m.Blocks, m.Attachments)...),
		Attachments: append(calls(m.Blocks), attachments(m.Attachments)...),
		Tables:      tables(m.Blocks),
		Reactions:   reactions(m.Reactions),
		ReplyUsers:  m.ReplyUsers,
		Bot:         m.SubType == "bot_message" || m.User == "",
		Huddle:      huddleOf(m.SubType),
	}
}

func huddleOf(subtype string) chat.Huddle {
	if subtype == "huddle_thread" {
		return chat.HuddleUnknown
	}
	return chat.NotHuddle
}

func withRoot(m chat.Message, root *slack.Msg) chat.Message {
	if root != nil {
		m.Root = root.Text
	}
	return m
}

func calls(blocks slack.Blocks) []chat.Attachment {
	var out []chat.Attachment
	for _, b := range blocks.BlockSet {
		c, ok := b.(*slack.CallBlock)
		if !ok || c.Call == nil || c.Call.V1 == nil {
			continue
		}
		v := c.Call.V1
		a := chat.Attachment{Title: cmp.Or(v.Name, "Call")}
		switch {
		case v.HasEnded:
			a.Text = "ended"
		case v.JoinURL != "":
			a.Title = "<" + v.JoinURL + "|" + a.Title + ">"
		}
		if v.DisplayID != "" && !v.HasEnded {
			a.Text = "Meeting ID: " + v.DisplayID
		}
		out = append(out, a)
	}
	return out
}

func tables(blocks slack.Blocks) []chat.Table {
	var out []chat.Table
	for _, b := range blocks.BlockSet {
		tb, ok := b.(*slack.TableBlock)
		if !ok || len(tb.Rows) == 0 {
			continue
		}
		t := chat.Table{Rows: make([][]string, len(tb.Rows))}
		for i, row := range tb.Rows {
			t.Rows[i] = make([]string, len(row))
			for j, c := range row {
				t.Rows[i][j] = cell(c)
			}
		}
		for _, s := range tb.ColumnSettings {
			t.Align = append(t.Align, string(s.Align))
		}
		out = append(out, t)
	}
	return out
}

var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func cell(c slack.TableCell) string {
	switch c := c.(type) {
	case *slack.TableRawTextCell:
		return mrkdwnEscaper.Replace(c.Text)
	case *slack.TableRawNumberCell:
		return mrkdwnEscaper.Replace(cmp.Or(c.Text, strconv.FormatFloat(c.Value, 'f', -1, 64)))
	case *slack.TableRichTextCell:
		var b strings.Builder
		for i, e := range c.Elements {
			if i > 0 {
				b.WriteByte(' ')
			}
			richText(&b, e)
		}
		return b.String()
	}
	return ""
}

func richText(b *strings.Builder, e slack.RichTextElement) {
	var elems []slack.RichTextSectionElement
	switch e := e.(type) {
	case *slack.RichTextSection:
		elems = e.Elements
	case *slack.RichTextQuote:
		elems = e.Elements
	case *slack.RichTextPreformatted:
		elems = e.Elements
	case *slack.RichTextList:
		for i, item := range e.Elements {
			if i > 0 {
				b.WriteString(", ")
			}
			richText(b, item)
		}
		return
	}
	for _, el := range elems {
		switch el := el.(type) {
		case *slack.RichTextSectionTextElement:
			b.WriteString(mrkdwnEscaper.Replace(el.Text))
		case *slack.RichTextSectionUserElement:
			b.WriteString("<@" + el.UserID + ">")
		case *slack.RichTextSectionChannelElement:
			b.WriteString("<#" + el.ChannelID + ">")
		case *slack.RichTextSectionLinkElement:
			if el.Text == "" {
				b.WriteString("<" + el.URL + ">")
			} else {
				b.WriteString("<" + el.URL + "|" + mrkdwnEscaper.Replace(el.Text) + ">")
			}
		case *slack.RichTextSectionEmojiElement:
			b.WriteString(":" + el.Name + ":")
		}
	}
}

var attachmentColors = map[string]string{"good": "#2eb67d", "warning": "#ecb22e", "danger": "#e01e5a"}

func (b *Backend) botName(ctx context.Context, id string) string {
	b.mu.Lock()
	name, ok := b.bots[id]
	b.mu.Unlock()
	if ok {
		return name
	}
	bot, err := b.api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: id})
	if err != nil {
		log.Printf("bots.info %s: %v", id, err) // cache the empty name so we don't ask again for every message
	} else {
		name = bot.Name
	}
	b.mu.Lock()
	b.bots[id] = name
	b.mu.Unlock()
	return name
}

func linkedImages(blocks slack.Blocks, atts []slack.Attachment) []chat.File {
	var out []chat.File
	add := func(u, name string, w, h int) {
		if u == "" {
			return
		}
		if w <= 0 || h <= 0 {
			w, h = 320, 240 // image blocks have no size, so the image is fit inside this box
		}
		sum := sha1.Sum([]byte(u))
		f := chat.File{ID: "link-" + hex.EncodeToString(sum[:8]), Name: cmp.Or(name, "image"), URL: u, Thumb: u, ThumbW: w, ThumbH: h, Mime: "image/jpeg"}
		if p, err := url.Parse(u); err == nil {
			f.Mime = cmp.Or(mime.TypeByExtension(path.Ext(p.Path)), f.Mime)
		}
		if f.Animated() {
			f.Anim = u
		}
		out = append(out, f)
	}
	for _, b := range blocks.BlockSet {
		if img, ok := b.(*slack.ImageBlock); ok {
			name := img.AltText
			if img.Title != nil {
				name = cmp.Or(img.Title.Text, name)
			}
			add(img.ImageURL, name, 0, 0)
		}
	}
	for _, a := range atts {
		add(a.ImageURL, a.Title, a.ImageWidth, a.ImageHeight)
	}
	return out
}

func attachments(in []slack.Attachment) []chat.Attachment {
	var out []chat.Attachment
	for _, a := range in {
		c := chat.Attachment{Pretext: a.Pretext, Title: a.Title, Text: a.Text}
		if a.TitleLink != "" && c.Title != "" {
			c.Title = "<" + a.TitleLink + "|" + c.Title + ">"
		}
		if c == (chat.Attachment{}) && a.ImageURL == "" {
			c.Text = a.Fallback
		}
		if c == (chat.Attachment{}) {
			continue
		}
		c.Color = attachmentColors[a.Color]
		if c.Color == "" && a.Color != "" {
			c.Color = "#" + strings.TrimPrefix(a.Color, "#")
		}
		out = append(out, c)
	}
	return out
}

func reactions(in []slack.ItemReaction) []chat.Reaction {
	if len(in) == 0 {
		return nil
	}
	out := make([]chat.Reaction, len(in))
	for i, r := range in {
		out[i] = chat.Reaction{Name: r.Name, Users: r.Users}
	}
	return out
}

func (b *Backend) React(ctx context.Context, channel string, ts chat.TS, name string) error {
	return b.api.AddReactionContext(ctx, name, slack.NewRefToMessage(channel, string(ts)))
}

func files(in []slack.File) []chat.File {
	var out []chat.File
	for _, f := range in {
		c := chat.File{ID: f.ID, Name: f.Name, Mime: f.Mimetype, Size: f.Size, URL: f.URLPrivate, Type: f.Filetype, OrigW: f.OriginalW, OrigH: f.OriginalH}
		for _, t := range []struct {
			url  string
			w, h int
		}{{f.Thumb720, f.Thumb720W, f.Thumb720H}, {f.Thumb480, f.Thumb480W, f.Thumb480H}, {f.Thumb360, f.Thumb360W, f.Thumb360H}} {
			if t.url != "" {
				c.Thumb, c.ThumbW, c.ThumbH = t.url, t.w, t.h
				break
			}
		}
		c.Anim = cmp.Or(f.Thumb480Gif, f.Thumb360Gif) // the thumbs above are stills, even for a GIF
		if f.ThumbVideo != "" {
			c.Thumb, c.ThumbW, c.ThumbH = f.ThumbVideo, f.ThumbVideoW, f.ThumbVideoH
		}
		out = append(out, c)
	}
	return out
}

func (b *Backend) Edit(ctx context.Context, channel string, ts chat.TS, text string) error {
	_, _, _, err := b.api.UpdateMessageContext(ctx, channel, string(ts), slack.MsgOptionText(text, false))
	return err
}

func (b *Backend) SetTopic(ctx context.Context, channel, topic string) error {
	_, err := b.api.SetTopicOfConversationContext(ctx, channel, topic)
	return err
}

func (b *Backend) SetAway(ctx context.Context, away bool) error {
	presence := "auto"
	if away {
		presence = "away"
	}
	return b.api.SetUserPresenceContext(ctx, presence)
}

func (b *Backend) SetStatus(ctx context.Context, text string) error {
	err := b.api.SetUserCustomStatusContext(ctx, text, "", 0)
	if err != nil && strings.Contains(err.Error(), "missing_scope") {
		return errors.New("Slack refused: the user token needs the users.profile:write scope, add it to your Slack app and reinstall it")
	}
	return err
}

func (b *Backend) Presence(ctx context.Context, user string) (bool, error) {
	var p *slack.UserPresence
	err := retry(ctx, func() (err error) {
		p, err = b.api.GetUserPresenceContext(ctx, user)
		return err
	})
	if err != nil {
		return false, err
	}
	return p.Presence == "away", nil
}

func (b *Backend) Mark(ctx context.Context, channel string, ts chat.TS) error {
	return retry(ctx, func() error { return b.api.MarkConversationContext(ctx, channel, string(ts)) })
}

// subscriptions.thread.mark is undocumented, but slack accepts it from a user token.
func (b *Backend) MarkThread(ctx context.Context, channel string, thread, ts chat.TS) error {
	form := url.Values{"channel": {channel}, "thread_ts": {string(thread)}, "ts": {string(ts)}, "read": {"1"}}
	var r slack.SlackResponse
	return b.call(ctx, "subscriptions.thread.mark", form, &r)
}

func (b *Backend) call(ctx context.Context, method string, form url.Values, out interface{ Err() error }) error {
	return retry(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.apiURL+method, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+b.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			return &slack.RateLimitedError{RetryAfter: time.Duration(after) * time.Second}
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("%s: %s: %w", method, resp.Status, err)
		}
		return out.Err()
	})
}

func (b *Backend) FileInfo(ctx context.Context, id string) (chat.File, error) {
	var f *slack.File
	err := retry(ctx, func() (err error) {
		f, _, _, err = b.api.GetFileInfoContext(ctx, id, 0, 0)
		return err
	})
	if err != nil {
		return chat.File{}, fmt.Errorf("files.info: %w", err)
	}
	return files([]slack.File{*f})[0], nil
}

func (b *Backend) Download(ctx context.Context, url string, w io.Writer) error {
	if !slackHosted(url) {
		return fetch(ctx, url, w) // the token must never go to another host
	}
	err := b.api.GetFileContext(ctx, url, w)
	// Without files:read, slack redirects to its sign-in page.
	if err != nil && strings.Contains(err.Error(), "sign-in page") {
		return errors.New("the token can't read files: add the files:read scope and reinstall the Slack app")
	}
	return err
}

func (b *Backend) FileHeaders(url string) map[string]string {
	if !slackHosted(url) {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + b.token}
}

func slackHosted(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && (u.Host == "slack.com" || strings.HasSuffix(u.Host, ".slack.com"))
}

const maxFetch = 32 << 20

func fetch(ctx context.Context, url string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", req.URL.Host, res.Status)
	}
	_, err = io.Copy(w, io.LimitReader(res.Body, maxFetch))
	return err
}

func (b *Backend) Replies(ctx context.Context, channel string, thread chat.TS) ([]chat.Message, error) {
	params := &slack.GetConversationRepliesParameters{ChannelID: channel, Timestamp: string(thread), Limit: 200}
	var out []chat.Message
	for {
		page, more, cursor, err := b.api.GetConversationRepliesContext(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("conversations.replies: %w", err)
		}
		for _, m := range page {
			out = append(out, withRoot(b.message(ctx, m.Msg), m.Root))
		}
		if !more || cursor == "" {
			return out, nil
		}
		params.Cursor = cursor
	}
}

func (b *Backend) Send(ctx context.Context, channel string, thread chat.TS, text string) (chat.TS, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if thread != "" {
		opts = append(opts, slack.MsgOptionTS(string(thread)))
	}
	_, ts, err := b.api.PostMessageContext(ctx, channel, opts...)
	return chat.TS(ts), err
}

func (b *Backend) Listen(ctx context.Context, emit func(chat.Event)) error {
	client := socketmode.New(b.api)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-client.Events:
				b.handle(client, ev, emit)
			}
		}
	}()
	return client.RunContext(ctx)
}

func (b *Backend) handle(client *socketmode.Client, ev socketmode.Event, emit func(chat.Event)) {
	if b.Debug {
		log.Printf("socket mode: %s", describe(ev))
	}
	switch ev.Type {
	case socketmode.EventTypeConnecting:
		emit(chat.Link{State: chat.Connecting})
	case socketmode.EventTypeConnected:
		log.Printf("socket mode: connected")
		emit(chat.Link{State: chat.Connected})
	case socketmode.EventTypeConnectionError, socketmode.EventTypeInvalidAuth:
		log.Printf("socket mode: %s: %v", ev.Type, ev.Data)
		emit(chat.Link{State: chat.Offline, Err: fmt.Errorf("socket mode: %s", ev.Type)})
	case socketmode.EventTypeEventsAPI:
		if ev.Request != nil {
			client.Ack(*ev.Request)
		}
		api, ok := ev.Data.(slackevents.EventsAPIEvent)
		if !ok {
			return
		}
		switch r := api.InnerEvent.Data.(type) {
		case *slackevents.ReactionAddedEvent:
			emit(chat.Reacted{Channel: r.Item.Channel, TS: chat.TS(r.Item.Timestamp), Name: r.Reaction, User: r.User})
		case *slackevents.ReactionRemovedEvent:
			emit(chat.Reacted{Channel: r.Item.Channel, TS: chat.TS(r.Item.Timestamp), Name: r.Reaction, User: r.User, Removed: true})
		case *slackevents.UserChangeEvent:
			if !r.User.Deleted {
				emit(chat.UserChanged{User: user(slackUser(r.User))})
			}
		}
		if m, ok := api.InnerEvent.Data.(*slackevents.MessageEvent); ok {
			var payload json.RawMessage
			if ev.Request != nil {
				payload = ev.Request.Payload
			}
			if e := b.messageEvent(m, payload); e != nil {
				emit(e)
			}
			// the event carries no topic, so the channel is fetched again
			if m.SubType == "channel_topic" || m.SubType == "group_topic" {
				go b.refresh(m.Channel, emit)
			}
		}
	}
}

func describe(ev socketmode.Event) string {
	api, ok := ev.Data.(slackevents.EventsAPIEvent)
	if !ok {
		return string(ev.Type)
	}
	s := fmt.Sprintf("%s %s", ev.Type, api.InnerEvent.Type)
	if m, ok := api.InnerEvent.Data.(*slackevents.MessageEvent); ok {
		s += fmt.Sprintf(" channel=%s subtype=%q user=%s ts=%s", m.Channel, m.SubType, m.User, m.TimeStamp)
	}
	if ev.Request != nil && ev.Request.RetryAttempt > 0 {
		s += fmt.Sprintf(" retry=%d (%s)", ev.Request.RetryAttempt, ev.Request.RetryReason)
	}
	return s
}

func (b *Backend) refresh(channel string, emit func(chat.Event)) {
	c, err := b.Info(context.Background(), channel)
	if err != nil {
		log.Printf("refresh %s: %v", channel, err)
		return
	}
	emit(chat.ChannelChanged{Channel: c})
}

func (b *Backend) messageEvent(m *slackevents.MessageEvent, payload json.RawMessage) chat.Event {
	switch m.SubType {
	case "message_changed":
		if m.Message == nil {
			return nil
		}
		msg := b.message(context.Background(), *m.Message)
		if msg.Huddle != chat.NotHuddle {
			msg.Huddle = huddleState(editedRoom(payload))
		}
		return chat.Edited{Channel: m.Channel, Msg: msg}
	case "message_deleted":
		return chat.Deleted{Channel: m.Channel, TS: chat.TS(m.DeletedTimeStamp)}
	case "", "bot_message", "thread_broadcast", "me_message", "file_share",
		"channel_topic", "group_topic", "channel_join", "group_join", "channel_leave", "group_leave", "huddle_thread":
		if m.Message == nil {
			return nil
		}
		// slackevents copies the whole event into Message, even for a plain post.
		msg := withRoot(b.message(context.Background(), *m.Message), m.Root)
		if msg.Huddle != chat.NotHuddle {
			msg.Huddle = huddleState(m.Room)
		}
		return chat.Posted{Channel: m.Channel, Msg: msg}
	}
	return nil
}

func editedRoom(payload json.RawMessage) *slack.HuddleRoom {
	var p struct {
		Event struct {
			Message struct {
				Room *slack.HuddleRoom `json:"room"`
			} `json:"message"`
		} `json:"event"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return nil
	}
	return p.Event.Message.Room
}
