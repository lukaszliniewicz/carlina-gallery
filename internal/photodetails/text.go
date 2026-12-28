package photodetails

import (
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// decode reads text whose encoding the file does not name. Text that is not
// UTF-8 is from an older program. Nearly all of those wrote the character set of
// Windows for Western Europe, which also holds that of older cameras.
func decode(text []byte) string {
	if utf8.Valid(text) {
		return string(text)
	}
	decoded, err := charmap.Windows1252.NewDecoder().Bytes(text)
	if err != nil {
		return ""
	}
	return string(decoded)
}

// decodeUTF16 reads the fields that Windows adds to EXIF.
func decodeUTF16(text []byte) string {
	units := make([]uint16, len(text)/2)
	for index := range units {
		units[index] = uint16(text[2*index]) | uint16(text[2*index+1])<<8
	}
	return string(utf16.Decode(units))
}

// clean makes text fit for a page and for a search: one way to write each
// letter, no control characters, and no more than limit characters.
func clean(text string, limit int) string {
	// A letter with its accents takes up to 18 bytes before it is composed.
	if len(text) > 18*limit {
		text = text[:18*limit]
	}
	text = strings.Map(func(character rune) rune {
		switch {
		case character == '\n' || character == '\t':
			return character
		case character == utf8.RuneError || unicode.IsControl(character) || unicode.Is(unicode.Bidi_Control, character):
			return -1
		}
		return character
	}, strings.ReplaceAll(text, "\r\n", "\n"))
	text = strings.TrimSpace(norm.NFC.String(text))
	if utf8.RuneCountInString(text) > limit {
		text = strings.TrimSpace(string([]rune(text)[:limit]))
	}
	return text
}
