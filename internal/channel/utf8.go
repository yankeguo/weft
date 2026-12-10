package channel

import (
	"strings"
	"unicode/utf8"
)

// TruncateUTF8Bytes truncates s to at most maxBytes UTF-8 bytes without splitting
// a multi-byte Unicode rune. Non-positive maxBytes returns s unchanged.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// SplitUTF8Chunks splits s into UTF-8-safe chunks of at most maxBytes bytes each,
// preferring newline boundaries in the second half of each chunk. If maxBytes is
// smaller than the leading rune's byte length, that rune is emitted intact so the
// loop always makes forward progress and never hangs.
func SplitUTF8Chunks(s string, maxBytes int) []string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var out []string
	for len(s) > 0 {
		if len(s) <= maxBytes {
			out = append(out, s)
			break
		}
		cut := maxBytes
		splitOnNewline := false
		if nl := strings.LastIndexByte(s[:cut], '\n'); nl > maxBytes/2 {
			cut = nl
			splitOnNewline = true
		} else {
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(s)
			if size <= 0 {
				size = 1
			}
			cut = size
		}
		out = append(out, s[:cut])
		if splitOnNewline && cut < len(s) && s[cut] == '\n' {
			s = s[cut+1:]
		} else {
			s = s[cut:]
		}
	}
	return out
}
