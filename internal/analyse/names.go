package analyse

import "io"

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

// ArgNames splits argv. The stub returns nothing, so the tests fail until the rules exist.
func ArgNames(argv []string) (names []string, positional, other int) { return nil, 0, 0 }

// EnvNames splits environ entries. The stub returns nothing.
func EnvNames(entries []string) (names []string, other int) { return nil, 0 }

// ReadProcText reads one NUL-separated proc file, at most limit bytes. cut is true when
// the file is longer. The stub returns nothing.
func ReadProcText(r io.Reader, limit int) ([]byte, bool, error) { return nil, false, nil }

// ParseNames builds ProcNames from the two files. The stub returns nothing.
func ParseNames(cmdline, environ []byte, cmdCut, envCut bool) ProcNames { return ProcNames{} }
