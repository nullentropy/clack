package main

import (
	"net/url"

	"github.com/nullentropy/caution"
)

func huddleURL(team, channel string) string {
	return "https://app.slack.com/huddle/" + url.PathEscape(team) + "/" + url.PathEscape(channel)
}

func (w *window) openHuddle(channel string) {
	team := w.store.TeamID()
	if _, ok := w.store.Channel(channel); !ok || team == "" {
		w.notice("open a channel or DM first, then /huddle")
		return
	}
	if err := openURL(huddleURL(team, channel)); err != nil {
		w.notice("couldn't open the huddle: " + err.Error())
	}
}

func (w *window) huddleLine(channel string) *caution.RichTextNode {
	return w.richText([]caution.Span{
		{Text: "↗ ", Mono: true, Color: "$link", Action: "huddle:" + channel},
		{Text: "join the huddle in your browser", Mono: true, Color: "$link", Action: "huddle:" + channel},
	}, "$inkFaint")
}
