package gateway

import "strings"

// text.go centralizes string truncation helpers used across the gateway.
//
// All helpers operate on runes so multi-byte UTF-8 sequences (Chinese
// characters, emoji) are never split mid-character.

const ellipsis = "…"

// truncateRunes shortens s to at most maxRunes runes, appending the supplied
// suffix when truncation occurs. If maxRunes <= len([]rune(suffix)) the suffix
// alone is returned (truncated to maxRunes); maxRunes <= 0 yields "".
func truncateRunes(s string, maxRunes int, suffix string) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	suffixRunes := []rune(suffix)
	if maxRunes <= len(suffixRunes) {
		return string(suffixRunes[:maxRunes])
	}
	return string(runes[:maxRunes-len(suffixRunes)]) + suffix
}

// truncate shortens s to fit within maxNotificationRunes. Adds an ASCII
// ellipsis ("...") to match historic IM-friendly output.
func truncate(s string) string {
	const ascii = "..."
	return truncateRunes(s, maxNotificationRunes, ascii)
}

var lineBreakReplacer = strings.NewReplacer("\r\n", `\n`, "\r", `\n`, "\n", `\n`)

// truncateLine collapses line breaks (\r\n, \r, \n) to "\n" literals and
// truncates the result to maxRunes runes. Used to render single-line previews
// of tool arguments and status fields.
func truncateLine(s string, maxRunes int) string {
	return truncateRunes(lineBreakReplacer.Replace(s), maxRunes, ellipsis)
}

// maxFeishuButtonLabelRunes bounds a Feishu card button label. Feishu defines
// no hard limit for button text, but longer labels are truncated by the
// client, so this is the gateway's readability budget: a question card hides
// long option labels behind numbered buttons instead of clipping them.
const maxFeishuButtonLabelRunes = 24

// truncateButtonLabel returns label trimmed and truncated to fit a Feishu card
// button (maxFeishuButtonLabelRunes runes max).
func truncateButtonLabel(label string) string {
	return truncateRunes(strings.TrimSpace(label), maxFeishuButtonLabelRunes, ellipsis)
}

// shortID renders an opaque identifier as <head>…<tail>, falling back to the
// raw value when it's already short enough.
func shortID(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= 12 {
		return s
	}
	return string(r[:8]) + ellipsis + string(r[len(r)-4:])
}

// truncateStderrTail returns at most max bytes from the end of s. Used to
// excerpt child-process stderr without unbounded memory growth. Operates on
// bytes (not runes) because the source is a raw byte buffer.
func truncateStderrTail(s string, max int) string {
	if max <= 0 {
		max = 2000
	}
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}
