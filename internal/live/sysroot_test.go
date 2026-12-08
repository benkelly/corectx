package live

import (
	"slices"
	"testing"
)

func TestParseMaps(t *testing.T) {
	maps := `55d4c0a00000-55d4c0a01000 r--p 00000000 00:2e 1311915                    /usr/local/bin/spin
55d4c0a01000-55d4c0a02000 r-xp 00001000 00:2e 1311915                    /usr/local/bin/spin
7f1c2a000000-7f1c2a028000 r--p 00000000 fd:01 524301                     /usr/lib/x86_64-linux-gnu/libc.so.6
7f1c2a300000-7f1c2a301000 rw-p 00000000 00:00 0
7ffd3b4a1000-7ffd3b4c2000 rw-p 00000000 00:00 0                          [stack]
7f1c2a400000-7f1c2a401000 r--p 00000000 fd:01 777                        /tmp/old lib.so (deleted)
7f1c2a500000-7f1c2a501000 r--p 00000000 fd:01 778                        /usr/lib/with space.so
7f1c2a600000-7f1c2a601000 r--s 00000000 fd:01 42                         /var/lib/db/customers.dat
`
	want := []Mapping{
		{Major: 0, Minor: 0x2e, Inode: 1311915, Path: "/usr/local/bin/spin", Exec: true}, // the second line has x
		{Major: 0xfd, Minor: 1, Inode: 524301, Path: "/usr/lib/x86_64-linux-gnu/libc.so.6"},
		{Major: 0xfd, Minor: 1, Inode: 777, Path: "/tmp/old lib.so", Deleted: true},
		{Major: 0xfd, Minor: 1, Inode: 778, Path: "/usr/lib/with space.so"},
		{Major: 0xfd, Minor: 1, Inode: 42, Path: "/var/lib/db/customers.dat"},
	}
	if got := ParseMaps([]byte(maps)); !slices.Equal(got, want) {
		t.Errorf("ParseMaps:\n%+v\nwant:\n%+v", got, want)
	}
}
