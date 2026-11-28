package config

import (
	"strings"
	"unicode"
)

// MaskKey shows only a known public prefix and at most four secret runes.
// Short keys and keys containing whitespace or control characters disclose nothing.
func MaskKey(key string) string {
	if len([]rune(key)) <= 16 || strings.ContainsFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == unicode.ReplacementChar
	}) {
		return "••••"
	}
	prefix := ""
	for _, known := range []string{"sk-or-v1-", "sk-ant-", "sk-"} {
		if strings.HasPrefix(key, known) {
			prefix = known
			break
		}
	}
	runes := []rune(key)
	return prefix + "…" + string(runes[len(runes)-4:])
}
