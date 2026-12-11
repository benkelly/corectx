package mcpserver

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const notShown = "<value not shown>"

var (
	// Values that strict mode keeps as they are: they hold no text of the program.
	keepValue = regexp.MustCompile(`^(?:` +
		`-?\d+(?:\.\d+)?(?:[eE][-+]?\d+)?` + // a number
		`|true|false|nil|NULL` +
		`|0x[0-9a-f]+(?: <[^<>\s]+>)?` + // a pointer, and the symbol that gdb names
		`|\(\*?[\w.\[\]*/]+\)\(0x[0-9a-f]+\)` + // dlv: (*main.Conn)(0x...)
		`|\*[\w.\[\]*/]+ nil` + // dlv: *int nil
		`|<optimized out>|<unavailable>` +
		`)$`)
	pointerThen = regexp.MustCompile(`^(0x[0-9a-f]+) (.+)$`)
	typedStruct = regexp.MustCompile(`(?s)^((?:[\w.*/\[\]]+ )?)\{(.*)\}$`)
	sliceStrict = regexp.MustCompile(`(?s)^\[\]([^\s,]*) len: (\d+), cap: \d+, (?:\[.*\]|nil)$`)
	mapStrict   = regexp.MustCompile(`(?s)^map\[[^\s]*\]\S* \[(.*)\]$`)
	repeats     = regexp.MustCompile(`^ <repeats (\d+) times>`)
	// gdb cuts a string as "...", dlv as "...+N more". An empty count is the gdb form.
	cutMore   = regexp.MustCompile(`^\.\.\.(?:\+(\d+) more)?$`)
	sliceSize = regexp.MustCompile(`^\[\][^\s,]* <array, \d+ items>$`)
	// Lines with no value that gdb and dlv print.
	noValue = map[string]bool{"No arguments.": true, "No locals.": true, "No symbol table info available.": true,
		"(no locals)": true, "(no args)": true}
)

// Strict keeps only single numbers, booleans, pointers, nil, names, and types. It replaces
// a string with "<string, N bytes>", an array or a slice with "<array, N items>", a map
// with "<map, N items>", and anything else, also a line that it does not understand,
// with "<value not shown>". It fails closed: a new form of output shows no value.
func (r *Redactor) Strict(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i := 0; i < len(s); {
		end := strings.IndexByte(s[i:], '\n')
		line := s[i:]
		if end >= 0 {
			line = s[i : i+end]
		}
		switch t := strings.TrimSpace(line); {
		case t == "" || noValue[t]:
			b.WriteString(t)
		default:
			name := identifier.FindString(t)
			off := i + strings.Index(line, t)
			if name != "" && strings.HasPrefix(s[off+len(name):], " = ") {
				vs := off + len(name) + 3
				ve := lineValueEnd(s, vs)
				b.WriteString(name + " = " + r.strictPair(name, s[vs:ve]))
				end = ve - i
				if ve < len(s) && s[ve] != '\n' {
					end = strings.IndexByte(s[ve:], '\n') // the rest of the line, if any, is dropped
					if end >= 0 {
						end += ve - i
					}
				}
			} else if m := typedStruct.FindString(s[off:valueEnd(s, off)]); m != "" {
				// dlv print: a value with no name, such as "main.Conn {" over several lines
				ve := valueEnd(s, off)
				b.WriteString(r.strictValue(s[off:ve]))
				end = ve - i
			} else {
				b.WriteString(notShown)
			}
		}
		if end < 0 {
			break
		}
		b.WriteByte('\n')
		i += end + 1
	}
	return limit(strings.TrimSpace(b.String()))
}

// strictPair returns what strict mode shows of the value of one name. Under a secret
// name, it shows no number or pointer, and of a string only its size, so strict mode
// never shows a value that normal mode hides.
func (r *Redactor) strictPair(name, v string) string {
	out := r.strictValue(v)
	if !r.names.MatchString(name) {
		return out
	}
	if m := pointerThen.FindStringSubmatch(out); m != nil && strings.HasPrefix(m[2], "<string,") {
		return m[2] // the size of the string, without its address
	}
	if strings.HasPrefix(out, "<") || sliceSize.MatchString(out) {
		return out // a size or a marker
	}
	return redacted
}

// strictValue returns what strict mode shows of one value.
func (r *Redactor) strictValue(v string) string {
	v = strings.TrimSpace(v)
	switch {
	case keepValue.MatchString(v):
		if cardNumber.MatchString(v) && luhn(v) {
			return redacted // a kept number that looks like a card number
		}
		return v
	case strings.HasPrefix(v, `"`) || strings.HasPrefix(v, `'`):
		if n, more, ok := stringBytes(v); ok {
			if more {
				return fmt.Sprintf("<string, more than %d bytes>", n)
			}
			return fmt.Sprintf("<string, %d bytes>", n)
		}
	}
	if m := pointerThen.FindStringSubmatch(v); m != nil {
		return m[1] + " " + r.strictValue(m[2])
	}
	if m := sliceStrict.FindStringSubmatch(v); m != nil {
		return "[]" + m[1] + " <array, " + m[2] + " items>"
	}
	if m := mapStrict.FindStringSubmatch(v); m != nil {
		return fmt.Sprintf("<map, %d items>", len(elements(m[1])))
	}
	if m := typedStruct.FindStringSubmatch(v); m != nil {
		els := elements(m[2])
		if len(els) == 0 {
			return v
		}
		var fields []string
		for _, e := range els {
			name := identifier.FindString(e)
			sep := 0
			if name != "" {
				sep = pairSep(e, len(name))
			}
			if sep == 0 {
				if len(fields) > 0 {
					return notShown // fields and items mixed
				}
				continue
			}
			fields = append(fields, e[:len(name)+sep]+r.strictPair(name, e[len(name)+sep:]))
		}
		if len(fields) == 0 {
			return fmt.Sprintf("<array, %d items>", len(els))
		}
		if len(fields) != len(els) {
			return notShown
		}
		return m[1] + "{" + strings.Join(fields, ", ") + "}"
	}
	return notShown
}

// elements splits the inside of a struct, an array, or a map at the commas of its own
// depth, outside strings. Empty elements, such as after the last comma of dlv, go.
func elements(s string) []string {
	var out []string
	for len(strings.TrimSpace(s)) > 0 {
		e := elementEnd(s)
		if t := strings.TrimSpace(s[:e]); t != "" {
			out = append(out, t)
		}
		if e >= len(s) {
			break
		}
		s = s[e+1:]
	}
	return out
}

// stringBytes counts the bytes of a gdb or dlv string: literals joined by ", ", and
// "'c' <repeats N times>". more is true for a gdb cut ("abc"...): n is the visible
// length. A dlv cut ("abc"...+N more) adds N. It returns false for any other form.
func stringBytes(v string) (n int, more, ok bool) {
	for {
		if v == "" || (v[0] != '"' && v[0] != '\'') {
			return 0, false, false
		}
		end := literalEnd(v, 0)
		if end < 2 || v[end-1] != v[0] {
			return 0, false, false
		}
		k := unescapedLen(v[1 : end-1])
		v = v[end:]
		if m := repeats.FindStringSubmatch(v); m != nil {
			times, _ := strconv.Atoi(m[1])
			k *= times
			v = v[len(m[0]):]
		}
		n += k
		if v == "" {
			return n, false, true
		}
		if strings.HasPrefix(v, ", ") {
			v = v[2:]
			continue
		}
		m := cutMore.FindStringSubmatch(v)
		if m == nil {
			return 0, false, false
		}
		if m[1] == "" {
			return n, true, true
		}
		extra, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, false, false
		}
		return n + extra, false, true
	}
}

// unescapedLen counts the bytes of a literal body: an escape such as \n or \000 is one.
func unescapedLen(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			for k := 0; k < 2 && i+1 < len(s) && s[i] >= '0' && s[i] <= '7' && s[i+1] >= '0' && s[i+1] <= '7'; k++ {
				i++ // an octal escape has up to three digits
			}
		}
		n++
	}
	return n
}

// elementEnd returns the end of the first element of s. After a name, it skips a dlv
// slice head, whose commas belong to the value.
func elementEnd(s string) int {
	t := strings.TrimLeft(s, " \t\n")
	lead := len(s) - len(t)
	if name := identifier.FindString(t); name != "" {
		if k := pairSep(t, len(name)); k > 0 {
			return valueEnd(s, lead+len(name)+k)
		}
	}
	if strings.HasPrefix(t, `"`) { // a map key
		if end := literalEnd(t, 0); pairSep(t, end) > 0 {
			return valueEnd(s, lead+end+pairSep(t, end))
		}
	}
	return valueEnd(s, 0)
}

// lineValueEnd returns the end of a value at the top level: a comma does not end it, so
// a gdb char array such as "abc", '\000' <repeats 29 times> stays whole.
func lineValueEnd(s string, i int) int {
	for {
		e := valueEnd(s, i)
		if e >= len(s) || s[e] != ',' {
			return e
		}
		i = e + 1
	}
}
