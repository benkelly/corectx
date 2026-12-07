package analyse

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"io"
)

const (
	ntPRSTATUS = 1
	ntPRPSINFO = 3
)

// readCore returns the fatal signal and the process name from the ELF notes of a core file.
func readCore(path string) (sig int, comm string, err error) {
	f, err := elf.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	if f.Type != elf.ET_CORE {
		return 0, "", fmt.Errorf("%s is not a core file", path)
	}
	if f.Class != elf.ELFCLASS64 {
		return 0, "", fmt.Errorf("%s: only 64-bit core files are supported", path)
	}
	for _, p := range f.Progs {
		if p.Type != elf.PT_NOTE {
			continue
		}
		b, err := io.ReadAll(p.Open())
		if err != nil {
			return 0, "", err
		}
		s, c := parseNotes(b, f.ByteOrder)
		if sig == 0 {
			sig = s
		}
		if comm == "" {
			comm = c
		}
	}
	return sig, comm, nil
}

// parseNotes reads the 64-bit Linux prstatus and prpsinfo layouts.
// The first prstatus note belongs to the thread that took the signal.
func parseNotes(b []byte, bo binary.ByteOrder) (sig int, comm string) {
	for len(b) >= 12 {
		namesz, descsz, typ := int(bo.Uint32(b)), int(bo.Uint32(b[4:])), bo.Uint32(b[8:])
		off := 12 + (namesz+3)&^3
		end := off + (descsz+3)&^3
		if namesz < 0 || descsz < 0 || end > len(b) {
			return sig, comm
		}
		desc := b[off : off+descsz]
		switch typ {
		case ntPRSTATUS:
			if sig == 0 && len(desc) >= 14 {
				sig = int(bo.Uint16(desc[12:])) // pr_cursig
			}
		case ntPRPSINFO:
			if len(desc) >= 56 {
				comm = string(bytes.TrimRight(desc[40:56], "\x00")) // pr_fname
			}
		}
		b = b[end:]
	}
	return sig, comm
}

var linuxSignals = map[int]string{
	1: "SIGHUP", 2: "SIGINT", 3: "SIGQUIT", 4: "SIGILL", 5: "SIGTRAP", 6: "SIGABRT",
	7: "SIGBUS", 8: "SIGFPE", 9: "SIGKILL", 11: "SIGSEGV", 13: "SIGPIPE", 15: "SIGTERM", 31: "SIGSYS",
}

func signalName(n int) string {
	if s, ok := linuxSignals[n]; ok {
		return s
	}
	return fmt.Sprintf("signal %d", n)
}
