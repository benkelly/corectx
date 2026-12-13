package analyse

import (
	"encoding/binary"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/benkelly/corectx/internal/testbin"
)

var update = flag.Bool("update", false, "rewrite the golden card files")

func TestCards(t *testing.T) {
	tests := []struct {
		name  string
		crash Crash
		parse func(string) []Thread
	}{
		{"gdb-uaf", Crash{Runtime: "c", Process: "uaf", Signal: "SIGSEGV"}, parseGDB},
		// Single thread, and a source path with a space.
		{"gdb-single", Crash{Runtime: "c", Process: "one", Signal: "SIGSEGV"}, parseGDB},
		// gdb 16 with the container's libraries as sysroot, captured in the kind demo.
		{"gdb-uaf-k8s", Crash{Runtime: "c", Process: "uaf", Signal: "SIGSEGV",
			Time: time.Date(2026, 12, 7, 14, 27, 29, 0, time.UTC), Node: "corectx-control-plane",
			Pod: "demo/uaf-dcmtc (container uaf)", Image: "sha256:8a8b9b5e320e",
			Build: &Build{ID: "gnu:3c4f2a9e8b1d7c6a5f4e3d2c1b0a9f8e7d6c5b4a"}}, parseGDB},
		{"dlv-deadlock", Crash{Runtime: "go", Process: "deadlock", Signal: "SIGABRT",
			Build: &Build{ID: "go:Xk3f9aB2c7dE/0Jq4h5Lm8nP/zR6tY1uV3wX/kM9pQ2sT4vW", Module: "example.com/deadlock",
				Version: "v1.8.2", Revision: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"}}, parseDLV},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := os.ReadFile("testdata/" + tt.name + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			tt.crash.Threads = tt.parse(string(out))
			got := tt.crash.Card()
			golden := "testdata/" + tt.name + ".card.md"
			if *update {
				os.WriteFile(golden, []byte(got), 0o644)
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("card changed; run go test ./... -update if intended\ngot:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestParseGDBPointerAuth(t *testing.T) {
	th := parseGDB("Thread 1 (LWP 7):\n#3  0x0000aaaae1d70994 [PAC] in lock_waiter (arg=0x0) at uaf.c:17\n")
	if f := th[0].Frames[0]; f.Index != 3 || f.Func != "lock_waiter" || f.File != "uaf.c" || f.Line != 17 {
		t.Errorf("frame = %+v", f)
	}
}

func TestFrameVarsRejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		thread string
		frame  int
		what   string
	}{
		{"1\nshell id", 0, "locals"},
		{"1", -1, "locals"},
		{"1", 0, "registers"},
	} {
		if _, err := FrameVars(t.Context(), "core", "binary", "", tc.thread, tc.frame, tc.what); err == nil {
			t.Errorf("FrameVars(%q, %d, %q) returned no error", tc.thread, tc.frame, tc.what)
		}
	}
}

func TestParseNotes(t *testing.T) {
	note := func(typ uint32, desc []byte) []byte {
		b := binary.LittleEndian.AppendUint32(nil, 5)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(desc)))
		b = binary.LittleEndian.AppendUint32(b, typ)
		b = append(b, "CORE\x00\x00\x00\x00"...)
		return append(b, desc...)
	}
	prstatus := make([]byte, 16)
	binary.LittleEndian.PutUint16(prstatus[12:], 11)
	other := make([]byte, 16)
	binary.LittleEndian.PutUint16(other[12:], 6)
	prpsinfo := make([]byte, 136)
	copy(prpsinfo[40:], "uaf")

	b := append(note(ntPRSTATUS, prstatus), note(ntPRPSINFO, prpsinfo)...)
	b = append(b, note(ntPRSTATUS, other)...)
	sig, comm := parseNotes(b, binary.LittleEndian)
	if sig != 11 || comm != "uaf" {
		t.Errorf("got %d %q, want 11 \"uaf\"", sig, comm)
	}

	if sig, _ := parseNotes(b[:20], binary.LittleEndian); sig != 0 {
		t.Errorf("truncated note: got signal %d, want 0", sig)
	}
}

func TestFrameWithoutDebugger(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cBinary := filepath.Join(t.TempDir(), "app")
	os.WriteFile(cBinary, []byte("not a Go binary"), 0o755)
	goBinary, _ := testbin.Go(t)
	for _, tc := range []struct{ binary, tool string }{{cBinary, "gdb"}, {goBinary, "dlv"}} {
		_, err := FrameVars(t.Context(), "core", tc.binary, "", "1", 0, "args")
		if err == nil || !strings.Contains(err.Error(), tc.tool) || !strings.Contains(err.Error(), "install") {
			t.Errorf("%s: error %v, want a message that names %s and says to install it", tc.tool, err, tc.tool)
		}
	}
}
