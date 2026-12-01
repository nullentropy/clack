package chat

import (
	"slices"
	"testing"
)

func TestShortcodesBecomeEmoji(t *testing.T) {
	cases := map[string]string{
		":tada: done":                     "🎉 done",
		":thumbsup::skin-tone-3: ok":      "👍🏼 ok",
		":man-raising-hand::skin-tone-2:": "🙋🏻‍♂️",
		":partyparrot: stays":             ":partyparrot: stays",
		"a:b:c 10:30:00":                  "a:b:c 10:30:00",
		":heart::heart:":                  "❤️❤️",
		":tada::skin-tone-3:":             "🎉",
	}
	for in, want := range cases {
		if got := Emojify(in); got != want {
			t.Errorf("Emojify(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReactionNamesBecomeEmoji(t *testing.T) {
	for name, want := range map[string]string{"+1": "👍", "wave::skin-tone-5": "👋🏾", "partyparrot": ""} {
		if got, _ := EmojiName(name); got != want {
			t.Errorf("EmojiName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCodeKeepsShortcodes(t *testing.T) {
	none := func(string) string { return "" }
	got := Format("`:tada:` :tada: *:fire:*\n```:tada:```", none, none)
	want := []Run{{Text: ":tada:", Code: true}, {Text: " 🎉 "}, {Text: "🔥", Bold: true}, {Text: ":tada:", Pre: true}}
	if !slices.Equal(got, want) {
		t.Errorf("Format = %+v, want %+v", got, want)
	}
	if got := Plain("<@U1> :wave:", func(string) string { return "ana" }, none); got != "@ana 👋" {
		t.Errorf("Plain = %q", got)
	}
}
