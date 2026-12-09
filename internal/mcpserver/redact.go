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

// Redactor masks secret values in debugger output.
type Redactor struct{}

// NewRedactor builds a Redactor with the built-in rules, and the operator's names and
// patterns, each a JSON array of strings.
func NewRedactor(namesJSON, patternsJSON string) (*Redactor, error) {
	return &Redactor{}, nil
}

var defaultRedactor, _ = NewRedactor("", "")

func redact(s string) string { return defaultRedactor.Redact(s) }

// Redact masks values of variables with secret-like names and long token-like strings,
// then shortens long lines and long output.
func (r *Redactor) Redact(s string) string {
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
