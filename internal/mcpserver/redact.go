package mcpserver

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxLineRunes = 200
	maxLines     = 100
	maxRules     = 100 // operator names or patterns
	maxRuleLen   = 500
	redacted     = "<redacted>"
)

var (
	secretWords = `pass|pwd|secret|token|key|auth|cookie|credential|session`

	// Shape rules. Each runs on the whole text, after the name rule.
	shapes = []struct {
		rule string
		re   *regexp.Regexp
		repl string
	}{
		// a password in a URL: keep the scheme, the user (also none), and the host. The
		// password runs to the last @ before the host, so it can hold an @.
		{"url", regexp.MustCompile(`(\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@"]*:)[^\s/"]+@`), "${1}" + redacted + "@"},
		{"header", regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|set-cookie|cookie|x-api-key)(\s*:\s*)[^"\n]*`), "${1}${2}" + redacted},
		{"bearer", regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=-]+`), "${1} " + redacted},
		{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`), redacted},
		{"aws", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), redacted},
		{"pem", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[^"]*`), redacted},
	}
	longToken  = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)
	cardNumber = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	// dlv prints a slice as "[]T len: 7, cap: 8, [...]", with commas before the data.
	sliceHead  = regexp.MustCompile(`^\[\][^\s,]* len: \d+, cap: \d+, `)
	identifier = regexp.MustCompile(`^[A-Za-z_][\w.\[\]*]*`)
)

// Redactor masks secret values in debugger output. Redaction by name and shape cannot
// be complete: a secret with no known name and no known shape passes.
type Redactor struct {
	names      *regexp.Regexp
	nameValue  *regexp.Regexp // NAME=value in a string: environ, argv, URL queries
	jsonValue  *regexp.Regexp // \"name\":\"value\" in a string: a JSON body
	jsonScalar *regexp.Regexp // \"name\": number, true, false, or null in a string
	jsonOpen   *regexp.Regexp // \"name\": { or [ in a string
	patterns   []*regexp.Regexp
}

// NewRedactor builds a Redactor with the built-in rules, and the operator's names and
// patterns, each a JSON array of strings (CORECTX_REDACT_NAMES, CORECTX_REDACT_PATTERNS).
// An empty value means none. Operator rules add to the built-in ones, and never remove
// one. Patterns use RE2, so no pattern can take exponential time.
func NewRedactor(namesJSON, patternsJSON string) (*Redactor, error) {
	names, err := ruleList("CORECTX_REDACT_NAMES", namesJSON)
	if err != nil {
		return nil, err
	}
	words := secretWords
	for _, n := range names {
		words += "|" + regexp.QuoteMeta(n)
	}
	name := `[\w.-]*(?:` + words + `)[\w.-]*`
	// \"...\" in a string. Like jsonEnd, it reads each gdb escape \x as one character. A JSON
	// escape is \\ and the next character, so \\\" is a quote and \\\\ is a backslash. A cut
	// value has no closing \", so it ends where the outer string or the text ends.
	quoted := `\\"(?:[^"\\]|\\[^"\\]|\\\\(?:[^"\\]|\\.))*(?:(?P<end>\\")|\\*)`
	scalar := `(?:true|false|null|-?\d+(?:\.\d+)?(?:[eE][-+]?\d+)?)`
	r := &Redactor{
		names:      regexp.MustCompile(`(?i)` + words),
		nameValue:  regexp.MustCompile(`(?i)\b(` + name + `)=('[^']*'|` + quoted + `|[^\s&"',;\\]+)`),
		jsonValue:  regexp.MustCompile(`(?i)(\\"` + name + `\\"\s*:\s*)` + quoted),
		jsonScalar: regexp.MustCompile(`(?i)(\\"` + name + `\\"\s*:\s*)` + scalar + `\b`),
		jsonOpen:   regexp.MustCompile(`(?i)(\\"` + name + `\\"\s*:\s*)[{\[]`),
	}
	patterns, err := ruleList("CORECTX_REDACT_PATTERNS", patternsJSON)
	if err != nil {
		return nil, err
	}
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("CORECTX_REDACT_PATTERNS: pattern %q: %w", p, err)
		}
		if re.MatchString("") {
			return nil, fmt.Errorf("CORECTX_REDACT_PATTERNS: pattern %q matches the empty text, so it would redact everywhere", p)
		}
		r.patterns = append(r.patterns, re)
	}
	return r, nil
}

func ruleList(env, s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(s), &list); err != nil {
		return nil, fmt.Errorf("%s: want a JSON array of strings: %w", env, err)
	}
	if len(list) > maxRules {
		return nil, fmt.Errorf("%s: %d entries, the limit is %d", env, len(list), maxRules)
	}
	for _, x := range list {
		if x == "" || len(x) > maxRuleLen {
			return nil, fmt.Errorf("%s: each entry needs 1 to %d characters", env, maxRuleLen)
		}
	}
	return list, nil
}

var defaultRedactor, _ = NewRedactor("", "")

func redact(s string) string { return defaultRedactor.Redact(s) }

// Redact masks secret values, then shortens long lines and long output.
func (r *Redactor) Redact(s string) string {
	out, _ := r.RedactCount(s)
	return out
}

// RedactCount redacts s, and counts the redactions of each rule. The counts hold no
// value, so they can go into a log event.
func (r *Redactor) RedactCount(s string) (string, map[string]int) { return r.redactCount(s, false) }

// redactCount redacts s. In strict mode, a long run is redacted also when it is a path.
func (r *Redactor) redactCount(s string, strict bool) (string, map[string]int) {
	counts := map[string]int{}
	add := func(rule string, n int) {
		if n > 0 {
			counts[rule] += n
		}
	}
	var n int
	s, n = r.byName(strings.TrimSpace(s))
	add("name", n)
	replace := func(rule string, re *regexp.Regexp, repl string) {
		add(rule, len(re.FindAllStringIndex(s, -1)))
		s = re.ReplaceAllString(s, repl)
	}
	s, n = r.jsonContainers(s)
	add("json", n)
	replace("json", r.jsonValue, `${1}\"`+redacted+`${end}`)
	replace("json", r.jsonScalar, `${1}`+redacted)
	replace("name-value", r.nameValue, "${1}="+redacted)
	for _, sh := range shapes {
		replace(sh.rule, sh.re, sh.repl)
	}
	s = longToken.ReplaceAllStringFunc(s, func(m string) string {
		if !strict && isPath(m) {
			return m
		}
		counts["long-token"]++
		return redacted
	})
	s = cardNumber.ReplaceAllStringFunc(s, func(m string) string {
		if luhn(m) {
			counts["card"]++
			return redacted
		}
		return m
	})
	for i, re := range r.patterns {
		replace("operator-"+strconv.Itoa(i+1), re, redacted)
	}
	return limit(s), counts
}

// isPath reports whether a long run starts with / and has no part of 32 characters or
// more between its slashes.
func isPath(m string) bool {
	if m[0] != '/' {
		return false
	}
	for _, p := range strings.Split(m[1:], "/") {
		if len(p) >= 32 {
			return false
		}
	}
	return true
}

// limit shortens long lines and long output.
func limit(s string) string {
	lines := strings.Split(s, "\n")
	extra := 0
	if len(lines) > maxLines {
		extra = len(lines) - maxLines
		lines = lines[:maxLines]
	}
	for i, l := range lines {
		if rs := []rune(l); len(rs) > maxLineRunes {
			lines[i] = string(rs[:maxLineRunes]) + "…"
		}
	}
	out := strings.Join(lines, "\n")
	if extra > 0 {
		out += "\n… " + strconv.Itoa(extra) + " more lines"
	}
	return out
}

// byName replaces the value of each pair whose name is secret: "name = value" (gdb),
// "Name: value" (dlv fields), and "\"key\": value" (dlv maps), also inside a struct. A
// value ends at a comma, a closing bracket, or a new line at its own depth, outside
// strings, so a struct value over several lines goes as a whole.
func (r *Redactor) byName(s string) (string, int) {
	var b strings.Builder
	n := 0
	start := true // at a place where a name can begin
	for i := 0; i < len(s); {
		c := s[i]
		if c == '"' || c == '\'' {
			end := literalEnd(s, i)
			lit := s[i:end]
			if c == '"' && start {
				if k := pairSep(s, end); k > 0 && r.names.MatchString(lit[1:len(lit)-1]) {
					b.WriteString(lit + s[end:end+k] + redacted)
					i = valueEnd(s, end+k)
					n++
					start = false
					continue
				}
			}
			b.WriteString(lit)
			i, start = end, false
			continue
		}
		if start {
			if m := identifier.FindString(s[i:]); m != "" {
				if k := pairSep(s, i+len(m)); k > 0 && r.names.MatchString(m) {
					b.WriteString(m + s[i+len(m):i+len(m)+k] + redacted)
					i = valueEnd(s, i+len(m)+k)
					n++
					start = false
					continue
				}
				b.WriteString(m)
				i += len(m)
				start = false
				continue
			}
		}
		b.WriteByte(c)
		start = strings.IndexByte(" \t\n{([,", c) >= 0
		i++
	}
	return b.String(), n
}

// pairSep returns the length of " = " or ": " at i, or 0.
func pairSep(s string, i int) int {
	for _, sep := range []string{" = ", ": "} {
		if strings.HasPrefix(s[i:], sep) {
			return len(sep)
		}
	}
	return 0
}

// literalEnd returns the end of the string or char literal that starts at i.
func literalEnd(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case q:
			return j + 1
		case '\n':
			if q == '\'' {
				return j // a lone quote in text, not a literal
			}
		}
	}
	return len(s)
}

// valueEnd returns where the value that starts at i ends.
func valueEnd(s string, i int) int {
	i += len(sliceHead.FindString(s[i:]))
	depth := 0
	for j := i; j < len(s); {
		switch c := s[j]; {
		case c == '"' || c == '\'':
			j = literalEnd(s, j)
			continue
		case c == '{' || c == '[' || c == '(':
			depth++
		case c == '}' || c == ']' || c == ')':
			if depth == 0 {
				return j
			}
			depth--
		case (c == ',' || c == '\n') && depth == 0:
			return j
		}
		j++
	}
	return len(s)
}

// jsonContainers replaces each JSON object or array under a secret name in a string.
func (r *Redactor) jsonContainers(s string) (string, int) {
	var b strings.Builder
	n, i := 0, 0
	for {
		m := r.jsonOpen.FindStringSubmatchIndex(s[i:])
		if m == nil {
			break
		}
		b.WriteString(s[i : i+m[3]])
		b.WriteString(redacted)
		i = jsonEnd(s, i+m[3])
		n++
	}
	b.WriteString(s[i:])
	return b.String(), n
}

// jsonEnd returns the end of the JSON object or array at i, in a string where a quote
// is \" and a backslash is \\. A cut value ends where the outer string or the text ends.
func jsonEnd(s string, i int) int {
	depth, inStr, esc := 0, false, false
	for j := i; j < len(s); j++ {
		c := s[j]
		if c == '"' {
			return j
		}
		if c == '\\' {
			if j++; j == len(s) {
				return j
			}
			c = s[j]
		}
		switch {
		case esc:
			esc = false
		case inStr:
			esc, inStr = c == '\\', c != '"'
		case c == '"':
			inStr = true
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			if depth--; depth == 0 {
				return j + 1
			}
		}
	}
	return len(s)
}

// luhn reports whether the digits of s pass the Luhn check of card numbers.
func luhn(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
