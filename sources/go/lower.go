package main

import (
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// Use Unicode full lowercase mappings and contextual rules, including Greek
// final sigma and multi-rune mappings. Instantiate a caser for each batch;
// a Caser is stateful and must not be shared across concurrent calls.
func lowerBatch(text string) (string, error) {
	return cases.Lower(language.Und).String(text), nil
}

// JsonStream serializes non-ASCII characters as UTF-16 escapes before PHP
// lowercases the PQ JSON. Escaping first preserves their case, even in keys.
func lowerPQBatch(text string) (string, error) {
	var b strings.Builder
	writeEscape := func(unit rune) {
		const hex = "0123456789abcdef"
		b.WriteString(`\u`)
		b.WriteByte(hex[unit>>12])
		b.WriteByte(hex[unit>>8&15])
		b.WriteByte(hex[unit>>4&15])
		b.WriteByte(hex[unit&15])
	}
	start := 0
	for i, r := range text {
		if r < utf8.RuneSelf {
			continue
		}
		if start == 0 {
			b.Grow(len(text))
		}
		b.WriteString(text[start:i])
		if r > 0xffff {
			high, low := utf16.EncodeRune(r)
			writeEscape(high)
			writeEscape(low)
		} else {
			writeEscape(r)
		}
		start = i + utf8.RuneLen(r)
	}
	if start == 0 {
		return lowerBatch(text)
	}
	b.WriteString(text[start:])
	return lowerBatch(b.String())
}
