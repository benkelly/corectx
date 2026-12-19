package analyse

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// MaxProcText is the most bytes of cmdline or environ that a read keeps.
const MaxProcText = 256 << 10

// MaxNames is the most names of one kind that a result keeps.
const MaxNames = 256

// ProcNames is the names of environment variables and arguments. It never holds a value.
type ProcNames struct {
	Env        []string `json:"env"`
	Args       []string `json:"args"`
	EnvOther   int      `json:"env_other,omitempty"`
	ArgsOther  int      `json:"args_other,omitempty"`
	EnvMore    int      `json:"env_more,omitempty"`
	ArgsMore   int      `json:"args_more,omitempty"`
	Positional int      `json:"positional,omitempty"`
	Cut        string   `json:"cut,omitempty"`
}

var (
	namePat = regexp.MustCompile(`^-{0,2}[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
	longRun = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)
)

func keepName(s string) (string, bool) {
	if !namePat.MatchString(s) || longRun.MatchString(s) {
		return "", false
	}
	return CleanName(s), true
}

// ArgNames splits argv. It skips argv[0]. A token with two dashes keeps the part before
// "=". A token with one dash keeps the dash and its first letter only. A bare token, a
// lone "-", and each token after "--" is positional: counted, never kept.
func ArgNames(argv []string) (names []string, positional, other int) {
	if len(argv) == 0 {
		return nil, 0, 0
	}
	seen := map[string]bool{}
	end := false
	for _, t := range argv[1:] {
		if t == "--" && !end {
			end = true
			continue
		}
		if end || t == "-" || !strings.HasPrefix(t, "-") {
			positional++
			continue
		}
		name := t
		if strings.HasPrefix(t, "--") {
			name, _, _ = strings.Cut(t, "=")
		} else if r := []rune(t); len(r) >= 2 {
			name = string(r[:2])
		}
		kept, ok := keepName(name)
		if !ok {
			other++
			continue
		}
		if seen[kept] {
			continue
		}
		seen[kept] = true
		names = append(names, kept)
	}
	return names, positional, other
}

// EnvNames splits environ entries at the first "=". An entry with no "=" is other.
func EnvNames(entries []string) (names []string, other int) {
	seen := map[string]bool{}
	for _, e := range entries {
		name, _, ok := strings.Cut(e, "=")
		if !ok {
			other++
			continue
		}
		kept, ok := keepName(name)
		if !ok {
			other++
			continue
		}
		if seen[kept] {
			continue
		}
		seen[kept] = true
		names = append(names, kept)
	}
	return names, other
}

// SplitNUL splits a cmdline or environ blob on NUL, and drops empty parts.
func SplitNUL(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	var out []string
	for _, p := range bytes.Split(bytes.TrimRight(b, "\x00"), []byte{0}) {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}

// ReadProcText reads one NUL-separated proc file, at most limit bytes. cut is true when
// the file is longer. The last incomplete entry is dropped.
func ReadProcText(r io.Reader, limit int) ([]byte, bool, error) {
	if limit < 0 {
		limit = 0
	}
	b, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, false, err
	}
	if len(b) <= limit {
		return b, false, nil
	}
	b = b[:limit]
	if i := bytes.LastIndexByte(b, 0); i >= 0 {
		b = b[:i+1]
	} else {
		b = nil
	}
	return b, true, nil
}

func capNames(names []string) ([]string, int) {
	if names == nil {
		names = []string{}
	}
	if len(names) <= MaxNames {
		return names, 0
	}
	return names[:MaxNames], len(names) - MaxNames
}

// NamesFrom builds ProcNames from the files that were read. cmdOK false leaves Args
// nil. A cut file sets Cut.
func NamesFrom(cmd []byte, cmdOK, cmdCut bool, env []byte, envOK, envCut bool) *ProcNames {
	n := &ProcNames{}
	var cuts []string
	if cmdOK {
		args, pos, other := ArgNames(SplitNUL(cmd))
		args, more := capNames(args)
		n.Args, n.ArgsOther, n.ArgsMore, n.Positional = args, other, more, pos
		if cmdCut {
			cuts = append(cuts, "cmdline")
		}
	}
	if envOK {
		names, other := EnvNames(SplitNUL(env))
		names, more := capNames(names)
		n.Env, n.EnvOther, n.EnvMore = names, other, more
		if envCut {
			cuts = append(cuts, "environ")
		}
	}
	if len(cuts) > 0 {
		n.Cut = strings.Join(cuts, " and ") + fmt.Sprintf(" cut at %d KiB", MaxProcText>>10)
	}
	return n
}

// ParseNames builds ProcNames from the two files. A cut file sets Cut.
func ParseNames(cmdline, environ []byte, cmdCut, envCut bool) ProcNames {
	return *NamesFrom(cmdline, true, cmdCut, environ, true, envCut)
}

// CleanStoredNames drops each name that fails the name pattern. A dropped name counts
// as other. The dropped text is not logged.
func CleanStoredNames(n *ProcNames) {
	if n == nil {
		return
	}
	n.Env, n.EnvOther = dropBadNames(n.Env, n.EnvOther)
	n.Args, n.ArgsOther = dropBadNames(n.Args, n.ArgsOther)
}

func dropBadNames(names []string, other int) ([]string, int) {
	if names == nil {
		return nil, other
	}
	kept := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, s := range names {
		k, ok := keepName(s)
		if !ok {
			other++
			continue
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		kept = append(kept, k)
	}
	return kept, other
}
