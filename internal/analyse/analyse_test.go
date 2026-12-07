package analyse

import (
	"encoding/binary"
	"flag"
	"os"
	"testing"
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
		{"dlv-deadlock", Crash{Runtime: "go", Process: "deadlock", Signal: "SIGABRT"}, parseDLV},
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
