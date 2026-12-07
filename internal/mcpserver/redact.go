package mcpserver

import (
	"regexp"
	"strconv"
	"strings"
)

const (
	maxLineRunes = 200
	maxLines     = 100
)

var (
	assignment = regexp.MustCompile(`^(\s*)([\w.\[\]*]+) = `)
	secretName = regexp.MustCompile(`(?i)pass|secret|token|key|auth|cookie|credential|session`)
	longToken  = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)
)

// redact masks values of variables with secret-like names and long token-like strings,
// then shortens long lines and long output.
// NOTE: name and shape rules only. M4 replaces this with configurable redaction.
func redact(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	extra := 0
	if len(lines) > maxLines {
		extra = len(lines) - maxLines
		lines = lines[:maxLines]
	}
	for i, l := range lines {
		if m := assignment.FindStringSubmatch(l); m != nil && secretName.MatchString(m[2]) {
			l = m[0] + "<redacted>"
		}
		l = longToken.ReplaceAllString(l, "<redacted>")
		if r := []rune(l); len(r) > maxLineRunes {
			l = string(r[:maxLineRunes]) + "…"
		}
		lines[i] = l
	}
	out := strings.Join(lines, "\n")
	if extra > 0 {
		out += "\n… " + strconv.Itoa(extra) + " more lines"
	}
	return out
}
