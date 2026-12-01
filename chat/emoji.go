package chat

import "strings"

func EmojiName(name string) (string, bool) {
	base, tone, toned := strings.Cut(name, "::")
	glyph, ok := emojiNames[base]
	if !ok || !toned {
		return glyph, ok
	}
	if !emojiToned[base] || !strings.HasPrefix(tone, "skin-tone-") {
		return "", false
	}
	mod, ok := emojiNames[tone]
	if !ok {
		return "", false
	}
	// the modifier goes after the first code point in place of any U+FE0F there
	first := len(string([]rune(glyph)[0]))
	return glyph[:first] + mod + strings.TrimPrefix(glyph[first:], "️"), true
}

func Emojify(text string) string {
	if !strings.Contains(text, ":") {
		return text
	}
	var b strings.Builder
	for {
		open := strings.IndexByte(text, ':')
		if open < 0 {
			break
		}
		end := strings.IndexByte(text[open+1:], ':')
		if end < 0 {
			break
		}
		name := text[open+1 : open+1+end]
		rest := text[open+1+end+1:]
		_, known := emojiNames[name]
		if !known || open > 0 && isWordByte(text[open-1]) || rest != "" && isWordByte(rest[0]) {
			b.WriteString(text[:open+1])
			text = text[open+1:]
			continue
		}
		glyph := emojiNames[name]
		if t, ok := strings.CutPrefix(rest, ":skin-tone-"); ok && len(t) >= 2 && t[1] == ':' {
			if toned, ok := EmojiName(name + "::skin-tone-" + t[:1]); ok {
				glyph = toned
			}
			rest = t[2:] // slack drops a tone the emoji can't take
		}
		b.WriteString(text[:open] + glyph)
		text = rest
	}
	b.WriteString(text)
	return b.String()
}

func isWordByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}
